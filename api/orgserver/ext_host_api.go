package orgserver

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// Extension -> Core Host API over HTTP.
// Remote extensions authenticate with a signed `cde_` Host API token (sent by core in
// X-ContextDrop-Host-Token) or a revocable org install token (`cdet_`). Every endpoint
// enforces org scope and the extension's owner-approved `needs` permissions.

func (s *Server) registerExtHostAPI(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/ext-host/follow-up", s.extHostAuth(extensionapi.NeedFollowUp, s.handleFollowUp))
	mux.HandleFunc("POST /v1/ext-host/deliver", s.extHostAuth(extensionapi.NeedDeliver, s.handleExtHostDeliver))
	mux.HandleFunc("POST /v1/ext-host/ask", s.extHostAuth(extensionapi.NeedAsk, s.handleExtHostAsk))
	mux.HandleFunc("POST /v1/ext-host/address", s.extHostAuth(extensionapi.NeedAddress, s.handleExtHostAddress))
	mux.HandleFunc("POST /v1/ext-host/agent-name", s.extHostAuth(extensionapi.NeedAgentName, s.handleExtHostAgentName))
	mux.HandleFunc("POST /v1/ext-host/approvals/check", s.extHostAuth(extensionapi.NeedApprovals, s.handleExtHostApprovalCheck))
	mux.HandleFunc("POST /v1/ext-host/entries/append", s.extHostAuth(extensionapi.NeedEntries, s.handleExtHostEntriesAppend))
	mux.HandleFunc("POST /v1/ext-host/entries/list", s.extHostAuth(extensionapi.NeedEntries, s.handleExtHostEntriesList))
	mux.HandleFunc("POST /v1/ext-host/entries/trim", s.extHostAuth(extensionapi.NeedEntries, s.handleExtHostEntriesTrim))
	mux.HandleFunc("POST /v1/ext-host/entries/connection", s.extHostAuth(extensionapi.NeedEntries, s.handleExtHostEntriesConnection))
	mux.HandleFunc("POST /v1/ext-host/routing/front", s.extHostAuth(extensionapi.NeedRouting, s.handleExtHostRoutingFront))
	mux.HandleFunc("POST /v1/ext-host/routing/as-app", s.extHostAuth(extensionapi.NeedRouting, s.handleExtHostRoutingAsApp))
	mux.HandleFunc("POST /v1/ext-host/routing/reached", s.extHostAuth(extensionapi.NeedRouting, s.handleExtHostRoutingReached))
	mux.HandleFunc("POST /v1/ext-host/routing/listeners", s.extHostAuth(extensionapi.NeedRouting, s.handleExtHostRoutingListeners))
	mux.HandleFunc("POST /v1/ext-host/routing/may-reach", s.extHostAuth(extensionapi.NeedRouting, s.handleExtHostRoutingMayReach))
	mux.HandleFunc("POST /v1/ext-host/routing/style", s.extHostAuth(extensionapi.NeedRouting, s.handleExtHostRoutingStyle))
	mux.HandleFunc("POST /v1/ext-host/routing/has-org", s.extHostAuth(extensionapi.NeedRouting, s.handleExtHostRoutingHasOrg))
	mux.HandleFunc("POST /v1/ext-host/state/get", s.extHostAuth(extensionapi.NeedState, s.handleExtHostStateGet))
	mux.HandleFunc("POST /v1/ext-host/state/put", s.extHostAuth(extensionapi.NeedState, s.handleExtHostStatePut))
	mux.HandleFunc("POST /v1/ext-host/once", s.extHostAuth(extensionapi.NeedState, s.handleExtHostOnce))
	mux.HandleFunc("POST /v1/ext-host/claim", s.extHostAuth(extensionapi.NeedState, s.handleExtHostClaim))
	mux.HandleFunc("POST /v1/ext-host/release", s.extHostAuth(extensionapi.NeedState, s.handleExtHostRelease))
	mux.HandleFunc("POST /v1/ext-host/owner", s.extHostAuth(extensionapi.NeedState, s.handleExtHostOwner))
}

