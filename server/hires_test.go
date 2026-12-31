package server

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"contextdrop.dev/context-drop/mods/auth"
	"contextdrop.dev/context-drop/mods/hires"
	"contextdrop.dev/context-drop/mods/storage"
	"github.com/jackc/pgx/v5"
)

func TestWorkerStorageGuards(t *testing.T) {
	db := os.Getenv("CONTEXT_DROP_TEST_POSTGRES")
	if db == "" {
		t.Skip("set CONTEXT_DROP_TEST_POSTGRES to run with Postgres")
	}
	ctx := t.Context()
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
	exec := func(sql string) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	// Run the production statements and migrations. All fixture schemas and
	// rows are transaction-local; CREATE SCHEMA refuses any existing schema.
	authSchema := storage.SchemaName(namespace, "auth")
	exec("CREATE SCHEMA " + authSchema + "; SET LOCAL search_path TO " + authSchema + ", pg_temp")
	for _, sql := range auth.Migrations() {
		exec(sql)
	}
	exec(`INSERT INTO accounts (person_id,email,google,owner)
 VALUES ('00000000-0000-0000-0000-000000000001','owner@example.test','synthetic',true);
 INSERT INTO credentials (id,person_id,kind,label,digest,expires_at,revoked_at) VALUES
 ('00000000-0000-0000-0000-000000000003','00000000-0000-0000-0000-000000000001','agent',
  '00000000-0000-0000-0000-000000000002','fixture-old',now()+interval '1 hour',now()),
 ('00000000-0000-0000-0000-000000000004','00000000-0000-0000-0000-000000000001','agent',
  '00000000-0000-0000-0000-000000000002','fixture-current',now()+interval '1 hour',NULL)`)
	hireSchema := storage.SchemaName(namespace, "hires")
	exec("CREATE SCHEMA " + hireSchema + "; SET LOCAL search_path TO " + hireSchema + ", pg_temp")
	for _, sql := range hires.Migrations() {
		exec(sql)
	}
	exec(`INSERT INTO hires (id,owner,name,model,instructions)
 VALUES ('00000000-0000-0000-0000-000000000002','person:00000000-0000-0000-0000-000000000001','Fixture','offline','')`)

	statements := hireStatements(nil)
	statement := statements["bindWorker"]
	bind := func(credential string) error {
		args, err := json.Marshal(map[string]string{
			"id": "00000000-0000-0000-0000-000000000002", "actor": "person:00000000-0000-0000-0000-000000000001",
			"credential": credential,
		})
		if err != nil {
			t.Fatal(err)
		}
		var bound bool
		err = tx.QueryRow(ctx, statement, args).Scan(&bound)
		if err == nil && !bound {
			t.Fatal("binding returned false")
		}
		return err
	}
	const current = "00000000-0000-0000-0000-000000000004"
	if err := bind(current); err != nil {
		t.Fatal("bind live worker", err)
	}
	t.Run("binding", func(t *testing.T) {
		if err := bind("00000000-0000-0000-0000-000000000003"); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("revoked worker binding: expected no row, got %v", err)
		}
		var retained string
		if err := tx.QueryRow(ctx, `SELECT worker_credential::text FROM hires`).Scan(&retained); err != nil || retained != current {
			t.Fatal("live worker binding not retained", retained, err)
		}
	})
	exec(`UPDATE hires SET submitted=1;
 INSERT INTO turns (id,sequence,sender,text) SELECT id,1,owner,'fixture' FROM hires`)
	input, err := json.Marshal(map[string]string{
		"id": "00000000-0000-0000-0000-000000000002", "actor": "agent:00000000-0000-0000-0000-000000000002",
		"credential": current, "lease": "00000000-0000-0000-0000-000000000005", "memory": "finished",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, operation := range []string{"claim", "renew", "finish"} {
		t.Run(operation, func(t *testing.T) {
			fixture, err := tx.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer fixture.Rollback(ctx)
			if operation != "claim" {
				if _, err := fixture.Exec(ctx, `UPDATE hires SET lease='00000000-0000-0000-0000-000000000005',
 expires_at=now()+interval '1 minute', lease_limit=now()+interval '10 minutes'`); err != nil {
					t.Fatal(err)
				}
			}
			setExpiry := func(expiry string) {
				t.Helper()
				if _, err := fixture.Exec(ctx, "UPDATE "+authSchema+".credentials SET expires_at=now()+$2::interval WHERE id=$1", current, expiry); err != nil {
					t.Fatal(err)
				}
			}
			statement := statements[operation]
			var output json.RawMessage
			setExpiry("-1 minute")
			if err := fixture.QueryRow(ctx, statement, input).Scan(&output); !errors.Is(err, pgx.ErrNoRows) {
				t.Fatal("expired worker credential: expected no row, got", err)
			}
			setExpiry("1 hour")
			if err := fixture.QueryRow(ctx, statement, input).Scan(&output); err != nil {
				t.Fatal("live worker credential", err)
			}
		})
	}
}
