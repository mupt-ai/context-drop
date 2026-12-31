package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/counter"
	"github.com/jackc/pgx/v5"
)

// Use fresh namespaces on the same database to exercise real tenant boundaries.
func database(t *testing.T, owners ...string) (string, string) {
	t.Helper()
	url := os.Getenv("CONTEXT_DROP_TEST_POSTGRES")
	if url == "" {
		t.Skip("set CONTEXT_DROP_TEST_POSTGRES to run storage integration tests")
	}
	ns := rand.Text()
	t.Cleanup(func() {
		ctx := context.Background()
		conn, err := pgx.Connect(ctx, url)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close(ctx)
		for _, owner := range append(owners, "storage") {
			if _, err := conn.Exec(ctx, "DROP SCHEMA IF EXISTS "+schemaName(ns, owner)+" CASCADE"); err != nil {
				t.Error(err)
			}
		}
	})
	return url, ns
}

func testRelay(t *testing.T) *core.Runtime {
	r := core.New(core.Config{
		Authenticate: func(_ context.Context, token string) (core.Identity, error) {
			return core.Identity{Namespace: token, ID: "user"}, nil
		},
		Authorize: func(context.Context, core.Identity, core.Access) bool { return true },
	})
	t.Cleanup(r.Close)
	return r
}

func install(t *testing.T, r *core.Runtime, ns string, mods ...modkit.Definition) *modkit.Host {
	t.Helper()
	h := modkit.NewHost(r, ns)
	t.Cleanup(func() {
		if err := h.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := h.Install(mods...); err != nil {
		t.Fatal(err)
	}
	return h
}

func call(t *testing.T, r *core.Runtime, ns, name string, in any) core.Response {
	t.Helper()
	data, err := json.Marshal(core.Request{Name: name, Input: raw(t, in)})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/invoke", bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer "+ns)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	var out core.Response
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Errorf("%s: %s", name, rec.Body)
	}
	return out
}