func (s *Server) verifyExtHostToken(tok string) (extensionapi.HostGrant, bool) {
	if strings.HasPrefix(tok, extensionapi.HostTokenPrefix) {
		g, ok := extensionapi.VerifyHostGrant(s.extSigningSecret(), tok, time.Now())
		if !ok {
			return extensionapi.HostGrant{}, false
		}
		// Ensure the extension is still registered for this org (or server-wide).
		s.syncOrgExtensions(g.Org)
		if _, exists := s.registry().Get(g.Org, g.Extension); !exists {
			return extensionapi.HostGrant{}, false
		}
		return g, true
	}
	if strings.HasPrefix(tok, "cdet_") {
		g, ok, err := s.store.AuthenticateExtensionToken(tok)
		if err != nil || !ok {
			return extensionapi.HostGrant{}, false
		}
		return g, true
	}
	return extensionapi.HostGrant{}, false
}

func (s *Server) extHostAuth(need extensionapi.Need, fn func(http.ResponseWriter, *http.Request, extensionapi.HostGrant)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := bearer(r)
		g, ok := s.verifyExtHostToken(tok)
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "invalid or expired extension host token")
			return
		}
		if need != "" && !g.HasNeed(need) {
			writeError(w, http.StatusForbidden, "forbidden", "extension "+g.Extension+" was not approved for host permission "+string(need))
			return
		}
		fn(w, r, g)
	}
}

func extHostCheckOrg(w http.ResponseWriter, g extensionapi.HostGrant, org string) (string, bool) {
	if org == "" {
		return g.Org, true
	}
	if org != g.Org {
		writeError(w, http.StatusForbidden, "forbidden", "extension token is scoped to org "+g.Org)
		return "", false
	}
	return org, true
}

func (s *Server) handleExtHostDeliver(w http.ResponseWriter, r *http.Request, g extensionapi.HostGrant) {
	var in struct {
		Org         string              `json:"org"`
		Agent       string              `json:"agent"`
		Text        string              `json:"text"`
		From        string              `json:"from"`
		Watch       *extensionapi.Watch `json:"watch,omitempty"`
		Attachments []pool.Attachment   `json:"attachments,omitempty"`
	}
	if !decode(w, r, &in) {
		return
	}
	org, ok := extHostCheckOrg(w, g, in.Org)
	if !ok {
		return
	}
	h := host{s: s, ext: g.Extension}
	var perr *pool.Error
	if in.Watch != nil || len(in.Attachments) > 0 {
		var watch extensionapi.Watch
		if in.Watch != nil {
			watch = *in.Watch
		}
		perr = h.DeliverWatched(r.Context(), org, in.Agent, in.Text, in.From, watch, in.Attachments...)
	} else {
		perr = h.Deliver(r.Context(), org, in.Agent, in.Text, in.From)
	}
	if perr != nil {
		extensionapi.Fail(w, perr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"delivered": true})
}

func (s *Server) handleExtHostAsk(w http.ResponseWriter, r *http.Request, g extensionapi.HostGrant) {
	var in struct {
		Org      string `json:"org"`
		Agent    string `json:"agent"`
		Question string `json:"question"`
		From     string `json:"from"`
	}
	if !decode(w, r, &in) {
		return
	}
	org, ok := extHostCheckOrg(w, g, in.Org)
	if !ok {
		return
	}
	h := host{s: s, ext: g.Extension}
	ans, perr := h.Ask(r.Context(), org, in.Agent, in.Question, in.From)
	if perr != nil {
		extensionapi.Fail(w, perr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"answer": ans})
}

