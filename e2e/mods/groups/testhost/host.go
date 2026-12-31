// Package testhost assembles a native relay with synthetic identities for
// group and attachment integration tests. Requests stay in process.
package testhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/groups"
	"contextdrop.dev/context-drop/mods/storage"
)

type Host struct {
	relay *core.Runtime
	host  *modkit.Host
}

func Start(t *testing.T, db, ns string, schemas []storage.Schema, extra ...modkit.Definition) *Host {
	t.Helper()
	r := core.New(core.Config{
		Authenticate: func(_ context.Context, token string) (core.Identity, error) {
			return core.Identity{Namespace: ns, ID: token}, nil
		},
		Authorize: func(context.Context, core.Identity, core.Access) bool { return true },
	})
	h := &Host{r, modkit.NewHost(r, ns)}
	t.Cleanup(func() { h.Close(t) })
	schemas = append(schemas, storage.Schema{Mod: "groups", Migrations: groups.Migrations(), Statements: groups.Statements()})
	defs := []modkit.Definition{storage.Postgres(db, ns, schemas...), groups.Mod()}
	if err := h.host.Install(append(defs, extra...)...); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *Host) Close(t *testing.T) {
	t.Helper()
	if h.host == nil {
		return
	}
	if err := h.host.Close(); err != nil {
		t.Error(err)
	}
	h.host = nil
	h.relay.Close()
}

type client struct {
	relay  *core.Runtime
	caller string
}

func (h *Host) As(id string) modkit.Invoker { return client{h.relay, id} }

func (c client) Invoke(name string, input json.RawMessage) (json.RawMessage, error) {
	body, err := json.Marshal(core.Request{Name: name, Input: input})
	if err != nil {
		return nil, err
	}
	req := httptest.NewRequest("POST", "/invoke", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+c.caller)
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

func Reject(t *testing.T, err error, code string) {
	t.Helper()
	var e *core.Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("want %s, got %v", code, err)
	}
}
