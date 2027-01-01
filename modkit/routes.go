package modkit

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"contextdrop.dev/context-drop/core"
)

// Route is an exact, public HTTP entry point under /<mod>. The handler
// authenticates its own protocol (OAuth state, signed webhooks, etc.).
// Its Context is the service, never a person identified by request fields.
type Route struct {
	Method  string
	Path    string
	Handler func(Context, http.ResponseWriter, *http.Request)
}

var routePath = regexp.MustCompile(`^/(?:[a-zA-Z0-9_-]+(?:/[a-zA-Z0-9_-]+)*(?:\.[a-zA-Z0-9]+)?)?$`)

func validateRoutes(routes []Route) error {
	seen := map[string]bool{}
	for _, r := range routes {
		key := r.Method + " " + r.Path
		switch r.Method {
		case "GET", "POST", "PUT", "DELETE", "PATCH":
		default:
			return fmt.Errorf("unsupported route %q", key)
		}
		if !routePath.MatchString(r.Path) || r.Handler == nil || seen[key] {
			return fmt.Errorf("invalid or repeated route %q", key)
		}
		seen[key] = true
	}
	return nil
}

// ServeHTTP multiplexes a single namespace's public routes with the relay.
// A distribution serving multiple namespaces must select its host first.
func (h *Host) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name, rest, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if !ok {
		h.relay.ServeHTTP(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	h.state.RLock()
	m := h.mods[name]
	h.state.RUnlock()
	if m == nil {
		http.NotFound(w, r)
		return
	}
	for _, route := range m.def.Routes {
		if route.Method != r.Method || route.Path != "/"+rest {
			continue
		}
		entered := false
		err := h.asService(r.Context(), m, "http", r.Method+" "+r.URL.Path, func(ctx Context) error {
			entered = true
			req := r.WithContext(ctx)
			req.Body = http.MaxBytesReader(w, req.Body, 1<<20)
			route.Handler(ctx, w, req)
			return nil
		})
		if err != nil {
			if entered {
				panic(http.ErrAbortHandler)
			}
			http.Error(w, "route unavailable", http.StatusForbidden)
		}
		return
	}
	http.NotFound(w, r)
}

// Service gives trusted server assembly a short-lived context for work outside
// a caller invocation. Never select the name or function from request data.
func (h *Host) Service(ctx context.Context, name string, fn func(Context) error) error {
	h.state.RLock()
	m := h.mods[name]
	h.state.RUnlock()
	if m == nil {
		return &Error{Code: "unavailable", Message: "mod inactive"}
	}
	return h.asService(ctx, m, "service", name, fn)
}

func (h *Host) asService(ctx context.Context, m *installed, action, name string, fn func(Context) error) error {
	return h.relay.WithProvider(ctx, m.owner, action, name, func(c *core.Call) error {
		_, err := m.wrap(func(call Context, _ json.RawMessage) (json.RawMessage, error) {
			return nil, fn(call)
		})(c, nil)
		return err
	})
}
