package extensions_test

import (
	"context"
	"testing"

	"contextdrop.dev/context-drop/e2e/internal/harness"
	"contextdrop.dev/context-drop/extensions/slack"
	"github.com/jackc/pgx/v5"
)

func TestOrphanInboxUpgrade(t *testing.T) {
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, harness.FreshDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	exec := func(q string) {
		t.Helper()
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	migrations := slack.Migrations()
	for _, q := range migrations[:2] {
		exec(q)
	}
	// A late commit on the old schema can outlive disconnect.
	exec(`INSERT INTO inbox(digest,payload) VALUES ('prior','{"Account":"T","Target":"C","Kind":"message","Text":"historical"}')`)
	for _, q := range migrations[2:] {
		exec(q)
	}
	sql := slack.Statements()
	check := func() {
		t.Helper()
		var text string
		if err := conn.QueryRow(ctx, "SELECT payload->>'Text' FROM inbox_archive WHERE id=1 AND digest='prior'").Scan(&text); err != nil || text != "historical" {
			t.Fatal(text, err)
		}
		for _, name := range []string{"incoming", "event", "events"} {
			var raw []byte
			if err := conn.QueryRow(ctx, sql[name], `{"id":1,"after":0,"target":"C"}`).Scan(&raw); err != pgx.ErrNoRows {
				t.Fatal(name, err)
			}
		}
	}
	check()
	exec(`INSERT INTO installation(singleton,sealed,generation) VALUES(true,'new','00000000-0000-4000-8000-000000000111')`)
	check()
	var accepted bool
	if err := conn.QueryRow(ctx, sql["receive"], `{"digest":"prior","payload":{"Text":"retry"},"generation":"00000000-0000-4000-8000-000000000111"}`).Scan(&accepted); err != nil || !accepted {
		t.Fatal("retry acknowledgement", err)
	}
	check()
	exec(`INSERT INTO inbox(digest,payload,generation) SELECT 'new','{}',generation FROM installation`)
	var id int64
	if err := conn.QueryRow(ctx, "SELECT id FROM inbox").Scan(&id); err != nil || id <= 1 {
		t.Fatal(id, err)
	}
	exec("DELETE FROM installation")
	check()
}
