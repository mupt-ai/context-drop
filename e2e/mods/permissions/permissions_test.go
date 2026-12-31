package permissions_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/e2e/mods/internal/demo"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/permissions"
	"contextdrop.dev/context-drop/mods/permissions/api"
	"contextdrop.dev/context-drop/mods/storage"
	store "contextdrop.dev/context-drop/mods/storage/api"
)

// Exercise the real HTTP dispatcher and typed clients without opening sockets.
type client struct {
	h   *modkit.Host
	id  string
	ctx context.Context
}

func (c client) Invoke(name string, in json.RawMessage) (json.RawMessage, error) {
	b, err := json.Marshal(core.Request{Name: name, Input: in})
	if err != nil {
		return nil, err
	}
	req := httptest.NewRequest("POST", "/invoke", bytes.NewReader(b))
	if c.ctx != nil {
		req = req.WithContext(c.ctx)
	}
	req.Header.Set("Authorization", "Bearer "+c.id)
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, req)
	var r core.Response
	if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil {
		return nil, err
	}
	if r.Error != nil {
		return nil, r.Error
	}
	return r.Result, nil
}

func TestPostgres(t *testing.T) {
	db := demo.FreshDatabase(t)
	exercise(t, func() modkit.Definition {
		return storage.Postgres(db, "org", storage.Schema{Mod: api.Name, Migrations: permissions.Migrations(), Statements: permissions.Statements()})
	}, nil)
}

type saveFault struct {
	beforeCommit      bool
	cancelAfterCommit context.CancelFunc
	failReload        bool
}

// Only the named SQL statements are substituted in this version.
func TestRelay(t *testing.T) {
	var row struct {
		Revision  string        `json:"revision"`
		Directory api.Directory `json:"directory"`
	}
	var mu sync.Mutex
	fail := make(chan saveFault, 1)
	var failLoad bool
	query := func(c modkit.Context, in store.Statement) ([]any, error) {
		mu.Lock()
		defer mu.Unlock()
		if c.Invoker().ID != api.Name || !c.Invoker().Provider {
			return nil, errors.New("wrong invoker")
		}
		switch in.Name {
		case "load":
			if failLoad {
				failLoad = false
				return nil, errors.New("load unavailable")
			}
			if row.Revision == "" {
				if err := json.Unmarshal(in.Args, &row.Directory); err != nil {
					return nil, err
				}
			}
			row.Revision = rand.Text()
			return []any{row}, nil
		case "save":
			var next = row
			if err := json.Unmarshal(in.Args, &next); err != nil {
				return nil, err
			}
			if next.Revision != row.Revision {
				return []any{}, nil
			}
			select {
			case fault := <-fail:
				if fault.beforeCommit {
					return nil, errors.New("save unavailable")
				}
				row = next
				row.Revision = rand.Text()
				failLoad = fault.failReload
				if fault.cancelAfterCommit != nil {
					fault.cancelAfterCommit()
					<-c.Done()
					return nil, c.Err()
				}
				return nil, errors.New("lost commit response")
			default:
				row = next
				row.Revision = rand.Text()
			}
			return []any{row.Revision}, nil
		}
		return nil, errors.New("unknown statement")
	}
	exercise(t, func() modkit.Definition {
		return modkit.Definition{Name: store.Name, Version: "1.1.0", Methods: map[string]modkit.Method{"query": modkit.Handle("Test storage", query)}}
	}, fail)
}

