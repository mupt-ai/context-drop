package modkit_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/counter"
	"contextdrop.dev/context-drop/mods/storage"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func relay(t *testing.T, policy func(context.Context, core.Identity, core.Access) bool) (*core.Runtime, string) {
	t.Helper()
	if policy == nil {
		policy = func(context.Context, core.Identity, core.Access) bool { return true }
	}
	r := core.New(core.Config{
		Authenticate: func(_ context.Context, token string) (core.Identity, error) {
			return core.Identity{Namespace: token, ID: "alice"}, nil
		},
		Authorize: policy,
	})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	t.Cleanup(r.Close)
	return r, srv.URL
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

func request(url, ns, name string, input any) (string, error) {
	body, err := json.Marshal(map[string]any{"name": name, "input": input})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequest("POST", url+"/invoke", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+ns)
	res, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var response core.Response
	if err := json.NewDecoder(res.Body).Decode(&response); err != nil {
		return "", err
	}
	if response.Error != nil {
		return "", response.Error
	}
	return string(response.Result), nil
}

func check(t *testing.T, url, ns, name, want string) {
	t.Helper()
	got, err := request(url, ns, name, struct{}{})
	if err != nil || got != want {
		t.Fatalf("%s: got %q, %v, want %q", name, got, err, want)
	}
}

func denied(t *testing.T, url, name string, input any) {
	t.Helper()
	_, err := request(url, "a", name, input)
	var e *core.Error
	if !errors.As(err, &e) || e.Code != "denied" {
		t.Fatalf("%s: expected denial, got %v", name, err)
	}
}

func TestCounterComposition(t *testing.T) {
	var deny atomic.Bool
	r, url := relay(t, func(_ context.Context, subject core.Identity, a core.Access) bool {
		if a.Name == "storage.cas" && subject.ID == "counter" && deny.Load() {
			return false
		}
		return true
	})
	db := storage.Mod()
	other := counter.Mod()
	other.Name = "other"
	h := install(t, r, "a", counter.Mod(), other, db)
	install(t, r, "b", counter.Mod(), db)
	if h.List()[0].Name != "storage" {
		t.Fatal("dependency started after its consumer")
	}
	denied(t, url, "storage.get", map[string]string{"key": "count"})
	deny.Store(true)
	denied(t, url, "counter.increment", struct{}{})
	deny.Store(false)
	check(t, url, "a", "counter.increment", "1")
	check(t, url, "a", "other.increment", "1")
	check(t, url, "b", "counter.increment", "1")
	check(t, url, "a", "counter.increment", "2")
	const n = 12
	got := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			result, err := request(url, "a", "counter.increment", struct{}{})
			if err != nil {
				t.Error(err)
			}
			got[i] = result
		})
	}
	wg.Wait()
	for i := range n {
		if !slices.Contains(got, fmt.Sprint(i+3)) {
			t.Fatalf("lost increment: %v", got)
		}
	}
	if err := h.Uninstall("storage"); err == nil {
		t.Fatal("removed live dependency")
	}
	if err := h.Uninstall("counter"); err != nil {
		t.Fatal(err)
	}
	denied(t, url, "counter.increment", struct{}{})
	if err := h.Install(counter.Mod()); err != nil {
		t.Fatal(err)
	}
	check(t, url, "a", "counter.increment", fmt.Sprint(n+3))
}

func TestNativeAndSocketSubscribers(t *testing.T) {
	var revoked atomic.Bool
	r, url := relay(t, func(_ context.Context, s core.Identity, a core.Access) bool {
		return !(a.Action == "subscribe" && s.ID == "observer" && revoked.Load())
	})
	var seen atomic.Int64
	observer := modkit.Definition{Name: "observer", Requires: map[string]string{"counter": "*"},
		Subscriptions: map[string]modkit.Listener{"counter.incremented": modkit.On(func(c modkit.Context, n int64) error {
			if c.Invoker().ID != "counter" || c.Caller().ID != "alice" || c.Self().ID != "observer" || c.Self().Namespace != "a" {
				t.Error("wrong event provenance")
			}
			seen.Store(n)
			return nil
		})},
	}
	h := install(t, r, "a", observer, counter.Mod(), storage.Mod())
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, url+"/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer a"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	receive := func(op string) core.Response {
		var res core.Response
		if err := wsjson.Read(ctx, ws, &res); err != nil || res.Op != op || res.Error != nil {
			t.Fatalf("expected %s: %+v, %v", op, res, err)
		}
		return res
	}
	receive("connected")
	for _, req := range []core.Request{
		{ID: "1", Op: "subscribe", Name: "counter.incremented"},
		{ID: "2", Op: "invoke", Name: "counter.increment", Input: json.RawMessage("{}")},
	} {
		if err := wsjson.Write(ctx, ws, req); err != nil {
			t.Fatal(err)
		}
		if req.Op == "invoke" {
			e := receive("event")
			if string(e.Input) != "1" || len(e.Access.Via) != 1 || e.Access.Via[0].ID != "counter" {
				t.Fatal(e)
			}
		}
		receive("result")
	}
	if seen.Load() != 1 {
		t.Fatal("no local event")
	}
	revoked.Store(true)
	check(t, url, "a", "counter.increment", "2")
	revoked.Store(false)
	if err := h.Uninstall("observer"); err != nil {
		t.Fatal(err)
	}
	check(t, url, "a", "counter.increment", "3")
	if seen.Load() != 1 {
		t.Fatal("revoked or removed listener called")
	}
}

