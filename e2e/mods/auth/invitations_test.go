package auth_test

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"contextdrop.dev/context-drop/e2e/mods/internal/demo"
	"contextdrop.dev/context-drop/mods/auth"
	"contextdrop.dev/context-drop/mods/auth/api"
	"contextdrop.dev/context-drop/mods/storage"
	"github.com/jackc/pgx/v5"
)

func TestInvitations(t *testing.T) {
	db := demo.FreshDatabase(t)
	p := &provider{email: "owner@example.org", subject: "1", verified: true}
	google := auth.GoogleLogin("fake", "fake")
	google.Transport = p
	cfg := auth.Config{PublicURL: origin, Logins: []*auth.Login{google}, OwnerEmail: p.email}
	h := install(t, db, "org", cfg)
	owner := login(t, h, p, "google", 302).Value
	const input = `{"email":"  Member@Example.org "}`
	invite := func() api.Invitation {
		t.Helper()
		return read[struct{ Result api.Invitation }](t, invoke(h, owner, "auth.invite", input)).Result
	}
	pending := func() []api.Invitation {
		t.Helper()
		return read[struct{ Result []api.Invitation }](t, invoke(h, owner, "auth.invitations", "{}")).Result
	}
	cancel := func() bool {
		t.Helper()
		return read[struct{ Result bool }](t, invoke(h, owner, "auth.cancelInvite", `{"email":"member@example.org"}`)).Result
	}
	check(t, invoke(h, owner, "auth.invite", `{"email":"Name <test@example.org>"}`), 400)
	check(t, invoke(h, owner, "auth.invite", `{"email":"owner@example.org"}`), 400)
	first := invite()
	if first.Email != "member@example.org" || first.SignInURL != origin+"/console/" || time.Until(first.ExpiresAt) < 167*time.Hour || time.Until(first.ExpiresAt) > 169*time.Hour {
		t.Fatal(first)
	}
	renewed := invite()
	if list := pending(); len(list) != 1 || list[0] != renewed || !renewed.ExpiresAt.After(first.ExpiresAt) {
		t.Fatal(list, first, renewed)
	}
	p.email, p.subject = "other@example.org", "2"
	login(t, h, p, "google", 403)
	p.email, p.verified = "member@example.org", false
	login(t, h, p, "google", 403)
	p.verified = true
	if !cancel() || cancel() {
		t.Fatal("expected a single cancellation")
	}
	login(t, h, p, "google", 403)

	ctx := t.Context()
	conn, err := pgx.Connect(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	invite()
	if _, err := conn.Exec(ctx, "UPDATE "+storage.SchemaName("org", "auth")+".invitations SET expires_at=now()"); err != nil {
		t.Fatal(err)
	}
	login(t, h, p, "google", 403)
	if list := pending(); list == nil || len(list) != 0 {
		t.Fatal("expired", list)
	}

	// Pause the directory write after admission was checked. A cancellation
	// and fresh grant while blocked must not admit the old callback.
	invite()
	callback := beginLogin(t, h, p, "google")
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, "LOCK TABLE "+storage.SchemaName("org", "people")+".people IN SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- callback() }()
	wait, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	for {
		var blocked bool
		if err := tx.QueryRow(wait, `SELECT EXISTS(SELECT FROM pg_locks WHERE NOT granted AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))`).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case got := <-done:
			t.Fatalf("callback finished before directory write: %d", got.Code)
		case <-time.After(time.Millisecond):
		}
	}
	if !cancel() {
		t.Fatal("pending invitation already consumed")
	}
	invite()
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	check(t, <-done, 403)
	member := login(t, h, p, "google", 302).Value
	if list := pending(); list == nil || len(list) != 0 {
		t.Fatal("not consumed", list)
	}
	login(t, h, p, "google", 302)

	// The fixture grants auth.* even to non-owners: a grant alone cannot
	// disclose the list or let another principal manage invitations.
	key := read[struct{ Result api.Issued }](t, invoke(h, owner, api.CreateKeyMethod, `{"label":"test"}`)).Result
	const other = `{"email":"another@example.org"}`
	check(t, invoke(h, owner, "auth.invite", other), 200)
	for _, token := range []string{member, key.Token} {
		check(t, invoke(h, token, "auth.invitations", "{}"), 403)
		check(t, invoke(h, token, "auth.invite", other), 403)
		check(t, invoke(h, token, "auth.cancelInvite", other), 403)
	}
}
