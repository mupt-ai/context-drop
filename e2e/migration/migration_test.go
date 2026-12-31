package migration_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/cmd/cdrop-migrate/migration"
	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/e2e/internal/harness"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/hires"
	"contextdrop.dev/context-drop/mods/storage"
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
	execSQL("TRUNCATE people, imported")
	// Simulate an existing #503 server. Dry-run must work before migration
	// 004, without modifying its schema. Only apply may install the new columns.
	relay := core.New(core.Config{})
	host := modkit.NewHost(relay, "org")
	previous := "postgres:///" + db + "?host=" + url.QueryEscape(cfg.Host) + "&port=5432&sslmode=disable"
	if err := host.Install(storage.Postgres(previous, "org", storage.Schema{Mod: "hires", Migrations: hires.Migrations()[:3]})); err != nil {
		t.Fatal(err)
	}
	host.Close()
	relay.Close()
	count("SELECT count(*) FROM information_schema.columns WHERE table_name='hires' AND column_name='tools'", 0)
	testSnapshot(t, conn, migration.Options{Org: "fixture", Socket: cfg.Host, Database: db})
}

func testSnapshot(t *testing.T, conn *pgx.Conn, opts migration.Options) {
	t.Helper()
	ctx := t.Context()
	read := func(path string) string {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	exec := func(sql string) {
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(read("testdata/legacy.sql"))
	export := strings.ReplaceAll(read("../../cmd/cdrop-migrate/export.sql"), ":'org'", "'fixture'")
	var raw string
	if err := conn.QueryRow(ctx, export).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, `"excluded"`) && strings.Count(raw, "excluded") != 1 {
		t.Fatal("excluded data exported", raw)
	}
	var m migration.Manifest
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	if len(m.Domains.People) != 2 || len(m.Domains.Hires) != 1 || len(m.Domains.Groups) != 1 || len(m.Domains.Messages) != 2 || *m.Excluded != (migration.Excluded{Messages: 3, Groups: 1, Hires: 1, LogEntries: 1}) {
		t.Fatal(raw)
	}
	run := func(apply bool, failure string) migration.Report {
		t.Helper()
		data, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		opts.Apply = apply
		got, err := migration.Run(ctx, strings.NewReader(string(data)), opts)
		if failure != "" {
			if err == nil || !strings.Contains(err.Error(), failure) {
				t.Fatalf("want %s got %v", failure, err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := m.Domains.Hires[0].Name; got != "deployer" {
		t.Fatalf("exported hire name %q, want current name deployer", got)
	}
	run(true, "groups row")
	m.Domains.Groups[0].Owner = m.Domains.People[0].ID
	run(true, "hires row")
	m.Domains.Hires[0].Owner = m.Domains.People[1].ID
	run(true, "explicitly approve empty memory")
	m.Domains.Hires[0].Memory = "reviewed"
	child := &m.Domains.Messages[1]
	original := *child
	child.Thread = "another"
	run(true, "messages row 2")
	*child = original
	child.Sender = child.Recipient
	run(true, "messages row 2")
	*child = original
	child.ReplyTo = child.ID
	run(true, "messages row 2")
	*child = original
	f := &m.Domains.Messages[0].Files[0]
	saved := *f
	f.Name = "../note.txt"
	run(true, "attachment metadata")
	*f = saved
	f.Data = "!!!!"
	run(true, "attachment content")
	*f = saved
	f.Size++
	run(true, "attachment")
	*f = saved
	if got := m.Domains.Hires[0].Aliases; len(got) != 1 || got[0] != "ops" {
		t.Fatal(got)
	}
	m.Domains.Hires[0].Aliases = []string{"deployer"}
	run(true, "invalid alias")
	m.Domains.Hires[0].Aliases = []string{"ops"}
	// Preflight both prior hire schemas before upgrading on apply.
	for _, apply := range []bool{false, true} {
		if apply {
			r := core.New(core.Config{})
			host := modkit.NewHost(r, "org")
			previous := "postgres:///" + opts.Database + "?host=" + url.QueryEscape(opts.Socket) + "&port=5432&sslmode=disable"
			if err := host.Install(storage.Postgres(previous, "org", storage.Schema{Mod: "hires", Migrations: hires.Migrations()[:4]})); err != nil {
				t.Fatal(err)
			}
			host.Close()
			r.Close()
			run(false, "")
			var extra bool
			if err := conn.QueryRow(ctx, "SELECT EXISTS(SELECT FROM information_schema.columns WHERE table_name='hires' AND column_name='subscription')").Scan(&extra); err != nil || extra {
				t.Fatal("preflight altered subscription schema", err)
			}
		}
		got := run(apply, "")
		var installed bool
		if err := conn.QueryRow(ctx, "SELECT EXISTS(SELECT FROM information_schema.columns WHERE table_name='hires' AND column_name='tools')").Scan(&installed); err != nil || installed != apply {
			t.Fatal("unexpected schema migration", installed, err)
		}
		if got.Inserts != 11 || got.Domains["messages"].Inserts != 2 || got.Domains["files"].Inserts != 1 || got.Domains["provenance"].Inserts != 4 || got.Applied != apply || *got.Excluded != *m.Excluded {
			t.Fatal(got)
		}
	}
	for _, apply := range []bool{false, true} {
		if got := run(apply, ""); got.Unchanged != 11 || got.Inserts != 0 {
			t.Fatal(got)
		}
	}
	setSchema := func(name string) {
		var schema string
		if err := conn.QueryRow(ctx, "SELECT schemaname FROM pg_tables WHERE tablename=$1 AND schemaname LIKE 'cdrop_%'", name).Scan(&schema); err != nil {
			t.Fatal(err)
		}
		exec("SET search_path TO " + pgx.Identifier{schema}.Sanitize() + ",pg_temp")
	}
	ada := "person:" + migration.PersonID("fixture", m.Domains.People[0].ID)
	grace := "person:" + migration.PersonID("fixture", m.Domains.People[1].ID)
	check := func(query string, args ...any) {
		t.Helper()
		var ok bool
		if err := conn.QueryRow(ctx, query, args...).Scan(&ok); err != nil || !ok {
			t.Fatalf("%s: %v", query, err)
		}
	}
	setSchema("groups")
	check("SELECT owner=$1 AND cardinality(members)=2 AND $2=ANY(members) FROM groups", ada, grace)
	setSchema("hires")
	exec("UPDATE hires SET subscription='{}'")
	run(false, "hires conflict")
	exec("UPDATE hires SET subscription=NULL")
	exec("UPDATE hires SET tool_epoch=1")
	run(false, "hires conflict")
	exec("UPDATE hires SET tool_epoch=0")
	check("SELECT owner=$1 AND name='deployer' AND state='paused' AND memory='reviewed' AND instructions='review' AND delegate='' AND submitted=0 FROM hires", grace)
	exec("UPDATE hires SET worker_credential=gen_random_uuid()")
	run(false, "hires conflict")
	exec("UPDATE hires SET worker_credential=NULL")
	setSchema("attachments")
	check(`SELECT owner=$1 AND recipient=$2 AND readers=ARRAY[$2::text] AND name='note.txt' AND content=decode('616263','hex') AND sha256=encode(sha256(content),'hex') FROM attachments`, ada, grace)
	exec("UPDATE attachments SET readers=ARRAY['other']")
	run(true, "files conflict")
	if _, err := conn.Exec(ctx, "UPDATE attachments SET readers=ARRAY[$1::text]", grace); err != nil {
		t.Fatal(err)
	}
	setSchema("provenance")
	check("SELECT aliases=ARRAY['ops'] FROM provenance WHERE kind='hire'")
	check("SELECT aliases=ARRAY['ada-old'] FROM provenance WHERE kind='person'")
	check("SELECT count(*)=2 AND sum(cardinality(files))=1 FROM provenance WHERE kind='message' AND thread='review'")
	m.Domains.Hires[0].Aliases[0] = "changed"
	run(true, "provenance conflict")
	m.Domains.Hires[0].Aliases[0] = "ops"
	// Add reviewed scopes to an already imported snapshot.
	j := migration.Journal{Org: "fixture", Session: "pi-1234abcd", SourceName: "ops", Scope: strings.Repeat("a", 64), Principal: m.Domains.People[0].ID,
		Entries: []migration.JournalEntry{{Seq: 2, ID: "12345678-1234-4234-8234-123456789abc", Text: "reviewed A"}}}
	m.Domains.Journals = []migration.Journal{j, j}
	run(true, "require explicit")
	opts.ArchiveJournals = true
	second := &m.Domains.Journals[1]
	second.Principal = m.Domains.People[1].ID
	run(false, "duplicate scoped")
	second.Scope = strings.Repeat("b", 64)
	second.Entries = []migration.JournalEntry{{Seq: 1, ID: "12345678-1234-4234-8234-123456789abd", Text: "reviewed B"}}
	for _, apply := range []bool{false, true} {
		if got := run(apply, ""); got.Domains["journals"].Inserts != 2 || got.Unchanged != 11 {
			t.Fatal(got)
		}
	}
	if got := run(true, ""); got.Unchanged != 13 {
		t.Fatal(got)
	}
	setSchema("hires")
	check("SELECT memory='reviewed' AND delegate_memory='' AND state='paused' FROM hires")
	setSchema("journals")
	check(`SELECT count(*)=2 AND count(DISTINCT hire_id)=1 AND bool_and(org='fixture' AND source_name='ops' AND session='pi-1234abcd') FROM journals`)
	check(`SELECT person=$1 AND principal=$2 AND entries->0->>'text'='reviewed A' AND entries->0->>'seq'='2' FROM journals WHERE scope=repeat('a',64)`, ada, j.Principal)
	check(`SELECT person=$1 AND entries->0->>'text'='reviewed B' FROM journals WHERE scope=repeat('b',64)`, grace)
	second.Principal = j.Principal
	run(false, "journals conflict")
	second.Principal = m.Domains.People[1].ID
	second.Entries[0].Text = "changed"
	run(true, "journals conflict")
	second.Entries[0].Text = "reviewed B"
	setSchema("messages")
	check(`SELECT p."from"=$1 AND p."to"=$2 AND p.reply_count=1 AND c."from"=$2 AND c."to"=$1 AND c.kind='reply' AND c.depth=1 FROM messages p JOIN messages c ON c.parent_id=p.id`, ada, grace)
	check(`SELECT bool_and(invoker="from") AND array_agg(body ORDER BY seq)=ARRAY['hello1','hello2'] AND count(read_at)=1 AND max(read_at)=to_timestamp(1700000000.010) FROM messages`)
	m.Domains.Messages[0].Body = "changed"
	run(false, "messages conflict")
	run(true, "messages conflict")
	m.Domains.Messages[0].Body = "hello1"
	exec(`TRUNCATE messages;
 CREATE FUNCTION reject_message() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'reject %',NEW.body; END $$;
 CREATE CONSTRAINT TRIGGER reject_message AFTER INSERT ON messages DEFERRABLE INITIALLY DEFERRED
 FOR EACH ROW EXECUTE FUNCTION reject_message()`)
	for _, name := range []string{"groups", "hires", "people", "attachments", "provenance", "journals"} {
		setSchema(name)
		exec("TRUNCATE " + name + " CASCADE")
	}
	run(true, "import failed")
	if got := run(false, ""); got.Inserts != 13 || got.Unchanged != 0 {
		t.Fatal(got)
	}
	m.Org = "other"
	opts.Org = m.Org
	m.Domains.People = m.Domains.People[:1]
	m.Domains.People[0].Org = m.Org
	m.Domains.People[0].Email = "other@example.org"
	m.Domains.People[0].Alias = ""
	m.Domains.Journals = nil
	m.Version = 1
	m.Domains.Hires = nil
	m.Domains.Messages = nil
	m.Domains.Groups = nil
	m.Excluded = nil
	run(true, "org conflict")
}
