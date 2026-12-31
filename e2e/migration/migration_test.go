package migration_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/cmd/cdrop-migrate/migration"
	"contextdrop.dev/context-drop/e2e/internal/harness"
	"github.com/jackc/pgx/v5"
)

func TestOfflineImport(t *testing.T) {
	dsn := os.Getenv("CONTEXT_DROP_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("requires disposable local Postgres")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil || !filepath.IsAbs(cfg.Host) || len(cfg.Fallbacks) != 0 || cfg.Port != 5432 {
		t.Skip("requires local socket Postgres on port 5432")
	}
	ctx := t.Context()
	admin, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	db := "migration_" + strings.ToLower(rand.Text())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+db); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec(context.Background(), "DROP DATABASE "+db); err != nil {
			t.Error(err)
		}
	}()
	cfg.Database = db
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	binary := filepath.Join(harness.Build(t, "../../cmd/cdrop-migrate"), "cdrop-migrate")
	run := func(failure string, flags ...string) migration.Report {
		t.Helper()
		args := []string{"--manifest", "testdata/people.json", "--org", "fixture", "--socket", cfg.Host, "--database", db}
		cmd := exec.CommandContext(ctx, binary, append(args, flags...)...)
		out, err := cmd.CombinedOutput()
		if strings.Contains(string(out), "example.org") {
			t.Fatalf("profile leaked: %s", out)
		}
		if failure != "" {
			if err == nil || !strings.Contains(string(out), failure) {
				t.Fatalf("want %s, got %s (%v)", failure, out, err)
			}
			return migration.Report{}
		}
		var report migration.Report
		if err != nil || json.Unmarshal(out, &report) != nil {
			t.Fatalf("%s (%v)", out, err)
		}
		return report
	}
	execSQL := func(sql string) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	count := func(sql string, want int) {
		t.Helper()
		var n int
		if err := conn.QueryRow(ctx, sql).Scan(&n); err != nil || n != want {
			t.Fatalf("%s: got %d want %d (%v)", sql, n, want, err)
		}
	}
	if got := run(""); got.Applied || got.Inserts != 2 {
		t.Fatal(got)
	}
	count("SELECT count(*) FROM pg_namespace WHERE nspname LIKE 'cdrop_%'", 0)
	if got := run("", "--apply"); !got.Applied || got.Inserts != 2 {
		t.Fatal(got)
	}
	var schema string
	if err := conn.QueryRow(ctx, "SELECT schemaname FROM pg_tables WHERE tablename='people'").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	execSQL("SET search_path TO " + pgx.Identifier{schema}.Sanitize())
	count("SELECT count(*) FROM people", 2)
	count(`SELECT count(*) FROM people WHERE id='58ac372b-1bf0-8f8f-ae22-ebeb7cb56d4e' AND name='Ada O''Neil'
 AND email='ada@example.org' AND avatar_url IS NULL AND created_at='2025-02-01T02:03:04.123456Z' AND updated_at=created_at`, 1)
	if got := run("", "--apply"); got.Unchanged != 2 || got.Inserts != 0 {
		t.Fatal(got)
	}
	execSQL("UPDATE people SET name='Changed' WHERE name='Grace'")
	run("conflict")
	run("conflict", "--apply")
	count("SELECT count(*) FROM people WHERE name='Changed'", 1)
	execSQL("UPDATE people SET id=gen_random_uuid() WHERE name='Changed'")
	run("conflict", "--apply")
	execSQL("DELETE FROM people WHERE name='Changed'")
	if got := run(""); got.Unchanged != 1 || got.Inserts != 1 {
		t.Fatal(got)
	}
	count("SELECT count(*) FROM people", 1)
	// A deferred constraint fails only at commit, after both rows were inserted.
	execSQL(`TRUNCATE people, imported;
 CREATE FUNCTION reject_import() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'reject %',NEW.email; END $$;
 CREATE CONSTRAINT TRIGGER reject_import AFTER INSERT ON people DEFERRABLE INITIALLY DEFERRED
 FOR EACH ROW EXECUTE FUNCTION reject_import()`)
	run("import failed", "--apply")
	count("SELECT count(*) FROM people", 0)
	count("SELECT count(*) FROM imported", 0)
	execSQL("DROP TRIGGER reject_import ON people")
	if got := run("", "--apply"); got.Inserts != 2 {
		t.Fatal(got)
	}
}
