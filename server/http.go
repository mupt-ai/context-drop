package server

import (
	"context"
	"contextdrop.dev/context-drop/mods/organizations"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/mods/auth"
)

// A lease spans the upgrade and the socket. Its context remains cancelable
// even between authentication and registration of the relay peer.
type lease struct {
	cancel       context.CancelFunc
	timer        *time.Timer
	credentialID string
	parent       string
}
type leaseKey struct{}
type sockets struct {
	mu     sync.Mutex
	active map[*lease]struct{}
}

func (s *sockets) track(r *http.Request) (*http.Request, func()) {
	ctx, cancel := context.WithCancel(r.Context())
	l := &lease{cancel: cancel}
	s.mu.Lock()
	if s.active == nil {
		s.active = map[*lease]struct{}{}
	}
	s.active[l] = struct{}{}
	s.mu.Unlock()
	return r.WithContext(context.WithValue(ctx, leaseKey{}, l)), func() {
		s.mu.Lock()
		delete(s.active, l)
		if l.timer != nil {
			l.timer.Stop()
		}
		s.mu.Unlock()
		cancel()
	}
}

func (s *sockets) revoke(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for l := range s.active {
		// Authentication holds credentials.RLock from inspection through binding.
		// Unbound upgrades will inspect the already revoked credential.
		if l.credentialID == id || l.parent == id {
			l.cancel()
		}
	}
}

func (s *sockets) bind(ctx context.Context, l *lease, c auth.Credential, parent string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !time.Now().Before(c.ExpiresAt) {
		return errors.New("expired")
	}
	l.credentialID = c.ID
	l.parent = parent
	l.timer = time.AfterFunc(time.Until(c.ExpiresAt), l.cancel)
	return nil
}

// Only a definite rejection is a 401. Raw storage errors and unavailable
// dependencies are temporary and must not disclose their diagnostics.
func authenticationFailure(err error) error {
	var failure *core.Error
	if errors.As(err, &failure) {
		switch failure.Code {
		case "denied", "not_found", "invalid_input":
			return failure
		}
	}
	return &core.Error{Code: "unavailable", Message: "authentication unavailable"}
}

// Set once during authentication, before dispatch. A principal may later
// receive a different credential while this request is still running.
type requestCredential struct{ id, principal string }

func credentialID(ctx context.Context) string {
	if c, ok := ctx.Value(requestCredential{}).(*requestCredential); ok {
		return c.id
	}
	return ""
}

func (s *Server) authenticate(ctx context.Context, token string) (core.Identity, error) {
	s.credentials.RLock()
	defer s.credentials.RUnlock()
	inspect := auth.Inspect
	l, _ := ctx.Value(leaseKey{}).(*lease)
	if l != nil {
		inspect = auth.InspectSocket
	}
	c, err := inspect(ctx, s.host, token)
	if err != nil {
		return core.Identity{}, authenticationFailure(err)
	}
	parent, err := s.validateMachine(ctx, &c)
	if err != nil {
		return core.Identity{}, authenticationFailure(err)
	}
	s.policy.Recover(ctx)
	if err := s.initialize(ctx, c, parent); err != nil {
		return core.Identity{}, authenticationFailure(err)
	}
	if l != nil {
		if err := s.sockets.bind(ctx, l, c, parent); err != nil {
			return core.Identity{}, err
		}
	}
	if binding, ok := ctx.Value(requestCredential{}).(*requestCredential); ok {
		binding.id, binding.principal = c.ID, c.IdentityID
	}
	return core.Identity{Namespace: namespace, ID: c.IdentityID}, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if name, ok := strings.CutPrefix(r.URL.Path, "/.well-known/cdrop/tenants/"); ok {
		w.Header().Set("Cache-Control", "no-store")
		if s.directoryDomain != "" && r.Method == http.MethodGet && r.URL.RawPath == "" {
			if origin := organizations.ReadyOrigin(r.Context(), s.host, s.directoryDomain, name); origin != "" {
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]string{"origin": origin})
				return
			}
		}
		http.NotFound(w, r)
		return
	}
	switch r.URL.Path {
	case "/":
		http.Redirect(w, r, "/console/", http.StatusFound)
		return
	case "/ws", "/invoke", "/discover":
		r = r.WithContext(context.WithValue(r.Context(), requestCredential{}, &requestCredential{}))
		if r.Header.Get("Authorization") == "" {
			if c, err := r.Cookie(auth.SessionCookie); err == nil {
				if r.Header.Get("Origin") != s.origin && !(r.Method == "GET" && r.URL.Path == "/discover" && r.Header.Get("Sec-Fetch-Site") == "same-origin" && r.Header.Get("Origin") == "") {
					http.Error(w, "same origin required", 403)
					return
				}
				r = r.Clone(r.Context())
				r.Header.Set("Authorization", "Bearer "+c.Value)
			}
		}
		if r.URL.Path == "/ws" {
			// The TLS upstream may require a different Host. Restore only the
			// configured public authority for the WebSocket origin check.
			if origin := r.Header.Get("Origin"); origin != "" && origin == s.origin {
				if _, host, ok := strings.Cut(s.origin, "://"); ok {
					r = r.Clone(r.Context())
					r.Host = host
				}
			}
			req, done := s.sockets.track(r)
			defer done()
			r = req
		}
	}
	s.host.ServeHTTP(w, r)
}
