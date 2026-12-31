package server

import (
	"context"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/hires"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
)

// Bundle adds trusted, compiled Go code to one distribution. Public routes
// must authenticate their own protocols. Grant exact method access separately.
type Bundle struct {
	Definition modkit.Definition
	Migrations []string
	Statements map[string]string
}

// settingsDefinition marks installed bundle methods for the console. Discovery
// still filters each method by the signed-in principal's permissions.
func (b Bundle) settingsDefinition() modkit.Definition {
	d := b.Definition
	d.Methods = maps.Clone(d.Methods)
	for name, m := range d.Methods {
		var schema map[string]json.RawMessage
		if json.Unmarshal(m.Input, &schema) != nil || schema == nil {
			continue
		}
		schema["x-cdrop-settings"] = json.RawMessage("true")
		if raw, err := json.Marshal(schema); err == nil {
			m.Input = raw
			d.Methods[name] = m
		}
	}
	return d
}

// The server owns one host per database. Serialize installation replacement
// and disconnect with reading an event through committing its hire lease.
func (s *Server) guardInstallation(d modkit.Definition) modkit.Definition {
	if !hires.FeedMethod(d.Name + ".feed") {
		return d
	}
	if m, ok := d.Methods["disconnect"]; ok {
		run := m.Run
		m.Run = func(c modkit.Context, in json.RawMessage) (json.RawMessage, error) {
			s.installations.Lock()
			defer s.installations.Unlock()
			return run(c, in)
		}
		d.Methods["disconnect"] = m
	}
	d.Routes = slices.Clone(d.Routes)
	for i, r := range d.Routes {
		if r.Path == "/oauth" {
			d.Routes[i].Handler = func(c modkit.Context, w http.ResponseWriter, req *http.Request) {
				s.installations.Lock()
				defer s.installations.Unlock()
				r.Handler(c, w, req)
			}
		}
	}
	return d
}
func (s *Server) holdFeed(ctx context.Context, owner, method string) (func(), bool) {
	if !s.installations.TryRLock() {
		return nil, false
	}
	release, ok := s.policy.HoldGrant(ctx, owner, method)
	if !ok {
		s.installations.RUnlock()
		return nil, false
	}
	return func() { release(); s.installations.RUnlock() }, true
}
