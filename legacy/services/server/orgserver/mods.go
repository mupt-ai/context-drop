package orgserver

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/mods"
)

// The org's mods run in the mods service (legacy/modsserver); the server deploys, lists and calls them, and
// checks the credentials running mods call it with.

func (s *Server) modsOn(w http.ResponseWriter) bool {
	if s.Mods == nil {
		writeError(w, http.StatusNotImplemented, "unsupported", "this server does not run mods")
		return false
	}
	return true
}

func modError(w http.ResponseWriter, err error) {
	var e *mods.Error
	if errors.As(err, &e) {
		status := map[string]int{
			"not_found":   http.StatusNotFound,
			"bad_request": http.StatusBadRequest,
			"mod_failed":  http.StatusUnprocessableEntity,
			"unavailable": http.StatusServiceUnavailable,
		}[e.Code]
		if status == 0 {
			status = http.StatusBadRequest
		}
		writeError(w, status, e.Code, e.Message)
		return
	}
	writeError(w, http.StatusServiceUnavailable, "unavailable", "the mods service is unavailable: "+err.Error())
}

const defaultModCacheTTL = 15 * time.Second

type cachedModList struct {
	list []mods.Summary
	at   time.Time
}

// listModsCached returns the org's mod tool list for display (handleMods), caching briefly and
// serving a stale cached list if the mods service is temporarily unreachable.
// Do NOT use this for authorization; use currentModCan instead.
func (s *Server) listModsCached(ctx context.Context, org string) ([]mods.Summary, error) {
	ttl := cmp.Or(s.ModCacheTTL, defaultModCacheTTL)
	s.modsCacheMu.Lock()
	entry, has := s.modsCache[org]
	s.modsCacheMu.Unlock()
	if has && ttl > 0 && time.Since(entry.at) < ttl {
		return slices.Clone(entry.list), nil
	}
	list, err := s.Mods.List(ctx, org)
	if err != nil {
		if has {
			s.log.Warn("mods service unavailable, serving cached mod list", "org", org, "err", err)
			return slices.Clone(entry.list), nil
		}
		return nil, err
	}
	s.modsCacheMu.Lock()
	if s.modsCache == nil {
		s.modsCache = map[string]cachedModList{}
	}
	s.modsCache[org] = cachedModList{list: slices.Clone(list), at: time.Now()}
	s.modsCacheMu.Unlock()
	return list, nil
}

func (s *Server) invalidateModsCache(org string) {
	s.modsCacheMu.Lock()
	delete(s.modsCache, org)
	s.modsCacheMu.Unlock()
}

// currentModCan performs an authoritative, fail-closed lookup of a mod's live existence and
// current capability set directly against the mods service. It bypasses s.modsCache so deletions,
// redeploys on any org-server instance, and mods-service outages take effect immediately.
func (s *Server) currentModCan(ctx context.Context, org, name string) (map[string]bool, bool, error) {
	m, _, err := s.Mods.Get(ctx, org, name)
	if err != nil {
		var me *mods.Error
		if errors.Is(err, mods.ErrNotFound) || (errors.As(err, &me) && me.Code == "not_found") {
			return nil, false, nil
		}
		return nil, false, err
	}
	if m == nil {
		return nil, false, nil
	}
	return normalizeModCan(m.Can), true, nil
}

func normalizeModCan(can []string) map[string]bool {
	out := make(map[string]bool, len(can))
	for _, c := range can {
		out[c] = true
	}
	return out
}

// fromModsService admits a call from the mods service, by the secret it shares with this server.
func (s *Server) fromModsService(w http.ResponseWriter, r *http.Request) bool {
	got := strings.TrimSpace(r.Header.Get(mods.SecretHeader))
	if s.ModsSecret == "" || subtle.ConstantTimeCompare([]byte(got), []byte(s.ModsSecret)) != 1 {
		writeError(w, http.StatusUnauthorized, "unauthorized", "invalid mods service secret")
		return false
	}
	return true
}