func (s *Server) handleExtHostAddress(w http.ResponseWriter, r *http.Request, g extensionapi.HostGrant) {
	var in struct {
		Org     string `json:"org"`
		Address string `json:"address"`
	}
	if !decode(w, r, &in) {
		return
	}
	org, ok := extHostCheckOrg(w, g, in.Org)
	if !ok {
		return
	}
	id, perr := s.address(org, in.Address)
	if perr != nil {
		extensionapi.Fail(w, perr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": id})
}

func (s *Server) handleExtHostAgentName(w http.ResponseWriter, r *http.Request, g extensionapi.HostGrant) {
	var in struct {
		Org     string `json:"org"`
		Agent   string `json:"agent"`
		Machine string `json:"machine,omitempty"`
	}
	if !decode(w, r, &in) {
		return
	}
	org, ok := extHostCheckOrg(w, g, in.Org)
	if !ok {
		return
	}
	out := map[string]string{}
	if in.Agent != "" {
		out["name"] = s.agentName(org, in.Agent)
	}
	if in.Machine != "" {
		out["machine_photo"] = s.publicMachinePhoto(org, in.Machine)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleExtHostApprovalCheck(w http.ResponseWriter, r *http.Request, g extensionapi.HostGrant) {
	var in struct {
		Org            string `json:"org"`
		Machine        string `json:"machine"`
		Action         string `json:"action"`
		Subject        string `json:"subject,omitempty"`
		What           string `json:"what"`
		ApprovalHeader string `json:"approval_header,omitempty"`
	}
	if !decode(w, r, &in) {
		return
	}
	org, ok := extHostCheckOrg(w, g, in.Org)
	if !ok {
		return
	}
	// Namespace action under the extension name so an extension cannot forge core actions, and refuse one
	// whose name is the server's own (stored before such names were reserved): its namespace is a core one.
	if extensionapi.CoreName(g.Extension) {
		writeError(w, http.StatusForbidden, "forbidden", "extension name \""+g.Extension+"\" is reserved")
		return
	}
	action := g.Extension + "." + strings.TrimPrefix(in.Action, g.Extension+".")
	cloned := r.Clone(r.Context())
	if in.ApprovalHeader != "" {
		cloned.Header = r.Header.Clone()
		cloned.Header.Set(pool.ApprovalHeader, in.ApprovalHeader)
	}
	if !s.approved(w, cloned, org, in.Machine, change{action: action, subject: in.Subject, binding: hash(in.What)}) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"approved": true})
}

func extLogNamespace(ext, logName string) string {
	logName = strings.TrimSpace(logName)
	if logName == "" {
		return "ext:" + ext
	}
	return "ext:" + ext + "/" + logName
}

func (s *Server) handleExtHostEntriesAppend(w http.ResponseWriter, r *http.Request, g extensionapi.HostGrant) {
	var in struct {
		Org  string `json:"org"`
		Log  string `json:"log,omitempty"`
		Seq  int64  `json:"seq"`
		ID   string `json:"id"`
		Data string `json:"data"`
	}
	if !decode(w, r, &in) {
		return
	}
	org, ok := extHostCheckOrg(w, g, in.Org)
	if !ok {
		return
	}
	err := s.store.AppendLog(extLogNamespace(g.Extension, in.Log), org, extensionapi.Entry{Seq: in.Seq, ID: in.ID, Data: in.Data})
	if errors.Is(err, ErrWritten) {
		writeError(w, http.StatusConflict, "written", "the log already has an entry at that sequence")
		return
	}
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleExtHostEntriesList(w http.ResponseWriter, r *http.Request, g extensionapi.HostGrant) {
	var in struct {
		Org  string `json:"org"`
		Log  string `json:"log,omitempty"`
		From int64  `json:"from"`
	}
	if !decode(w, r, &in) {
		return
	}
	org, ok := extHostCheckOrg(w, g, in.Org)
	if !ok {
		return
	}
	entries, err := s.store.LogEntries(extLogNamespace(g.Extension, in.Log), org, in.From)
	if err != nil {
		storeError(w, err)
		return
	}
	if entries == nil {
		entries = []extensionapi.Entry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

func (s *Server) handleExtHostEntriesTrim(w http.ResponseWriter, r *http.Request, g extensionapi.HostGrant) {
	var in struct {
		Org    string `json:"org"`
		Log    string `json:"log,omitempty"`
		Before int64  `json:"before"`
	}
	if !decode(w, r, &in) {
		return
	}
	org, ok := extHostCheckOrg(w, g, in.Org)
	if !ok {
		return
	}
	if err := s.store.TrimLog(extLogNamespace(g.Extension, in.Log), org, in.Before); err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleExtHostStateGet(w http.ResponseWriter, r *http.Request, g extensionapi.HostGrant) {
	var in struct {
		Org string `json:"org"`
	}
	if !decode(w, r, &in) {
		return
	}
	org, ok := extHostCheckOrg(w, g, in.Org)
	if !ok {
		return
	}
	var data json.RawMessage
	found, err := s.store.GetExtension("ext:"+g.Extension, org, &data)
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"found": found, "data": data})
}

func (s *Server) handleExtHostStatePut(w http.ResponseWriter, r *http.Request, g extensionapi.HostGrant) {
	var in struct {
		Org  string          `json:"org"`
		Data json.RawMessage `json:"data"`
	}
	if !decode(w, r, &in) {
		return
	}
	org, ok := extHostCheckOrg(w, g, in.Org)
	if !ok {
		return
	}
	var cur json.RawMessage
	err := s.store.UpdateExtension(r.Context(), "ext:"+g.Extension, org, &cur, func() error {
		cur = in.Data
		return nil
	})
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleExtHostOnce(w http.ResponseWriter, r *http.Request, g extensionapi.HostGrant) {
	var in struct {
		ID string `json:"id"`
	}
	if !decode(w, r, &in) {
		return
	}
	// Per org: the same extension added to two orgs is two installs, and neither marks the other's IDs seen.
	writeJSON(w, http.StatusOK, map[string]bool{"first": s.store.Once("ext:"+g.Extension+":"+g.Org, in.ID)})
}

func (s *Server) handleExtHostClaim(w http.ResponseWriter, r *http.Request, g extensionapi.HostGrant) {
	var in struct {
		Org string `json:"org"`
		Key string `json:"key"`
	}
	if !decode(w, r, &in) {
		return
	}
	org, ok := extHostCheckOrg(w, g, in.Org)
	if !ok {
		return
	}
	err := s.store.ClaimKey("ext:"+g.Extension, in.Key, org)
	if errors.Is(err, ErrTaken) {
		writeError(w, http.StatusConflict, "taken", "key is held by another org")
		return
	}
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleExtHostRelease(w http.ResponseWriter, r *http.Request, g extensionapi.HostGrant) {
	var in struct {
		Org string `json:"org"`
		Key string `json:"key"`
	}
	if !decode(w, r, &in) {
		return
	}
	org, ok := extHostCheckOrg(w, g, in.Org)
	if !ok {
		return
	}
	if err := s.store.ReleaseKey("ext:"+g.Extension, in.Key, org); err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleExtHostOwner(w http.ResponseWriter, r *http.Request, g extensionapi.HostGrant) {
	var in struct {
		Key string `json:"key"`
	}
	if !decode(w, r, &in) {
		return
	}
	org, ok, err := s.store.KeyOwner("ext:"+g.Extension, in.Key)
	if err != nil {
		storeError(w, err)
		return
	}
	// Only tell this extension whether its own org owns the key, never leak another org's ID.
	writeJSON(w, http.StatusOK, map[string]any{"owned": ok, "mine": ok && org == g.Org})
}

func (s *Server) handleExtHostEntriesConnection(w http.ResponseWriter, r *http.Request, g extensionapi.HostGrant) {
	var in struct {
		Org       string `json:"org"`
		By        string `json:"by"`
		Name      string `json:"name"`
		Workspace string `json:"workspace"`
		Connected bool   `json:"connected"`
	}
	if !decode(w, r, &in) {
		return
	}
	org, ok := extHostCheckOrg(w, g, in.Org)
	if !ok {
		return
	}
	// The entry is about this extension and nothing else, and who did it is the extension's word for it.
	name := g.Extension
	if b, ok := s.registry().Get(org, g.Extension); ok {
		name = b.Manifest().DisplayTitle()
	}
	by := name
	if in.By != "" {
		by = in.By + " (via " + name + ")"
	}
	(host{s: s, ext: g.Extension}).Connection(r, org, by, name, in.Workspace, in.Connected)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleExtHostRoutingFront(w http.ResponseWriter, r *http.Request, g extensionapi.HostGrant) {
	var in struct {
		Org     string `json:"org"`
		Machine string `json:"machine"`
		Channel string `json:"channel"`
		Invited string `json:"invited"`
	}
	if !decode(w, r, &in) {
		return
	}
	org, ok := extHostCheckOrg(w, g, in.Org)
	if !ok {
		return
	}
	agent, found := (host{s: s, ext: g.Extension}).Front(org, extensionapi.Sender{
		Machine: in.Machine, Channel: in.Channel, Invited: in.Invited,
	})
	writeJSON(w, http.StatusOK, map[string]any{"agent": agent, "ok": found})
}

func (s *Server) handleExtHostRoutingAsApp(w http.ResponseWriter, r *http.Request, g extensionapi.HostGrant) {
	var in struct {
		Org   string `json:"org"`
		Agent string `json:"agent"`
	}
	if !decode(w, r, &in) {
		return
	}
	org, ok := extHostCheckOrg(w, g, in.Org)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"as_app": (host{s: s, ext: g.Extension}).AsApp(org, in.Agent)})
}

func (s *Server) handleExtHostRoutingReached(w http.ResponseWriter, r *http.Request, g extensionapi.HostGrant) {
	var in struct {
		Org     string `json:"org"`
		Agent   string `json:"agent"`
		Channel string `json:"channel"`
	}
	if !decode(w, r, &in) {
		return
	}
	org, ok := extHostCheckOrg(w, g, in.Org)
	if !ok {
		return
	}
	(host{s: s, ext: g.Extension}).Reached(org, in.Agent, in.Channel)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleExtHostRoutingListeners(w http.ResponseWriter, r *http.Request, g extensionapi.HostGrant) {
	var in struct {
		Org     string `json:"org"`
		Machine string `json:"machine"`
		Channel string `json:"channel"`
		Invited string `json:"invited"`
	}
	if !decode(w, r, &in) {
		return
	}
	org, ok := extHostCheckOrg(w, g, in.Org)
	if !ok {
		return
	}
	listeners := (host{s: s, ext: g.Extension}).Listeners(org, extensionapi.Sender{
		Machine: in.Machine, Channel: in.Channel, Invited: in.Invited,
	})
	if listeners == nil {
		listeners = []extensionapi.Listener{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"listeners": listeners})
}

func (s *Server) handleExtHostRoutingMayReach(w http.ResponseWriter, r *http.Request, g extensionapi.HostGrant) {
	var in struct {
		Org         string `json:"org"`
		Machine     string `json:"machine"`
		Kind        string `json:"kind"`
		Channel     string `json:"channel"`
		User        string `json:"user"`
		UserMachine string `json:"user_machine"`
		Read        bool   `json:"read"`
		Overheard   bool   `json:"overheard"`
		Member      bool   `json:"member"`
	}
	if !decode(w, r, &in) {
		return
	}
	org, ok := extHostCheckOrg(w, g, in.Org)
	if !ok {
		return
	}
	kind := in.Kind
	if kind == "" {
		kind = g.Extension
	}
	err := (host{s: s, ext: g.Extension}).MayReach(org, in.Machine, extensionapi.Reach{
		Kind: kind, Channel: in.Channel, User: in.User, UserMachine: in.UserMachine,
		Read: in.Read, Overheard: in.Overheard, Member: in.Member,
	})
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"allowed": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"allowed": true})
}

func (s *Server) handleExtHostRoutingStyle(w http.ResponseWriter, r *http.Request, g extensionapi.HostGrant) {
	var in struct {
		Org string `json:"org"`
	}
	if !decode(w, r, &in) {
		return
	}
	org, ok := extHostCheckOrg(w, g, in.Org)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"style": s.store.Style(org)})
}

func (s *Server) handleExtHostRoutingHasOrg(w http.ResponseWriter, r *http.Request, g extensionapi.HostGrant) {
	var in struct {
		Org string `json:"org"`
	}
	if !decode(w, r, &in) {
		return
	}
	org, ok := extHostCheckOrg(w, g, in.Org)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"exists": s.store.HasOrg(org)})
}
