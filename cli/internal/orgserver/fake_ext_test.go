package orgserver

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"contextdrop.dev/context-drop/extension"
	"contextdrop.dev/context-drop/internal/pool"
)

// fakeExt is a small in-process test extension implementing the full extension contract
// without referencing any first-party extension package.
type fakeExt struct {
	name  string
	title string
	host  extension.Host

	mu          sync.Mutex
	connected   map[string]bool
	setupCount  int
	publicCalls int
	connectable bool
	ready       bool
	addAppFn    func(org, by, agent, name string) (extension.App, error)
	addedApps   []string
	places      map[string]string // "#name" -> "ID"
}

func newFakeExt(name, title string) *fakeExt {
	return &fakeExt{
		name:        name,
		title:       title,
		connected:   map[string]bool{},
		connectable: true,
		places:      map[string]string{"#deploys": "C0000DEP"},
	}
}

func (f *fakeExt) Name() string { return f.name }

func (f *fakeExt) Public(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/"+f.name+"/events", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.publicCalls++
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("public-ok"))
	})
}

func (f *fakeExt) Register(mux *http.ServeMux, h extension.Host) error {
	f.host = h
	f.Public(mux)
	mux.HandleFunc("GET /v1/"+f.name+"/oauth", func(w http.ResponseWriter, r *http.Request) {
		if h.HandOff(w, r) {
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /v1/{org}/"+f.name+"/status", h.Authed(func(w http.ResponseWriter, r *http.Request, c extension.Caller) {
		f.mu.Lock()
		on := f.connected[c.Org]
		f.mu.Unlock()
		extension.WriteJSON(w, http.StatusOK, map[string]bool{"installed": on})
	}))
	mux.HandleFunc("POST /v1/{org}/"+f.name+"/setup", h.Authed(func(w http.ResponseWriter, r *http.Request, c extension.Caller) {
		var in struct {
			Key string `json:"key"`
			New bool   `json:"new"`
		}
		if !extension.Decode(w, r, &in) {
			return
		}
		if in.Key == "" {
			extension.WriteError(w, http.StatusBadRequest, "bad_request", "key required")
			return
		}
		bind := in.Key
		if in.New {
			bind += ":new"
		}
		if !h.Approved(w, r, c, f.name+".connect", bind) {
			return
		}
		f.mu.Lock()
		f.setupCount++
		f.connected[c.Org] = true
		f.mu.Unlock()
		h.Connection(r, c.Org, c.Machine, f.title, "Acme", true)
		extension.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /v1/{org}/"+f.name+"/install", h.Authed(func(w http.ResponseWriter, r *http.Request, c extension.Caller) {
		if !h.Approved(w, r, c, f.name+".connect", "install") {
			return
		}
		f.mu.Lock()
		f.connected[c.Org] = true
		f.mu.Unlock()
		extension.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /v1/{org}/"+f.name+"/uninstall", h.Authed(func(w http.ResponseWriter, r *http.Request, c extension.Caller) {
		if !h.Approved(w, r, c, f.name+".disconnect", "") {
			return
		}
		f.mu.Lock()
		f.connected[c.Org] = false
		f.mu.Unlock()
		h.Connection(r, c.Org, c.Machine, f.title, "", false)
		extension.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	return nil
}

func (f *fakeExt) Owns(target string) bool { return strings.HasPrefix(target, f.name+":") }

func (f *fakeExt) Send(_ context.Context, _ extension.Caller, target, _, _, _ string) (extension.SendResult, *extension.Error) {
	return extension.SendResult{ID: target, Via: f.name}, nil
}

func (f *fakeExt) Summary(_ context.Context, org string) extension.Summary {
	f.mu.Lock()
	on := f.connected[org]
	canConnect := f.connectable
	f.mu.Unlock()
	s := extension.Summary{
		Name:      f.name,
		Title:     f.title,
		Connected: on,
		Connect:   canConnect && !on,
		Setup:     "cdrop " + f.name + " setup",
	}
	if !on {
		s.Form = []extension.Field{{Name: "token", Label: "API Token", Secret: true}}
	}
	return s
}

func (f *fakeExt) ConnectURL(_ string, state string) (string, bool) {
	f.mu.Lock()
	canConnect := f.connectable
	f.mu.Unlock()
	if !canConnect {
		return "", false
	}
	return "https://provider.example/oauth?state=" + url.QueryEscape(state), true
}

func (f *fakeExt) FinishConnect(r *http.Request, org, by string, code string) error {
	switch code {
	case "":
		return errors.New("missing code")
	case "taken":
		return extension.ErrTaken
	case "fail":
		return errors.New("provider failure")
	}
	f.mu.Lock()
	f.connected[org] = true
	f.mu.Unlock()
	if f.host != nil {
		f.host.Connection(r, org, by, f.title, "Acme", true)
	}
	return nil
}

var (
	_ extension.Extension    = (*fakeExt)(nil)
	_ extension.Publisher    = (*fakeExt)(nil)
	_ extension.Summarizer   = (*fakeExt)(nil)
	_ extension.Connecter    = (*fakeExt)(nil)
	_ extension.Former       = (*fakeExt)(nil)
	_ extension.Disconnecter = (*fakeExt)(nil)
	_ extension.Source       = (*fakeExt)(nil)
)

func (f *fakeExt) SetupForm(_ context.Context, org, _ string, values map[string]string) error {
	if values["token"] == "bad" {
		return pool.Errorf("bad_request", "invalid token")
	}
	f.mu.Lock()
	f.setupCount++
	f.connected[org] = true
	f.mu.Unlock()
	return nil
}

func (f *fakeExt) Disconnect(_ context.Context, org string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.connected[org] {
		return false, nil
	}
	f.connected[org] = false
	return true, nil
}

func (f *fakeExt) Apps(_ context.Context, org, _ string) extension.AgentSource {
	f.mu.Lock()
	on := f.connected[org]
	ready := f.ready
	f.mu.Unlock()
	return extension.AgentSource{Kind: f.name, Title: f.title, Connected: on, Ready: ready}
}

func (f *fakeExt) AddApp(_ context.Context, org, by, agent, name string) (extension.App, error) {
	f.mu.Lock()
	f.addedApps = append(f.addedApps, name)
	fn := f.addAppFn
	f.mu.Unlock()
	if fn != nil {
		return fn(org, by, agent, name)
	}
	return extension.App{ID: "A1", Name: name}, nil
}

func (f *fakeExt) RemoveApp(_ context.Context, _, _, _ string) error { return nil }
func (f *fakeExt) RemoveApps(_ context.Context, _, _ string) error   { return nil }

func (f *fakeExt) Places(_ context.Context, _ string, names []string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(names))
	for _, n := range names {
		id, ok := f.places[n]
		if !ok {
			return nil, pool.Errorf("not_found", "unknown place %s", n)
		}
		out = append(out, id)
	}
	return out, nil
}

func (f *fakeExt) Manifest() extension.Manifest {
	return extension.Manifest{
		Name:    f.name,
		Version: "1.0.0",
		Title:   f.title,
		Targets: []extension.TargetSpec{{Prefix: f.name + ":", Example: f.name + ":1"}},
	}
}

func (f *fakeExt) isConnected(org string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connected[org]
}

func (f *fakeExt) setups() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.setupCount
}
