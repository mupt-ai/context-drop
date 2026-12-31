package modkit_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/storage"
	kv "contextdrop.dev/context-drop/mods/storage/api"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestRouteScope(t *testing.T) {
	allow := true
	r, _ := relay(t, func(_ context.Context, id core.Identity, a core.Access) bool {
		if a.Action == "http" {
			return allow && id.Provider && id.ID == "web" && a.Name == "GET /web/login"
		}
		return true
	})
	route := modkit.Route{Method: "GET", Path: "/login", Handler: func(ctx modkit.Context, w http.ResponseWriter, q *http.Request) {
		if ctx != q.Context() || ctx.Caller() != ctx.Self() || !ctx.Caller().Provider {
			t.Fatal("unexpected authority")
		}
		if _, err := kv.Get[int](ctx, "x"); err != nil {
			t.Fatal(err)
		}
		if _, err := kv.Set(ctx, "x", 1); err == nil {
			t.Fatal("undeclared write")
		}
		w.WriteHeader(204)
	}}
	d := modkit.Definition{Name: "web", Version: "1.0.0", Requires: map[string]string{"storage": "1.0.0"}, Permissions: []string{"storage.get"}, Routes: []modkit.Route{route}}
	h := install(t, r, "a", storage.Mod(), d)
	d.Routes[0].Path = "/changed"
	check := func(method, path string, code int) {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer impersonator")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != code {
			t.Fatalf("%s %s: %d, want %d", method, path, w.Code, code)
		}
	}
	check("GET", "/web/login", 204)
	check("POST", "/web/login", 404)
	check("GET", "/web/changed", 404)
	check("GET", "/health", 204)
	allow = false
	check("GET", "/web/login", 403)
	if err := h.Uninstall("web"); err != nil {
		t.Fatal(err)
	}
	check("GET", "/web/login", 404)
	if h.Service(t.Context(), "web", func(modkit.Context) error { return nil }) == nil {
		t.Fatal("removed service")
	}
	for _, path := range []string{"/../bad", "//bad", "/login"} {
		d.Routes = []modkit.Route{route, route}
		d.Routes[1].Path = path
		if h.Install(d) == nil {
			t.Fatalf("accepted %q", path)
		}
	}
}

//go:noinline
func echo(v int) int { return v }

func BenchmarkDispatch(b *testing.B) {
	r, url := relay(b, nil)
	leaf := modkit.Definition{Name: "leaf", Version: "1.0.0", Methods: map[string]modkit.Method{
		"echo": modkit.Handle("Echo", func(ctx modkit.Context, n int) (int, error) { return echo(n), nil }),
	}}
	outer := modkit.Definition{Name: "outer", Version: "1.0.0", Requires: map[string]string{"leaf": "1.0.0"}, Permissions: []string{"leaf.echo"}, Methods: map[string]modkit.Method{
		"echo": modkit.Handle("Nested echo", func(ctx modkit.Context, n int) (int, error) { return modkit.Invoke[int](ctx, "leaf.echo", n) }),
	}}
	root := modkit.Definition{Name: "bench", Version: "1.0.0", Requires: map[string]string{"outer": "1.0.0", "leaf": "1.0.0"}, Permissions: []string{"outer.echo", "leaf.echo"}, Methods: leaf.Methods}
	h := install(b, r, "a", root, outer, leaf)
	b.Run("go", func(b *testing.B) {
		for b.Loop() {
			if echo(42) != 42 {
				b.Fatal()
			}
		}
	})
	for _, method := range []string{"leaf.echo", "outer.echo"} {
		b.Run(method, func(b *testing.B) {
			for b.Loop() {
				err := h.Service(b.Context(), "bench", func(ctx modkit.Context) error {
					n, err := modkit.Invoke[int](ctx, method, 42)
					if n != 42 {
						b.Fatal(err)
					}
					return err
				})
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	b.Run("ws", func(b *testing.B) {
		ctx := b.Context()
		ws, _, err := websocket.Dial(ctx, url+"/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer a"}}})
		if err != nil {
			b.Fatal(err)
		}
		defer ws.CloseNow()
		var res core.Response
		if err := wsjson.Read(ctx, ws, &res); err != nil || res.Op != "connected" {
			b.Fatal(err)
		}
		q := core.Request{ID: "1", Op: "invoke", Name: "leaf.echo", Input: []byte("42")}
		for b.Loop() {
			if err := wsjson.Write(ctx, ws, q); err != nil {
				b.Fatal(err)
			}
			var out core.Response
			if err := wsjson.Read(ctx, ws, &out); err != nil || string(out.Result) != "42" {
				b.Fatal(err, out.Error)
			}
		}
	})
	b.Run("postgres", func(b *testing.B) {
		dsn := os.Getenv("CONTEXT_DROP_TEST_POSTGRES")
		if dsn == "" {
			b.Skip("set CONTEXT_DROP_TEST_POSTGRES")
		}
		root.Requires = map[string]string{"storage": "1.0.0"}
		root.Permissions = []string{"storage.get"}
		host := install(b, r, "bench", root, storage.Postgres(dsn, "bench"))
		for b.Loop() {
			if err := host.Service(b.Context(), "bench", func(ctx modkit.Context) error {
				_, err := kv.Get[int](ctx, "sample")
				return err
			}); err != nil {
				b.Fatal(err)
			}
		}
	})
}