func exercise(t *testing.T, db func() modkit.Definition, fail chan<- saveFault) {
	ctx := t.Context()
	var disabled atomic.Bool
	start := func() (*permissions.Policy, *modkit.Host) {
		p := permissions.New(permissions.Config{Namespace: "org", Active: func(id string) bool { return id != "person:unknown" && !(disabled.Load() && id == "machine:a") }})
		r := core.New(core.Config{Authorize: p.Authorize, Authenticate: func(_ context.Context, id string) (core.Identity, error) {
			return core.Identity{Namespace: "org", ID: id}, nil
		}})
		t.Cleanup(r.Close)
		h := modkit.NewHost(r, "org")
		t.Cleanup(func() {
			if err := h.Close(); err != nil {
				t.Error(err)
			}
		})
		app := modkit.Definition{Name: "docs", Version: "1.0.0", Methods: map[string]modkit.Method{"read": modkit.Handle("Read", func(modkit.Context, struct{}) (bool, error) { return true, nil })}}
		if err := h.Install(db(), p.Mod(), app); err != nil {
			t.Fatal(err)
		}
		if err := p.Reload(ctx, h); err != nil {
			t.Fatal(err)
		}
		return p, h
	}
	p, h := start()
	owner := client{h, "person:a", ctx}
	machine := client{h, "machine:a", ctx}
	agent := client{h, "agent:a", ctx}
	key := client{h, "key:a", ctx}
	read := api.Scope{Action: "invoke", Name: "docs.read"}
	write := api.Scope{Action: "invoke", Name: "docs.write"}
	role := api.Role{Name: "editor", Scopes: []api.Scope{read, write}}
	reject := func(err error) {
		t.Helper()
		var e *core.Error
		if !errors.As(err, &e) || e.Code != "denied" {
			t.Fatalf("want denied, got %v", err)
		}
	}
	access := func(c client, want bool) {
		t.Helper()
		_, err := c.Invoke(read.Name, json.RawMessage("{}"))
		if !want {
			reject(err)
		} else if err != nil {
			t.Fatal(err)
		}
	}
	access(owner, false)
	reject(p.BootstrapOwner(ctx, h, machine.id))
	reject(p.BootstrapOwner(ctx, h, "person:unknown"))
	for range 2 {
		if err := p.BootstrapOwner(ctx, h, owner.id); err != nil {
			t.Fatal(err)
		}
	}
	reject(p.BootstrapOwner(ctx, h, "person:b"))
	access(owner, true)
	_, err := api.Define(machine, role)
	reject(err)
	if _, err := api.Define(owner, role); err != nil {
		t.Fatal(err)
	}
	if _, err := api.Define(owner, role); err == nil {
		t.Fatal("replaced immutable role")
	}
	parent, err := api.Grant(owner, api.GrantInput{Principal: machine.id, Role: role.Name, Delegable: true})
	if err != nil {
		t.Fatal(err)
	}
	access(machine, true)
	access(agent, false)
	in := api.DelegateInput{Principal: agent.id, Parent: parent.ID, Scopes: []api.Scope{read}}
	_, err = api.Delegate(key, in)
	reject(err)
	wide := in
	wide.Scopes = []api.Scope{{Action: "subscribe", Name: read.Name}}
	_, err = api.Delegate(machine, wide)
	reject(err)
	child, err := api.Delegate(machine, in)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := api.Check(agent, write); err != nil || ok {
		t.Fatalf("unexpected scope %v %v", ok, err)
	}
	access(agent, true)
	disabled.Store(true)
	access(machine, false)
	access(agent, false)
	disabled.Store(false)
	access(agent, true)
	d, err := api.List(key)
	if err != nil || len(d.Grants) != 0 || len(d.Roles) != 0 || d.Owner != "" {
		t.Fatalf("visibility %+v %v", d, err)
	}
	_, err = api.Revoke(machine, parent.ID)
	reject(err)
	if _, err := api.Revoke(machine, child.ID); err != nil {
		t.Fatal(err)
	}
	access(agent, false)
	if _, err := api.Delegate(machine, in); err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	p, h = start()
	agent.h = h
	owner.h = h
	machine.h = h
	access(agent, true)
	if fail != nil {
		// A rejected write must preserve both grants from storage.
		fail <- saveFault{beforeCommit: true}
		if _, err := api.Revoke(owner, parent.ID); err == nil {
			t.Fatal("expected failed revoke")
		}
		access(machine, true)
		access(agent, true)

		// Cancel the request after storage commits. The HTTP response may
		// precede recovery, so wait for the owner to see the committed revoke.
		cancelled := owner
		var cancel context.CancelFunc
		cancelled.ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		fail <- saveFault{cancelAfterCommit: cancel}
		if _, err := api.Revoke(cancelled, parent.ID); err == nil || cancelled.ctx.Err() == nil {
			t.Fatal("expected cancelled revoke")
		}
		deadline := time.Now().Add(3 * time.Second)
		for {
			d, err = api.List(owner)
			if err == nil && len(d.Grants) == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("policy did not recover: %+v %v", d, err)
			}
			time.Sleep(time.Millisecond)
		}
		access(owner, true)
		access(machine, false)
		access(agent, false)
		parent, err = api.Grant(owner, api.GrantInput{Principal: machine.id, Role: role.Name})
		if err != nil {
			t.Fatal(err)
		}
		access(machine, true)
		// If both the save response and recovery load fail, stay closed.
		fail <- saveFault{failReload: true}
	}
	_, err = api.Revoke(owner, parent.ID)
	if fail != nil {
		if err == nil {
			t.Fatal("expected ambiguous commit")
		}
		access(owner, false)
		access(machine, false)
		if err := p.Reload(ctx, h); err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	access(agent, false)
	access(machine, false)
	if err := p.Reload(ctx, h); err != nil {
		t.Fatal(err)
	}
	d, err = api.List(owner)
	if err != nil || len(d.Grants) != 0 || len(d.Roles) != 1 {
		t.Fatalf("persisted policy %+v %v", d, err)
	}
}
