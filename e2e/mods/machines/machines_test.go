package machines_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/e2e/mods/internal/demo"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/machines"
	"contextdrop.dev/context-drop/mods/machines/api"
	"contextdrop.dev/context-drop/mods/storage"
)

const id = "00000000-0000-4000-8000-000000000001"

// Exercise the relay's HTTP boundary with synthetic identities and no listener.
type client struct {
	relay *core.Runtime
	who   string
}

func (c client) Invoke(name string, input json.RawMessage) (json.RawMessage, error) {
	b, err := json.Marshal(core.Request{Name: name, Input: input})
	if err != nil {
		return nil, err
	}
	req := httptest.NewRequest("POST", "/invoke", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+c.who)
	w := httptest.NewRecorder()
	c.relay.ServeHTTP(w, req)
	var res core.Response
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		return nil, err
	}
	if res.Error != nil {
		return nil, res.Error
	}
	return res.Result, nil
}

func install(t *testing.T, db, namespace string, cfg machines.Config, fixtures ...string) *core.Runtime {
	t.Helper()
	r := core.New(core.Config{
		Authenticate: func(_ context.Context, who string) (core.Identity, error) {
			return core.Identity{Namespace: namespace, ID: who}, nil
		},
		Authorize: func(_ context.Context, _ core.Identity, a core.Access) bool {
			switch a.Owner.ID {
			case "storage":
				return a.Name == "storage.query" && len(a.Via) > 0 && a.Via[len(a.Via)-1].ID == api.Name
			case api.Name, "consumer":
				return a.Action == "invoke"
			}
			return false
		},
	})
	t.Cleanup(r.Close)
	h := modkit.NewHost(r, namespace)
	t.Cleanup(func() {
		if err := h.Close(); err != nil {
			t.Error(err)
		}
	})
	schema := storage.Schema{
		Mod: api.Name, Migrations: append(machines.Migrations(), fixtures...), Statements: machines.Statements(),
	}
	consumer := modkit.Definition{
		Name: "consumer", Requires: map[string]string{api.Name: "1.0.0"},
		Permissions: []string{api.GetMethod},
		Methods: map[string]modkit.Method{
			"owner": modkit.Handle("Resolve owner", func(ctx modkit.Context, in api.ByID) (string, error) {
				return api.ActiveOwner(ctx, in.ID)
			}),
		},
	}
	if err := h.Install(storage.Postgres(db, namespace, schema), machines.ModWithConfig(cfg), consumer); err != nil {
		t.Fatal(err)
	}
	return r
}

func requireCode(t *testing.T, err error, code string) {
	t.Helper()
	var e *core.Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("want %s, got %v", code, err)
	}
}

