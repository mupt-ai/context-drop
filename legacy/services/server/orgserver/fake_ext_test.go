package orgserver

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

// fakeExt is a small in-process test extension implementing the full extension contract
// without referencing any first-party extension package.
type fakeExt struct {
	name  string
	title string
	host  sdk.Host

	mu          sync.Mutex
	connected   map[string]bool
	setupCount  int
	publicCalls int
	connectable bool
	ready       bool
	addAppFn    func(org, by, agent, name string) (sdk.App, error)
	addedApps   []string
	sends       []string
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

func (f *fakeExt) Register(mux *http.ServeMux, h sdk.Host) error {
	f.host = h
	f.Public(mux)
	mux.HandleFunc("GET /v1/"+f.name+"/oauth", func(w http.ResponseWriter, r *http.Request) {
		if h.HandOff(w, r) {
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /v1/{org}/"+f.name+"/status", h.Authed(func(w http.ResponseWriter, r *http.Request, c sdk.Caller) {
		f.mu.Lock()
		on := f.connected[c.Org]
		f.mu.Unlock()
		sdk.WriteJSON(w, http.StatusOK, map[string]bool{"installed": on})
	}))
	mux.HandleFunc("POST /v1/{org}/"+f.name+"/setup", h.Authed(func(w http.ResponseWriter, r *http.Request, c sdk.Caller) {
		var in struct {
			Key string `json:"key"`
			New bool   `json:"new"`
		}
		if !sdk.Decode(w, r, &in) {
			return
		}
		if in.Key == "" {
			sdk.WriteError(w, http.StatusBadRequest, "bad_request", "key required")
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
		sdk.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /v1/{org}/"+f.name+"/install", h.Authed(func(w http.ResponseWriter, r *http.Request, c sdk.Caller) {
		if !h.Approved(w, r, c, f.name+".connect", "install") {
			return
		}
		f.mu.Lock()
		f.connected[c.Org] = true
		f.mu.Unlock()
		sdk.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /v1/{org}/"+f.name+"/uninstall", h.Authed(func(w http.ResponseWriter, r *http.Request, c sdk.Caller) {
		if !h.Approved(w, r, c, f.name+".disconnect", "") {
			return
		}
		f.mu.Lock()
		f.connected[c.Org] = false
		f.mu.Unlock()
		h.Connection(r, c.Org, c.Machine, f.title, "", false)
		sdk.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	return nil
}

func (f *fakeExt) Owns(target string) bool { return strings.HasPrefix(target, f.name+":") }

func (f *fakeExt) Send(_ context.Context, _ sdk.Caller, target, text, _, _ string) (sdk.SendResult, *sdk.Error) {
	f.mu.Lock()
	f.sends = append(f.sends, target+":"+text)
	f.mu.Unlock()
	return sdk.SendResult{ID: target, Via: f.name}, nil
}

func (f *fakeExt) Summary(_ context.Context, org string) sdk.Summary {
	f.mu.Lock()
	on := f.connected[org]
	canConnect := f.connectable
	f.mu.Unlock()
	s := sdk.Summary{
		Name:      f.name,
		Title:     f.title,
		Connected: on,
		Connect:   canConnect && !on,
		Setup:     "cdrop " + f.name + " setup",
	}
	if !on {
		s.Form = []sdk.Field{{Name: "token", Label: "API Token", Secret: true}}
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
		return sdk.ErrTaken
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
	_ sdk.Extension    = (*fakeExt)(nil)
	_ sdk.Publisher    = (*fakeExt)(nil)
	_ sdk.Summarizer   = (*fakeExt)(nil)
	_ sdk.Connecter    = (*fakeExt)(nil)
	_ sdk.Former       = (*fakeExt)(nil)
	_ sdk.Disconnecter = (*fakeExt)(nil)
	_ sdk.Source       = (*fakeExt)(nil)
)

func (f *fakeExt) SetupForm(_ context.Context, org, _ string, values map[string]string) error {
	if values["token"] == "bad" {
		return agentapi.Errorf("bad_request", "invalid token")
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

func (f *fakeExt) Apps(_ context.Context, org, _ string) sdk.AgentSource {
	f.mu.Lock()
	on := f.connected[org]
	ready := f.ready
	f.mu.Unlock()
	return sdk.AgentSource{Kind: f.name, Title: f.title, Connected: on, Ready: ready}
}

func (f *fakeExt) AddApp(_ context.Context, org, by, agent, name string) (sdk.App, error) {
	f.mu.Lock()
	f.addedApps = append(f.addedApps, name)
	fn := f.addAppFn
	f.mu.Unlock()
	if fn != nil {
		return fn(org, by, agent, name)
	}
	return sdk.App{ID: "A1", Name: name}, nil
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
			return nil, agentapi.Errorf("not_found", "unknown place %s", n)
		}
		out = append(out, id)
	}
	return out, nil
}

func (f *fakeExt) Manifest() sdk.Manifest {
	return sdk.Manifest{
		Name:    f.name,
		Version: "1.0.0",
		Title:   f.title,
		Targets: []sdk.TargetSpec{{Prefix: f.name + ":", Example: f.name + ":1"}},
	}
}

func (f *fakeExt) setups() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.setupCount
}