// handleModRevoke records an ended mod call ID from the mods service so its signed cdx_ token
// cannot be reused after the Deno process exits. It is idempotent.
func (s *Server) handleModRevoke(w http.ResponseWriter, r *http.Request) {
	if !s.fromModsService(w, r) {
		return
	}
	var in struct {
		CallID  string `json:"call_id"`
		Expires int64  `json:"expires"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.CallID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "call_id is required")
		return
	}
	if in.Expires <= 0 {
		in.Expires = time.Now().Add(mods.DefaultTimeout + time.Minute).UnixMilli()
	}
	if err := s.store.RevokeModCall(in.CallID, in.Expires); err != nil {
		storeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

const defaultModInstanceTTL = 30 * time.Second

func (s *Server) modInstanceTTL() time.Duration {
	if s.ModInstanceTTL > 0 {
		return s.ModInstanceTTL
	}
	return defaultModInstanceTTL
}

// handleModHeartbeat records a mods-service instance's heartbeat (or graceful stop).
func (s *Server) handleModHeartbeat(w http.ResponseWriter, r *http.Request) {
	if !s.fromModsService(w, r) {
		return
	}
	var in struct {
		InstanceID string `json:"instance_id"`
		Stopped    bool   `json:"stopped"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.InstanceID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "instance_id is required")
		return
	}
	if err := s.store.BeatModInstance(in.InstanceID, in.Stopped); err != nil {
		storeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleMods(w http.ResponseWriter, r *http.Request, c caller) {
	if !s.modsOn(w) || !machinesOnly(w, c) {
		return
	}
	list, err := s.listModsCached(r.Context(), c.org)
	if err != nil {
		modError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleDeploy(w http.ResponseWriter, r *http.Request, c caller) {
	if !s.modsOn(w) || !machinesOnly(w, c) {
		return
	}
	// A hire has no deploy tool, and its write grants hold only while it cannot deploy a mod that gets around them.
	if agentapi.IsAgentMachine(c.machine) {
		writeError(w, http.StatusForbidden, "forbidden", "hires cannot deploy mods")
		return
	}
	var in struct {
		Source string `json:"source"`
		Agent  string `json:"agent"`
	}
	if !decode(w, r, &in) {
		return
	}
	meta, err := s.describeModForOrg(r.Context(), c.org, in.Source)
	if err != nil {
		modError(w, err)
		return
	}
	if err := s.checkModRequires(r.Context(), c.org, meta.Requires); err != nil {
		modError(w, err)
		return
	}
	author := c.machine
	if in.Agent != "" {
		author = c.machine + "/" + in.Agent
	}
	res, err := s.Mods.Put(r.Context(), c.org, author, in.Source, meta)
	if err != nil {
		modError(w, err)
		return
	}
	s.invalidateModsCache(c.org)
	s.record(r, c.org, Event{Event: evModDeployed, Actor: author, Target: meta.Name})
	writeJSON(w, http.StatusOK, res)
}

// handleCall runs a mod for a machine (the CLI, an agent) or for another mod with "call".
func (s *Server) handleCall(w http.ResponseWriter, r *http.Request, c caller) {
	if !allowed(w, c, "call") {
		return
	}
	var in struct {
		Input json.RawMessage `json:"input"`
		Agent string          `json:"agent"`
	}
	if !decode(w, r, &in) {
		return
	}
	if name := r.PathValue("name"); strings.HasPrefix(name, mods.BasePrefix) {
		s.joinedOrMod(func(w http.ResponseWriter, r *http.Request, c caller) {
			s.runBase(w, r, c, name, in.Input, in.Agent, true)
		})(w, r, c)
		return
	}
	if !s.modsOn(w) {
		return
	}
	who, depth := mods.Caller{Kind: "machine", Machine: c.machine}, 0
	switch {
	case c.mod != nil:
		who = mods.Caller{Kind: "mod", Mod: c.mod.Mod, OriginHost: c.mod.OriginHost, OriginMachine: c.mod.OriginMachine}
		depth = c.mod.Depth + 1
		// A helper cannot add communication or owner-gated extension grants to the call chain.
		// KV is private to the callee.
		for _, cap := range []string{"list", "read", "send"} {
			if !c.may(cap) {
				who.BlockedCaps = append(who.BlockedCaps, cap)
			}
		}
		s.syncOrgExtensions(c.org)
		for _, spec := range s.registry().Capabilities(c.org) {
			if spec.RequiresOwner && !c.may(spec.Name) {
				who.BlockedCaps = append(who.BlockedCaps, spec.Name)
			}
		}
	case in.Agent != "":
		who = mods.Caller{Kind: "agent", Machine: c.machine, Agent: c.machine + "/" + in.Agent}
	}
	if agentapi.IsAgentMachine(c.machine) {
		who.OriginHost, who.OriginMachine = c.host, c.machine
	}
	s.callMod(w, r, c.org, in.Input, who, depth)
}

// handleAPICallMod runs a mod for the person whose key it is.
func (s *Server) handleAPICallMod(w http.ResponseWriter, r *http.Request, c apiCaller) {
	var in struct {
		Input json.RawMessage `json:"input"`
	}
	if s.modsOn(w) && decode(w, r, &in) {
		s.callMod(w, r, c.org, in.Input, mods.Caller{Kind: kindPerson, Person: c.user}, 0)
	}
}

// callMod runs the mod a request names in its path, for who, and answers with what it said.
func (s *Server) callMod(w http.ResponseWriter, r *http.Request, org string, input json.RawMessage, who mods.Caller, depth int) {
	s.allowLongWrite(w)
	out, err := s.Mods.Call(r.Context(), org, r.PathValue("name"), input, who, depth)
	if err != nil {
		modError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]json.RawMessage{"output": out})
}

// allowLongWrite lets a response wait for a mod to finish: the HTTP server's
// write timeout is far shorter than a mod's time limit.
func (s *Server) allowLongWrite(w http.ResponseWriter) {
	timeout := mods.DefaultTimeout
	if t, ok := s.Mods.(interface{ CallTimeout() time.Duration }); ok && t.CallTimeout() > 0 {
		timeout = t.CallTimeout()
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(timeout + time.Minute))
}
