package auth_test

import (
	"os"
	"path/filepath"
	"testing"

	"contextdrop.dev/context-drop/cmd/cdrop-migrate/migration"
	"contextdrop.dev/context-drop/e2e/mods/internal/demo"
	"contextdrop.dev/context-drop/mods/auth"
	"github.com/jackc/pgx/v5"
)

func TestImportedLoginClosedSignup(t *testing.T) {
	db := demo.FreshDatabase(t)
	pg, err := pgx.ParseConfig(db)
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(pg.Host) || pg.Port != 5432 || len(pg.Fallbacks) != 0 {
		t.Skip("offline importer requires local Postgres socket on port 5432")
	}
	f, err := os.Open("../../migration/testdata/people.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := migration.Run(t.Context(), f, migration.Options{Org: "fixture", Socket: pg.Host, Database: pg.Database, Apply: true}); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(t.Context())
	var schema string
	if err := conn.QueryRow(t.Context(), "SELECT schemaname FROM pg_tables WHERE tablename='people'").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	table := pgx.Identifier{schema, "people"}.Sanitize()
	if _, err := conn.Exec(t.Context(), "UPDATE "+table+" SET email='changed@example.org' WHERE email='grace@example.org'"); err != nil {
		t.Fatal(err)
	}
	p := &provider{email: "Ada@example.org", subject: "1", verified: true}
	google := auth.GoogleLogin("fake", "fake")
	google.Transport = p
	h := install(t, db, "org", auth.Config{PublicURL: origin, Logins: []*auth.Login{google}, OwnerEmail: "owner@example.org"})
	login(t, h, p, "google", 403)
	p.email, p.subject = "owner@example.org", "2"
	login(t, h, p, "google", 302)
	p.email, p.subject = "stranger@example.org", "3"
	login(t, h, p, "google", 403)
	var count int
	if err := conn.QueryRow(t.Context(), "SELECT count(*) FROM "+table+" WHERE email=$1", p.email).Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
	p.email = "changed@example.org"
	login(t, h, p, "google", 403)
	p.email, p.subject, p.verified = "Ada@example.org", "1", false
	login(t, h, p, "google", 403)
	p.verified = true
	s := login(t, h, p, "google", 302)
	member, err := auth.Inspect(t.Context(), h, s.Value)
	if err != nil || member.Owner || member.PersonID != migration.PersonID("fixture", "u_00112233445566778899aabb") {
		t.Fatal(member, err)
	}
	p.subject = "4"
	login(t, h, p, "google", 403)
}