func raw(t *testing.T, in any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func expect(t *testing.T, r *core.Runtime, ns, name string, in any, want string) {
	t.Helper()
	res := call(t, r, ns, name, in)
	if res.Error != nil || string(res.Result) != want {
		t.Fatalf("%s: got %s %v, want %s", name, res.Result, res.Error, want)
	}
}

// Give a test mod access to only the methods it declares.
func consumer(name string, methods ...string) modkit.Definition {
	d := modkit.Definition{Name: name, Requires: map[string]string{"storage": "1.1.0"}, Methods: map[string]modkit.Method{}}
	for _, method := range methods {
		target := "storage." + method
		d.Permissions = append(d.Permissions, target)
		d.Methods[method] = modkit.Handle("Exercise "+target, func(ctx modkit.Context, in json.RawMessage) (json.RawMessage, error) {
			return ctx.Invoke(target, in)
		})
	}
	return d
}

func TestPostgresRelational(t *testing.T) {
	url, a := database(t, "people", "teams")
	_, b := database(t, "people")
	r := testRelay(t)
	people := Schema{Mod: "people", Migrations: []string{"CREATE TABLE entries (name text PRIMARY KEY)"}, Statements: map[string]string{
		"big": `INSERT INTO entries VALUES ($1::jsonb->>'name') RETURNING to_jsonb(repeat('a',1048576))`,
		"add": `INSERT INTO entries VALUES ($1::jsonb->>'name') RETURNING to_jsonb(name)`,
		"all": `SELECT to_jsonb(name) FROM entries WHERE $1::jsonb IS NOT NULL ORDER BY name`,
	}}
	teams := people
	teams.Mod = "teams"
	teams.Statements = map[string]string{"all": people.Statements["all"]}
	mod := consumer("people", "query", "transaction")
	h := install(t, r, a, mod, consumer("teams", "query"), Postgres(url, a, people, teams))
	install(t, r, b, mod, Postgres(url, b, people))
	add := func(name string) statement {
		return statement{Name: "add", Args: raw(t, map[string]string{"name": name})}
	}
	all := statement{Name: "all", Args: raw(t, struct{}{})}
	for _, name := range []string{"storage.query", "teams.query"} {
		if res := call(t, r, a, name, add("invalid")); res.Error == nil || res.Error.Code != "denied" {
			t.Fatal(name, res)
		}
	}
	// SQL and the schema cannot be supplied by the caller.
	if res := call(t, r, a, "people.query", map[string]any{"name": "all", "args": nil, "sql": "SELECT 1", "owner": "teams"}); res.Error == nil || res.Error.Code != "invalid_input" {
		t.Fatal(res)
	}
	if res := call(t, r, a, "people.query", statement{Name: "big", Args: add("oversized").Args}); res.Error == nil || res.Error.Code != "too_large" {
		t.Fatal("expected oversized result to roll back", res.Error)
	}
	tx := batch{Statements: []statement{add("a'b"), add("two"), all}}
	expect(t, r, a, "people.transaction", tx, `[["a'b"],["two"],["a'b","two"]]`)
	if res := call(t, r, a, "people.transaction", batch{Statements: []statement{add("lost"), add("two")}}); res.Error == nil {
		t.Fatal("duplicate key committed")
	}
	expect(t, r, a, "people.query", all, `["a'b","two"]`)
	expect(t, r, a, "teams.query", all, "[]")
	expect(t, r, b, "people.query", all, "[]")
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	people.Migrations = append(people.Migrations, "ALTER TABLE entries ADD COLUMN active boolean DEFAULT true")
	people.Statements["all"] = `SELECT to_jsonb(name) FROM entries WHERE active AND $1::jsonb IS NOT NULL ORDER BY name`
	install(t, r, a, mod, Postgres(url, a, people))
	expect(t, r, a, "people.query", all, `["a'b","two"]`)
}

func TestPostgresMigrations(t *testing.T) {
	url, ns := database(t, "items")
	schema := Schema{Mod: "items", Migrations: []string{"CREATE TABLE items(id integer PRIMARY KEY)", "INVALID SQL"}}
	try := func(s Schema) error {
		h := modkit.NewHost(testRelay(t), ns)
		defer h.Close()
		return h.Install(Postgres(url, ns, s))
	}
	if err := try(schema); err == nil || !strings.Contains(err.Error(), "migration 2") {
		t.Fatalf("expected failure, got %v", err)
	}
	conn, err := pgx.Connect(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(t.Context())
	var absent bool
	if err := conn.QueryRow(t.Context(), "SELECT to_regnamespace($1) IS NULL", schemaName(ns, "items")).Scan(&absent); err != nil || !absent {
		t.Fatal("partial migration", err)
	}
	schema.Migrations[1] = "CREATE INDEX idx ON items(id)"
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if err := try(schema); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if err := try(Schema{Mod: "items", Migrations: schema.Migrations[:1]}); err == nil || !strings.Contains(err.Error(), "missing migration") {
		t.Fatal(err)
	}
	schema.Migrations[0] += " "
	if err := try(schema); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatal(err)
	}
}

func TestPostgresKV(t *testing.T) {
	url, a := database(t)
	_, b := database(t)
	r := testRelay(t)
	mod := consumer("alpha", "get", "set", "list", "delete", "cas")
	h := install(t, r, a, counter.Mod(), mod, consumer("beta", "get"), Postgres(url, a))
	install(t, r, b, counter.Mod(), mod, Postgres(url, b))
	k := lookup{Key: "%_"}
	rev := call(t, r, a, "alpha.set", write{Key: k.Key, Value: raw(t, nil)})
	var id string
	if rev.Error != nil || json.Unmarshal(rev.Result, &id) != nil || id == "" {
		t.Fatal(rev.Error)
	}
	expect(t, r, a, "alpha.get", k, fmt.Sprintf(`{"value":null,"revision":%q}`, id))
	expect(t, r, a, "beta.get", k, `{"value":null,"revision":""}`)
	expect(t, r, b, "alpha.get", k, `{"value":null,"revision":""}`)
	expect(t, r, a, "alpha.cas", swap{Key: k.Key, Value: raw(t, 1), Expected: ""}, "false")
	expect(t, r, a, "alpha.cas", swap{Key: k.Key, Value: raw(t, 1), Expected: id}, "true")
	expect(t, r, a, "alpha.cas", swap{Key: k.Key, Value: raw(t, 2), Expected: id}, "false")
	expect(t, r, a, "alpha.cas", swap{Key: "other", Value: raw(t, 1), Expected: ""}, "true")
	expect(t, r, a, "alpha.list", query{Prefix: "%_"}, `["%_"]`)
	expect(t, r, a, "alpha.delete", k, "true")
	expect(t, r, a, "alpha.delete", k, "false")
	const n = 8
	got := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			res := call(t, r, a, "counter.increment", struct{}{})
			if res.Error != nil {
				t.Error(res.Error)
			}
			got[i] = string(res.Result)
		})
	}
	wg.Wait()
	for i := range n {
		if !slices.Contains(got, fmt.Sprint(i+1)) {
			t.Fatal(got)
		}
	}
	expect(t, r, b, "counter.increment", struct{}{}, "1")
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	install(t, r, a, counter.Mod(), Postgres(url, a))
	expect(t, r, a, "counter.increment", struct{}{}, fmt.Sprint(n+1))
}
