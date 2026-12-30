package orgserver

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/mods"
)

type pluginReview struct {
	Source  string      `json:"source"`
	Can     []string    `json:"can"`
	Version string      `json:"version"`
	Panel   *mods.Panel `json:"panel,omitempty"`
}

// Bind both the code and the metadata produced by Describe. Even the same
// source may describe different grants on a second run.
func pluginChange(action, author, source string, meta mods.Meta, version time.Time) change {
	review := pluginReview{Source: source, Can: meta.Can, Panel: meta.Panel}
	if review.Can == nil {
		review.Can = []string{}
	}
	if !version.IsZero() {
		review.Version = version.Format(time.RFC3339Nano)
	}
	detail, _ := json.Marshal(review)
	binding, _ := json.Marshal(struct {
		Author string
		Review pluginReview
		Meta   mods.Meta
	}{author, review, meta})
	return change{action: action, subject: meta.Name, binding: hash(string(binding)), detail: string(detail)}
}

// A console owner edits directly. A machine cannot drop a plugin's review
// requirement by using legacy deploy, removing its panel, or reinstalling it.
func (s *Server) deployMod(w http.ResponseWriter, r *http.Request, org, author string, meta mods.Meta, source string, machine *caller) {
	var version time.Time
	old, _, err := s.Mods.Get(r.Context(), org, meta.Name)
	if err != nil {
		var me *mods.Error
		if !errors.Is(err, mods.ErrNotFound) && (!errors.As(err, &me) || me.Code != "not_found") {
			modError(w, err)
			return
		}
	} else {
		version = old.Deployed
		meta.Plugin = meta.Plugin || old.Plugin || old.Panel != nil
	}
	meta.Plugin = meta.Plugin || meta.Panel != nil
	var result mods.Summary
	if !meta.Plugin {
		// Keep ordinary mods compatible with older services. The store also
		// checks the current row under lock so this cannot overwrite a plugin.
		result, err = s.Mods.Put(r.Context(), org, author, source, meta)
	} else {
		if slices.Contains(agentapi.CLICommands, meta.Name) {
			writeError(w, http.StatusBadRequest, "bad_request", "choose another name: cdrop "+meta.Name+" is a built-in command")
			return
		}
		if machine != nil && !s.approved(w, r, org, machine.machine, pluginChange(actPluginDeploy, author, source, meta, version)) {
			return
		}
		result, err = s.Mods.PutIfVersion(r.Context(), org, author, source, meta, version)
	}
	if err != nil {
		modError(w, err)
		return
	}
	s.invalidateModsCache(org)
	s.record(r, org, Event{Event: evModDeployed, Actor: author, Target: meta.Name})
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handlePluginRevoke(w http.ResponseWriter, r *http.Request, c caller) {
	if !s.modsOn(w) || !machinesOnly(w, c) {
		return
	}
	if agentapi.IsAgentMachine(c.machine) {
		writeError(w, http.StatusForbidden, "forbidden", "hires cannot revoke plugins")
		return
	}
	name := r.PathValue("name")
	m, source, err := s.Mods.Get(r.Context(), c.org, name)
	if err != nil {
		modError(w, err)
		return
	}
	if !m.Plugin && m.Panel == nil {
		writeError(w, http.StatusBadRequest, "bad_request", "only a plugin can be revoked")
		return
	}
	if m.Revoked {
		writeError(w, http.StatusNotFound, "not_found", "plugin already revoked")
		return
	}
	if !s.approved(w, r, c.org, c.machine, pluginChange(actPluginRevoke, c.machine, source, m.Meta, m.Deployed)) {
		return
	}
	// Keep history and KV. A disabled revision cannot be called or supply
	// capabilities, and restoring it takes a fresh approval.
	m.Plugin = true
	m.Revoked = true
	if _, err := s.Mods.PutIfVersion(r.Context(), c.org, c.machine, source, m.Meta, m.Deployed); err != nil {
		modError(w, err)
		return
	}
	s.invalidateModsCache(c.org)
	s.record(r, c.org, Event{Event: "plugin.revoked", Actor: c.machine, Target: name})
	w.WriteHeader(http.StatusNoContent)
}