func TestGraphAndGrants(t *testing.T) {
	r, url := relay(t, nil)
	h := install(t, r, "a")
	db := storage.Mod()
	c := counter.Mod()
	c.Requires["storage"] = "2.0.0"
	if h.Install(c, db) == nil {
		t.Fatal("older version accepted")
	}
	if h.Install(counter.Mod()) == nil {
		t.Fatal("missing dependency accepted")
	}
	db.Requires = map[string]string{"counter": "*"}
	if h.Install(db, counter.Mod()) == nil {
		t.Fatal("cycle accepted")
	}
	if h.Install(storage.Mod(), storage.Mod()) == nil {
		t.Fatal("duplicate accepted")
	}
	c = counter.Mod()
	c.Permissions = []string{"storage.missing"}
	if h.Install(storage.Mod(), c) == nil {
		t.Fatal("unknown method accepted")
	}
	c.Permissions = []string{"storage.get"}
	if err := h.Install(storage.Mod(), c); err != nil {
		t.Fatal(err)
	}
	c.Permissions[0] = "storage.cas"
	h.List()[1].Permissions[0] = "storage.cas"
	if h.List()[1].Permissions[0] != "storage.get" {
		t.Fatal("mutable installation")
	}
	denied(t, url, "counter.increment", struct{}{})
}

func TestRollback(t *testing.T) {
	r, url := relay(t, func(_ context.Context, _ core.Identity, a core.Access) bool { return a.Action != "subscribe" })
	h := install(t, r, "a")
	var calls []string
	track := func(d modkit.Definition) modkit.Definition {
		d.Start = func(context.Context) error { calls = append(calls, "+"+d.Name); return nil }
		d.Stop = func() error { calls = append(calls, "-"+d.Name); return nil }
		return d
	}
	db, c := track(storage.Mod()), track(counter.Mod())
	c.Start = func(context.Context) error { panic("start") }
	if h.Install(c, db) == nil || strings.Join(calls, ",") != "+storage,-counter,-storage" {
		t.Fatal(calls)
	}
	calls = nil
	c = track(counter.Mod())
	c.Subscriptions = map[string]modkit.Listener{"counter.incremented": modkit.On(func(modkit.Context, int) error { return nil })}
	if h.Install(c, db) == nil || len(h.List()) != 0 || strings.Join(calls, ",") != "+storage,+counter,-counter,-storage" {
		t.Fatal(calls)
	}
	denied(t, url, "counter.increment", struct{}{})
	calls = nil
	if err := h.Install(track(counter.Mod()), db); err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if h.Install(storage.Mod()) == nil || strings.Join(calls, ",") != "+storage,+counter,-counter,-storage" {
		t.Fatal(calls)
	}
}

func TestUninstallCancelsThenDrains(t *testing.T) {
	r, url := relay(t, nil)
	started := make(chan struct{})
	finished := make(chan struct{})
	h := install(t, r, "a", modkit.Definition{
		Name: "slow",
		Methods: map[string]modkit.Method{"run": modkit.Handle("", func(c modkit.Context, _ struct{}) (string, error) {
			close(started)
			<-c.Done()
			close(finished)
			return "", c.Err()
		})},
		Stop: func() error {
			select {
			case <-finished:
				return nil
			default:
				return errors.New("stopped before handler finished")
			}
		},
	})
	done := make(chan error, 1)
	go func() { _, err := request(url, "a", "slow.run", struct{}{}); done <- err }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("did not start")
	}
	if err := h.Uninstall("slow"); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("canceled call succeeded")
	}
}

func TestUninstallCancelsNestedWork(t *testing.T) {
	r, url := relay(t, nil)
	started, finished := make(chan struct{}), make(chan struct{})
	target := modkit.Definition{Name: "target", Methods: map[string]modkit.Method{
		"wait": modkit.Handle("", func(ctx modkit.Context, _ struct{}) (string, error) {
			if ctx.Invoker().ID != "source" || ctx.Caller().ID != "alice" || ctx.Self().ID != "target" {
				t.Error("incorrect identities")
			}
			close(started)
			<-ctx.Done()
			close(finished)
			return "", ctx.Err()
		}),
	}}
	source := modkit.Definition{Name: "source", Requires: map[string]string{"target": "*"}, Permissions: []string{"target.wait"}, Methods: map[string]modkit.Method{
		"call": modkit.Handle("", func(ctx modkit.Context, _ struct{}) (string, error) {
			return modkit.Invoke[string](ctx, "target.wait", struct{}{})
		}),
	}}
	h := install(t, r, "a", source, target)
	done := make(chan error, 1)
	go func() { _, err := request(url, "a", "source.call", struct{}{}); done <- err }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("did not start")
	}
	if err := h.Uninstall("source"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("nested work kept running")
	}
	if err := <-done; err == nil {
		t.Fatal("canceled invocation succeeded")
	}
}
