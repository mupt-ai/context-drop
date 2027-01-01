package organizations

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/storage"
	"github.com/jackc/pgx/v5"
)

func TestDurableProvisioning(t *testing.T) {
	url := os.Getenv("CONTEXT_DROP_TEST_POSTGRES")
	if url == "" {
		t.Skip("set CONTEXT_DROP_TEST_POSTGRES to run queue integration")
	}
	ns := rand.Text()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	schema := storage.SchemaName(ns, Name)
	defer func() {
		for _, s := range []string{schema, storage.SchemaName(ns, "storage")} {
			if _, err := conn.Exec(ctx, "DROP SCHEMA IF EXISTS "+s+" CASCADE"); err != nil {
				t.Error(err)
			}
		}
	}()
	r := core.New(core.Config{
		Authenticate: func(_ context.Context, id string) (core.Identity, error) {
			return core.Identity{Namespace: ns, ID: id}, nil
		},
		Authorize: func(context.Context, core.Identity, core.Access) bool { return true },
	})
	defer r.Close()
	install := func() *modkit.Host {
		h := modkit.NewHost(r, ns)
		db := storage.Postgres(url, ns, storage.Schema{Mod: Name, Migrations: Migrations(), Statements: Statements()})
		if err := h.Install(db, Mod(Config{DomainSuffix: "orgs.example.org", VerifiedEmail: verified})); err != nil {
			t.Fatal(err)
		}
		return h
	}
	host := install()
	defer func() { host.Close() }()
	call := func(id, slug string) core.Response {
		req := core.Request{Name: "organizations.list", Input: json.RawMessage(`{}`)}
		if slug != "" {
			req.Name = "organizations.create"
			req.Input, _ = json.Marshal(Create{Slug: slug})
		}
		data, _ := json.Marshal(req)
		request := httptest.NewRequest("POST", "/invoke", bytes.NewReader(data))
		request.Header.Set("Authorization", "Bearer "+id)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, request)
		var out core.Response
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Errorf("relay response %s", rec.Body)
		}
		return out
	}
	const bob = "person:00000000-0000-0000-0000-000000000002"
	check := func(status string) {
		t.Helper()
		out := call(alice, "acme")
		want := Organization{Slug: "acme", URL: "https://acme.orgs.example.org", Status: status}
		var got Organization
		if out.Error != nil || json.Unmarshal(out.Result, &got) != nil || got != want {
			t.Fatalf("create: %s %v", out.Result, out.Error)
		}
		list := call(alice, "")
		expected, _ := json.Marshal([]Organization{want})
		if !bytes.Equal(list.Result, expected) {
			t.Fatalf("list: %s %v", list.Result, list.Error)
		}
	}
	check("queued")
	if e := call(bob, "acme").Error; e == nil || e.Code != "conflict" {
		t.Fatalf("other owner: %v", e)
	}
	if got := string(call(bob, "").Result); got != "[]" {
		t.Fatalf("other owner list: %s", got)
	}
	if err := host.Close(); err != nil {
		t.Fatal(err)
	}
	host = install()
	var first Job
	worked, err := ProcessOne(ctx, host, func(_ context.Context, j Job) error {
		first = j
		check("provisioning")
		return errors.New("private failure")
	})
	if !worked || err == nil || strings.Contains(err.Error(), "private") || first.ID == "" || first.OwnerID != alice || first.OwnerEmail != "owner@example.org" || first.URL != "https://acme.orgs.example.org" || first.Slug != "acme" {
		t.Fatalf("first attempt: %v %v", worked, err)
	}
	check("queued")
	if _, err := conn.Exec(ctx, "UPDATE "+schema+".reservations SET due=now()"); err != nil {
		t.Fatal(err)
	}
	// Simulate lease expiry while the first worker is still in its callback.
	worked, err = ProcessOne(ctx, host, func(_ context.Context, j Job) error {
		if j != first {
			t.Fatal("changed payload on redelivery")
		}
		if _, err := conn.Exec(ctx, "UPDATE "+schema+".reservations SET due=now()"); err != nil {
			t.Fatal(err)
		}
		ok, err := ProcessOne(ctx, host, func(_ context.Context, retry Job) error {
			if retry != first {
				t.Fatal("changed job after lease expiry")
			}
			return nil
		})
		if !ok || err != nil {
			t.Fatalf("reclaim: %v %v", ok, err)
		}
		return errors.New("stale")
	})
	if !worked || err == nil {
		t.Fatalf("stale worker: %v %v", worked, err)
	}
	check("ready")
	results := make(chan core.Response, 4)
	for _, slug := range []string{"second", "third", "fourth", "fifth"} {
		go func() { results <- call(alice, slug) }()
	}
	accepted := 0
	for range 4 {
		out := <-results
		if out.Error == nil {
			accepted++
		} else if out.Error.Code != "conflict" {
			t.Error(out.Error)
		}
	}
	if accepted != 2 {
		t.Fatalf("accepted %d more reservations, want 2", accepted)
	}
}
