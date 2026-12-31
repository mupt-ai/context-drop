package messages_test

import (
	"context"
	"testing"
	"time"

	"contextdrop.dev/context-drop/e2e/mods/internal/demo"
	"contextdrop.dev/context-drop/mods/messages"
	"contextdrop.dev/context-drop/mods/messages/api"
	"github.com/jackc/pgx/v5"
)

func TestIncrementalCommitOrder(t *testing.T) {
	for _, kind := range []string{"send", "reply"} {
		t.Run(kind, func(t *testing.T) {
			db := demo.FreshDatabase(t)
			r, _ := start(t, db, "primary", messages.Config{})
			from, to := client{r, sender}, client{r, person}
			parent, err := api.Ask(to, api.AskInput{To: sender, Body: "question"})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			conn, err := pgx.Connect(ctx, db)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(context.Background())
			tx, err := conn.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.Background())
			// Hold the production insert open after it has allocated its cursor.
			var path string
			if err := tx.QueryRow(ctx, `SELECT set_config('search_path', quote_ident(schemaname),true) FROM pg_tables WHERE tablename='messages'`).Scan(&path); err != nil {
				t.Fatal(err)
			}
			var first api.Message
			if err := tx.QueryRow(ctx, messages.Statements()["create"], map[string]any{
				"caller": sender, "invoker": sender, "kind": "send", "body": "first", "recipients": []string{person}, "max_replies": 1,
			}).Scan(&first); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				var err error
				if kind == "reply" {
					_, err = api.Reply(from, api.ReplyInput{ID: parent[0].ID, Body: "second"})
				} else {
					_, err = api.Send(from, api.SendInput{To: person, Body: "second"})
				}
				done <- err
			}()
			// Wait for an actual lock dependency, never infer blocking from elapsed time.
			for {
				var waiting bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_locks WHERE NOT granted AND pg_backend_pid() = ANY(pg_blocking_pids(pid)))`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if waiting {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("second writer finished before first commit: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(time.Millisecond):
				}
			}
			page(t, to, true, api.ListInput{}, 0)
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			one := 1
			for _, inbox := range []bool{false, true} {
				after := ""
				if !inbox {
					after = parent[0].ID
				}
				got := page(t, to, inbox, api.ListInput{After: after, Limit: &one}, 1)[0]
				if got.ID != first.ID {
					t.Fatal(got)
				}
				next := page(t, to, inbox, api.ListInput{After: got.ID}, 1)[0]
				if next.Body != "second" || next.Kind != kind {
					t.Fatal(next)
				}
				page(t, to, inbox, api.ListInput{After: next.ID}, 0)
			}
		})
	}
}
