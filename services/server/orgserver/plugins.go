package orgserver

import (
	"contextdrop.dev/context-drop/core/plugin"
	"contextdrop.dev/context-drop/mods"
	"encoding/json"
	"net/http"
)

var builtins plugin.Registry

// Package variables bind all actions before init seals the registry.
func init() {
	builtins = plugin.Register(plugin.New("console", "Console", "navigation"), extensionsPlugin, modsPlugin)
}

func (s *Server) pluginHost(org, actor string) plugin.Host {
	return plugin.Host{Registry: builtins, Call: plugin.Call{Org: org, Actor: actor}, Audit: s.auditAction, Publish: s.publishAction}
}

func (s *Server) auditAction(e plugin.Event, err error) {
	s.log.Info("plugin action", "org", e.Org, "actor", e.Actor, "plugin", e.Plugin, "action", e.Action, "success", err == nil)
}

func (s *Server) publishAction(e plugin.Event) {
	if s.PluginEvent != nil {
		s.PluginEvent(e)
	}
}

// Use the resolved installation and action for both the audit and event.
// Neither is taken from the caller's JSON arguments.
func (s *Server) installedHost(org, actor, id, action string) plugin.Host {
	h := s.pluginHost(org, actor)
	h.Audit = func(e plugin.Event, err error) {
		e.Plugin, e.Action = id, action
		s.auditAction(e, err)
	}
	h.Publish = func(e plugin.Event) {
		e.Plugin, e.Action = id, action
		s.publishAction(e)
	}
	return h
}

// Installation data is descriptive only. Never dispatch from a catalog entry.
func (s *Server) handlePlugins(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	s.writePlugins(w, r, org, s.extensionPlugins(org))
}
func (s *Server) handleMachinePlugins(w http.ResponseWriter, r *http.Request, c caller) {
	if !machinesOnly(w, c) {
		return
	}
	s.writePlugins(w, r, c.org, s.machineExtensionPlugins(c))
}
func (s *Server) writePlugins(w http.ResponseWriter, r *http.Request, org string, extensions []plugin.Manifest) {
	catalog := append(builtins.Catalog(), extensions...)
	if s.Mods != nil {
		list, err := s.Mods.List(r.Context(), org)
		if err != nil {
			modError(w, err)
			return
		}
		for _, m := range list {
			catalog = append(catalog, modPlugin(m))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"plugins": catalog})
}

func modPlugin(m mods.Summary) plugin.Manifest {
	p := plugin.Manifest{ID: "mod." + m.Name, Title: m.Name, Actions: []plugin.Action{{ID: "run", Input: m.Input, Event: "called"}}}
	if m.Panel != nil {
		p.Title = m.Panel.Title
		p.Fills = []plugin.Fill{{Slot: "console.navigation", Target: "mods/" + m.Name}}
	}
	return p
}

func (s *Server) handlePanelCall(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok || !s.modsOn(w) {
		return
	}
	var in struct {
		Version string          `json:"version"`
		Input   json.RawMessage `json:"input"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Version == "" {
		writeError(w, http.StatusConflict, "conflict", "refresh before running this panel")
		return
	}
	s.callMod(w, r, org, in.Input, mods.Caller{Kind: kindPerson, Person: c.user.ID, PanelVersion: in.Version}, 0)
}