func TestDeviceLifecycle(t *testing.T) {
	db := demo.FreshDatabase(t)
	attempts := make(chan api.Machine, 2)
	cfg := machines.Config{
		OwnerForMachine: func(_ context.Context, machine string) (string, error) {
			if machine != id {
				return "", errors.New("unknown binding")
			}
			return "ada", nil
		},
		OnRevoke: func(_ context.Context, m api.Machine) error {
			attempts <- m
			if len(attempts) == 1 {
				return errors.New("cleanup failed")
			}
			return nil
		},
	}
	r := install(t, db, "primary", cfg)
	ada, bob, device := client{r, "person:ada"}, client{r, "person:bob"}, client{r, "machine:" + id}
	_, err := device.Invoke(api.RegisterMethod, json.RawMessage(`{"name":"desk","owner_id":"bob"}`))
	requireCode(t, err, "invalid_input")
	_, err = device.Invoke(api.HeartbeatMethod, json.RawMessage(`{"id":"other"}`))
	requireCode(t, err, "invalid_input")
	_, err = api.Heartbeat(device)
	requireCode(t, err, "not_found")

	in := api.RegisterInput{Name: " desk "}
	m, err := api.Register(device, in)
	if err != nil || m.ID != id || m.Name != "desk" || m.OwnerID != "ada" || m.CreatedAt.IsZero() || m.Online || m.LastSeenAt != nil {
		t.Fatal(m, err)
	}
	for _, c := range []client{ada, device} {
		owner, err := modkit.Invoke[string](c, "consumer.owner", api.ByID{ID: id})
		if err != nil || owner != "ada" {
			t.Fatal(owner, err)
		}
	}
	_, err = api.Get(bob, id)
	requireCode(t, err, "not_found")
	rename := api.RenameInput{ID: id, Name: " Ada's desk "}
	_, err = api.Rename(bob, rename)
	requireCode(t, err, "not_found")
	_, err = api.Revoke(bob, id)
	requireCode(t, err, "not_found")
	if len(attempts) != 0 {
		t.Fatal("unauthorized revoke ran hook")
	}
	_, err = api.Rename(device, rename)
	requireCode(t, err, "denied")
	renamed, err := api.Rename(ada, rename)
	if err != nil || renamed.Name != "Ada's desk" {
		t.Fatal(renamed, err)
	}
	seen, err := api.Heartbeat(device)
	if err != nil || !seen.Online || seen.LastSeenAt == nil {
		t.Fatal(seen, err)
	}
	again, err := api.Register(device, in)
	if err != nil || again.Name != renamed.Name || !again.CreatedAt.Equal(m.CreatedAt) || !again.Online ||
		again.LastSeenAt == nil || !again.LastSeenAt.Equal(*seen.LastSeenAt) {
		t.Fatal(again, err)
	}

	_, err = api.Revoke(ada, id)
	requireCode(t, err, "unavailable")
	gone, err := api.Get(ada, id)
	if err != nil || gone.RevokedAt == nil || gone.Online {
		t.Fatal(gone, err)
	}
	_, err = api.Heartbeat(device)
	requireCode(t, err, "not_found")
	_, err = api.Register(device, in)
	requireCode(t, err, "not_found")
	_, err = api.Get(device, id)
	requireCode(t, err, "not_found")
	_, err = api.Rename(ada, rename)
	requireCode(t, err, "not_found")
	_, err = modkit.Invoke[string](ada, "consumer.owner", api.ByID{ID: id})
	requireCode(t, err, "not_found")
	retry, err := api.Revoke(ada, id)
	if err != nil || retry.RevokedAt == nil || !retry.RevokedAt.Equal(*gone.RevokedAt) || len(attempts) != 2 {
		t.Fatal(retry, err, len(attempts))
	}
	for range 2 {
		got := <-attempts
		if got.ID != id || got.OwnerID != "ada" || got.Online || got.RevokedAt == nil || !got.RevokedAt.Equal(*gone.RevokedAt) {
			t.Fatal(got)
		}
	}
}

func TestOwnerPages(t *testing.T) {
	db := demo.FreshDatabase(t)
	r := install(t, db, "primary", machines.Config{})
	ada, bob := client{r, "person:ada"}, client{r, "person:bob"}
	for _, c := range []client{ada, bob, ada} {
		m, err := api.Register(c, api.RegisterInput{Name: "desk"})
		if err != nil || m.ID == "" || "person:"+m.OwnerID != c.who {
			t.Fatal(m, err)
		}
	}
	rows, err := api.List(ada, api.ListInput{})
	if err != nil || len(rows) != 2 || rows[0].ID >= rows[1].ID || rows[0].OwnerID != "ada" || rows[1].OwnerID != "ada" {
		t.Fatal(rows, err)
	}
	if _, err := api.Revoke(ada, rows[1].ID); err != nil {
		t.Fatal(err)
	}
	page := api.ListInput{Limit: new(1)}
	for i, want := range rows {
		got, err := api.List(ada, page)
		if err != nil || len(got) != 1 || got[0].ID != want.ID || (got[0].RevokedAt != nil) != (i == 1) {
			t.Fatal(got, err)
		}
		page.After = want.ID
	}
	other := client{install(t, db, "other", machines.Config{}), ada.who}
	empty, err := api.List(other, api.ListInput{})
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatal(empty, err)
	}
	_, err = api.Get(other, rows[0].ID)
	requireCode(t, err, "not_found")
}

func TestExpiredPresenceAndOwnerMismatch(t *testing.T) {
	// Seed a stale heartbeat without sleeping or changing the production clock.
	r := install(t, demo.FreshDatabase(t), "primary", machines.Config{
		OwnerForMachine: func(context.Context, string) (string, error) { return "bob", nil },
	}, `INSERT INTO machines (id, owner_id, name, created_at, last_seen_at)
		VALUES ('`+id+`', 'ada', 'desk', now() - interval '1 day', now() - interval '91 seconds')`)
	device := client{r, "machine:" + id}
	_, err := api.Register(device, api.RegisterInput{Name: "other"})
	requireCode(t, err, "not_found")
	m, err := api.Get(device, id)
	if err != nil || m.Online || m.LastSeenAt == nil || m.OwnerID != "ada" || m.Name != "desk" {
		t.Fatal(m, err)
	}
	fresh, err := api.Heartbeat(device)
	if err != nil || !fresh.Online || fresh.LastSeenAt == nil || !fresh.LastSeenAt.After(*m.LastSeenAt) {
		t.Fatal(fresh, err)
	}
}
