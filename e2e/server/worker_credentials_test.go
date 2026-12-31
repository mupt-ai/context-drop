package server_test

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods/auth"
	authapi "contextdrop.dev/context-drop/mods/auth/api"
	hires "contextdrop.dev/context-drop/mods/hires/api"
	"contextdrop.dev/context-drop/sdk"
	"github.com/jackc/pgx/v5"
)

func testWorkerCredentials(t *testing.T, db, origin string, jar http.CookieJar) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	u, _ := url.Parse(origin)
	var session string
	for _, c := range jar.Cookies(u) {
		if c.Name == auth.SessionCookie {
			session = c.Value
		}
	}
	owner, err := sdk.New(origin, session)
	if err != nil {
		t.Fatal(err)
	}
	inv := owner.Invoker(ctx)
	h, err := hires.Create(inv, hires.CreateInput{Name: "Rotation", Model: "synthetic"})
	if err != nil {
		t.Fatal(err)
	}
	issue := func() (string, error) { return sdk.Call[string](ctx, owner, "hires.workerKey", hires.ByID{ID: h.ID}) }
	conn, err := pgx.Connect(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	var table string
	if err := conn.QueryRow(ctx, `SELECT format('%I.%I',table_schema,table_name) FROM information_schema.tables WHERE table_name='credentials'`).Scan(&table); err != nil {
		t.Fatal(err)
	}

	// Simulate two hourly expirations, then an explicit owner revocation.
	var retired []*sdk.Client
	for cycle := 0; cycle < 3; cycle++ {
		token, err := issue()
		if err != nil {
			t.Fatal(cycle, err)
		}
		client, err := sdk.New(origin, token)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := issue(); err == nil {
			t.Fatal("duplicate live worker issued")
		}
		if _, err := client.Discover(ctx); err != nil {
			t.Fatal(err)
		}
		for _, old := range retired {
			if _, err := old.Discover(ctx); err == nil {
				t.Fatal("old worker authenticated after reissue")
			}
		}
		creds, err := authapi.ListCredentials(inv, authapi.ListInput{})
		if err != nil {
			t.Fatal(err)
		}
		var worker auth.Credential
		for _, c := range creds {
			if c.IdentityID == h.Agent {
				worker = c
			}
		}
		if worker.ID == "" || worker.ExpiresAt.Sub(worker.CreatedAt).Round(time.Second) != time.Hour {
			t.Fatal("missing one-hour worker")
		}
		if cycle == 0 {
			// A worker is an agent without a machine. Neither its label nor
			// ownership alone should authenticate it after a lost binding.
			var hiresTable string
			if err := conn.QueryRow(ctx, `SELECT format('%I.%I',table_schema,table_name) FROM information_schema.tables WHERE table_name='hires'`).Scan(&hiresTable); err != nil {
				t.Fatal(err)
			}
			// Temporarily make the binding query unavailable in this private fixture.
			// The same worker should keep polling after storage recovers.
			if _, err := conn.Exec(ctx, "ALTER TABLE "+hiresTable+" RENAME COLUMN worker_credential TO offline_binding"); err != nil {
				t.Fatal(err)
			}
			_, outage := client.Discover(ctx)
			if _, err := conn.Exec(ctx, "ALTER TABLE "+hiresTable+" RENAME COLUMN offline_binding TO worker_credential"); err != nil {
				t.Fatal(err)
			}
			if outage == nil || outage.Error() != "sdk: relay HTTP 503" {
				t.Fatal("temporary binding outage", outage)
			}
			if _, err := client.Discover(ctx); err != nil {
				t.Fatal("worker did not recover", err)
			}
			if _, err := conn.Exec(ctx, "UPDATE "+hiresTable+" SET worker_credential=gen_random_uuid() WHERE id=$1", h.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := client.Discover(ctx); !errors.Is(err, sdk.ErrUnauthorized) {
				t.Fatal("unbound worker", err)
			}
		}
		if cycle < 2 {
			tag, err := conn.Exec(ctx, "UPDATE "+table+" SET expires_at=now()-interval '1 second' WHERE id=$1", worker.ID)
			if err != nil || tag.RowsAffected() != 1 {
				t.Fatal("expire", err)
			}
		} else if ok, err := authapi.Revoke(inv, worker.ID); err != nil || !ok {
			t.Fatal("revoke", err)
		}
		if _, err := client.Discover(ctx); err == nil {
			t.Fatal("retired worker authenticated")
		}
		retired = append(retired, client)
	}

	// Block the credential write after workerKey has read the active hire.
	// Fire must either wait and revoke it or prevent issuance altogether.
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, "LOCK TABLE "+table+" IN SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	type result struct {
		token string
		err   error
	}
	issued := make(chan result, 1)
	go func() { token, err := issue(); issued <- result{token, err} }()
	for {
		var blocked bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_locks WHERE relation=$1::regclass AND NOT granted AND mode='RowExclusiveLock')`, table).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	fired := make(chan error, 1)
	go func() { _, err := hires.Fire(inv, h.ID); fired <- err }()
	select {
	case err := <-fired:
		if err != nil {
			t.Fatal(err)
		}
		fired = nil
	case <-time.After(250 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	r := <-issued
	if fired != nil {
		if err := <-fired; err != nil {
			t.Fatal(err)
		}
	}
	if r.err != nil {
		t.Fatal("reissue after owner revocation", r.err)
	}
	client, err := sdk.New(origin, r.token)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Discover(ctx); err == nil {
		t.Fatal("worker issued across fire can authenticate")
	}
	if _, err := issue(); err == nil {
		t.Fatal("issued worker after fire")
	}
	var active int
	if err := conn.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE kind='agent' AND label=$1 AND revoked_at IS NULL", h.ID).Scan(&active); err != nil || active != 0 {
		t.Fatal("unrevoked workers", active, err)
	}
}
