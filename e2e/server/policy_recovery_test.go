package server_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5"
)

// Fail both the policy write and its independent recovery, as when storage
// remains unavailable past the recovery timeout. Restore it without restarting.
func policyRecovery(t *testing.T, db, origin string, request func(string, string, string, string, int) *http.Response) {
	t.Helper()
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	var schema string
	if err := conn.QueryRow(ctx, "SELECT schemaname FROM pg_tables WHERE tablename='policy'").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	table := pgx.Identifier{schema, "policy"}.Sanitize()
	_, err = conn.Exec(ctx, `CREATE FUNCTION stop_policy() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'storage unavailable'; END $$;
 CREATE TRIGGER stop_policy BEFORE INSERT OR UPDATE ON `+table+` FOR EACH ROW EXECUTE FUNCTION stop_policy()`)
	if err != nil {
		t.Fatal(err)
	}
	request("POST", "/invoke", `{"name":"permissions.define","input":{"name":"unavailable","scopes":[{"action":"invoke","name":"people.list"}]}}`, origin, 500)
	const list = `{"name":"people.list","input":{}}`
	request("POST", "/invoke", list, origin, 403)
	if _, err := conn.Exec(ctx, "DROP TRIGGER stop_policy ON "+table); err != nil {
		t.Fatal(err)
	}
	request("POST", "/invoke", list, origin, 200)
}
