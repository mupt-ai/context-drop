package auth_test

import (
	"contextdrop.dev/context-drop/e2e/mods/internal/demo"
	"contextdrop.dev/context-drop/mods/auth"
	"github.com/jackc/pgx/v5"
	"testing"
)

func TestInterruptedSignup(t *testing.T) {
	db := demo.FreshDatabase(t)
	p := &provider{email: "owner@example.org", subject: "1", verified: true}
	google := auth.GoogleLogin("fake", "fake")
	google.Transport = p
	cfg := auth.Config{PublicURL: origin, Logins: []*auth.Login{google}, OwnerEmail: p.email, AllowSignup: true}
	h := install(t, db, "org", cfg)
	login(t, h, p, "google", 302)
	conn, err := pgx.Connect(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(t.Context())
	table := func(name string) string {
		var schema string
		if err := conn.QueryRow(t.Context(), "SELECT schemaname FROM pg_tables WHERE tablename=$1", name).Scan(&schema); err != nil {
			t.Fatal(err)
		}
		return pgx.Identifier{schema, name}.Sanitize()
	}
	accounts, people := table("accounts"), table("people")
	exec := func(sql string) {
		if _, err := conn.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	exec("ALTER TABLE " + accounts + " ADD CONSTRAINT interrupt CHECK (owner)")
	p.email, p.subject = "member@example.org", "2"
	login(t, h, p, "google", 403)
	var id string
	if err := conn.QueryRow(t.Context(), "SELECT id::text FROM "+people+" WHERE email=$1", p.email).Scan(&id); err != nil {
		t.Fatal(err)
	}
	exec("ALTER TABLE " + accounts + " DROP CONSTRAINT interrupt")
	cfg.AllowSignup = false
	login(t, install(t, db, "org", cfg), p, "google", 403)
	p.verified = false
	login(t, h, p, "google", 403)
	p.verified = true
	p.subject = "3"
	login(t, h, p, "google", 403)
	p.subject = "2"
	s := login(t, h, p, "google", 302)
	member, err := auth.Inspect(t.Context(), h, s.Value)
	if err != nil || member.Owner || member.PersonID != id {
		t.Fatal(member, err)
	}
	p.subject = "3"
	login(t, h, p, "google", 403)
}
