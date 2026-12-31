package server_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"testing"
	"time"

	"contextdrop.dev/context-drop/e2e/internal/harness"
	"contextdrop.dev/context-drop/mods/auth"
	authapi "contextdrop.dev/context-drop/mods/auth/api"
	"contextdrop.dev/context-drop/mods/hires/api"
	"contextdrop.dev/context-drop/sdk"
	"contextdrop.dev/context-drop/server"
	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"
)

func TestWorkerRotation(t *testing.T) {
	db := harness.FreshDatabase(t)
	ctx := t.Context()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			fmt.Fprint(w, `{"access_token":"synthetic"}`)
			return
		}
		fmt.Fprint(w, `{"sub":"owner","email":"owner@example.com","email_verified":true,"name":"Test Owner"}`)
	}))
	defer provider.Close()
	login := auth.GoogleLogin("test", "test")
	login.TokenURL, login.UserURL = provider.URL+"/token", provider.URL+"/who"
	ts := httptest.NewUnstartedServer(nil)
	origin := "http://" + ts.Listener.Addr().String()
	app, err := server.New(server.Config{PublicURL: origin, DatabaseURL: db, OwnerEmail: "owner@example.com", Logins: []*auth.Login{login}})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	ts.Config.Handler = app
	ts.Start()
	defer ts.Close()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Get(origin + "/auth/google/start")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	next, err := res.Location()
	if err != nil {
		t.Fatal(err)
	}
	res, err = client.Get(origin + "/auth/google/callback?code=fake&state=" + next.Query().Get("state"))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	var session string
	for _, c := range jar.Cookies(res.Request.URL) {
		if c.Name == auth.SessionCookie {
			session = c.Value
		}
	}
	connect := func(key string) *sdk.Client {
		c, err := sdk.New(origin, key)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	owner := connect(session)
	inv := owner.Invoker(ctx)
	h, err := api.Create(inv, api.CreateInput{Name: "Rotation", Model: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	issue := func() string {
		key, err := sdk.Call[string](ctx, owner, "hires.workerKey", api.ByID{ID: h.ID})
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	old := issue()
	creds, err := authapi.ListCredentials(inv, authapi.ListInput{})
	if err != nil {
		t.Fatal(err)
	}
	var id string
	for _, c := range creds {
		if c.IdentityID == h.Agent {
			id = c.ID
		}
	}
	if id == "" {
		t.Fatal("missing worker")
	}
	if _, err := api.RotateWorkerKey(connect(old).Invoker(ctx), h.ID, old); err == nil {
		t.Fatal("worker self-renewed")
	}
	conn, err := pgx.Connect(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	var table string
	if err := conn.QueryRow(ctx, `SELECT format('%I.%I',table_schema,table_name) FROM information_schema.tables WHERE table_name='credentials'`).Scan(&table); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, "UPDATE "+table+" SET expires_at=now()+interval '5 minutes' WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	if _, err := api.Send(inv, api.SendInput{ID: h.ID, Text: "question"}); err != nil {
		t.Fatal(err)
	}
	work, err := api.Claim(connect(old).Invoker(ctx), h.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The caller cannot assume that a failed storage response means rollback.
	// Force an update error and require the same socket fence as on success.
	dialWorker := func() *websocket.Conn {
		t.Helper()
		ws, _, err := websocket.Dial(ctx, origin+"/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + old}}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ws.CloseNow() })
		if _, _, err := ws.Read(ctx); err != nil {
			t.Fatal(err)
		}
		return ws
	}
	closed := func(ws *websocket.Conn) {
		t.Helper()
		wait, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if _, _, err := ws.Read(wait); err == nil || wait.Err() != nil {
			t.Fatal("worker socket survived rotation", err)
		}
	}
	ws := dialWorker()
	if _, err := conn.Exec(ctx, `CREATE FUNCTION fail_rotation() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN RAISE EXCEPTION 'synthetic update failure'; END $$;
	CREATE TRIGGER interrupt_rotation AFTER UPDATE OF digest ON `+table+` FOR EACH ROW EXECUTE FUNCTION fail_rotation()`); err != nil {
		t.Fatal(err)
	}
	if _, err := api.RotateWorkerKey(inv, h.ID, old); err == nil {
		t.Fatal("rotation did not fail")
	}
	closed(ws)
	if _, err := conn.Exec(ctx, "DROP TRIGGER interrupt_rotation ON "+table); err != nil {
		t.Fatal(err)
	}
	ws = dialWorker()
	results := make(chan string, 2)
	for range 2 {
		go func() { token, _ := api.RotateWorkerKey(inv, h.ID, old); results <- token }()
	}
	a, b := <-results, <-results
	if (a == "") == (b == "") {
		t.Fatal("expected exactly one rotation")
	}
	closed(ws)
	key := a + b
	rejected := func(k string) {
		if _, err := connect(k).Discover(ctx); !errors.Is(err, sdk.ErrUnauthorized) {
			t.Fatal("stale worker", err)
		}
		if _, err := api.RotateWorkerKey(inv, h.ID, k); err == nil {
			t.Fatal("retired generation renewed")
		}
	}
	rejected(old)
	if _, err := api.Finish(connect(key).Invoker(ctx), api.FinishInput{ID: h.ID, Lease: work.Lease, Reply: "answer", Memory: "memory"}); err != nil {
		t.Fatal(err)
	}
	if _, err := connect(key).Discover(ctx); err != nil {
		t.Fatal(err)
	}
	creds, err = authapi.ListCredentials(inv, authapi.ListInput{})
	if err != nil {
		t.Fatal(err)
	}
	var remaining time.Duration
	for _, c := range creds {
		if c.ID == id {
			remaining = time.Until(c.ExpiresAt)
		}
	}
	if remaining < 59*time.Minute || remaining > time.Hour {
		t.Fatal("wrong lifetime", remaining)
	}
	// Model a rotation whose caller lost the result before COMMIT. A reconnect
	// has to wait for the transaction, then reject the superseded digest.
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "UPDATE "+table+" SET digest='synthetic-next-generation' WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	status := make(chan int, 1)
	go func(token string) {
		ws, resp, _ := websocket.Dial(wait, origin+"/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
		if ws != nil {
			ws.CloseNow()
		}
		if resp == nil {
			status <- 0
			return
		}
		status <- resp.StatusCode
	}(key)
	for {
		var blocked bool
		if err := tx.QueryRow(wait, `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE pg_backend_pid()=ANY(pg_blocking_pids(pid)))`).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case code := <-status:
			t.Fatalf("reconnect completed before rotation commit: %d", code)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := tx.Commit(wait); err != nil {
		t.Fatal(err)
	}
	if code := <-status; code != http.StatusUnauthorized {
		t.Fatalf("reconnect returned %d after rotation", code)
	}
	if _, err := authapi.Revoke(inv, id); err != nil {
		t.Fatal(err)
	}
	rejected(key)
	key = issue()
	if _, err := conn.Exec(ctx, "UPDATE "+table+" SET expires_at=now()-interval '1 second' WHERE label=$1", h.ID); err != nil {
		t.Fatal(err)
	}
	rejected(key)
	key = issue()
	if _, err := api.Fire(inv, h.ID); err != nil {
		t.Fatal(err)
	}
	rejected(key)
}
