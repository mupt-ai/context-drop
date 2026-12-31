package hires

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/services/server/corehost"
)

const (
	machineAccessTTL      = 30 * time.Minute
	requestMachineAccess  = "request_machine_access"
	legacyAllID           = "legacy:all"
	legacyMachineIDPrefix = "legacy:machine:"
)

type machineScope struct {
	Read  bool `json:"read"`
	Start bool `json:"start"`
	agentapi.HireStartScope
}

func (s *machineScope) validate() error {
	if !s.Read && !s.Start {
		return errors.New("choose read access, start access, or both")
	}
	if s.Start && !s.HireStartScope.Validate() {
		return errors.New("choose absolute, clean start folders or explicitly choose all folders")
	}
	if s.Args && !s.AllFolders {
		return errors.New("custom launch arguments require access to all folders")
	}
	if !s.Start && (s.StopOwn || s.Args || s.AllFolders || len(s.Folders) != 0) {
		return errors.New("stopping own agents, folders and arguments require start access")
	}
	s.Folders = slices.Compact(slices.Clone(s.Folders))
	if s.Folders == nil {
		s.Folders = []string{}
	}
	return nil
}

type machineAccessRequest struct {
	ID             string       `json:"id"`
	Scope          machineScope `json:"scope"`
	Status         string       `json:"status"`
	Expires        time.Time    `json:"expires_at"`
	Requester      string       `json:"requester"`
	RequesterSince string       `json:"requester_since"`
	Owner          string       `json:"owner"`
	OwnerSince     string       `json:"owner_since"`
}

type machineAccessPolicy struct {
	Target     string                `json:"target"`
	Generation string                `json:"generation,omitempty"`
	Grant      *machineScope         `json:"grant,omitempty"`
	Owner      string                `json:"owner,omitempty"`
	OwnerSince string                `json:"owner_since,omitempty"`
	Request    *machineAccessRequest `json:"request,omitempty"`
}

// active is what the machine's owner granted, while it is still that machine and still theirs. A revocation is kept
// as a denial, so a hire given every machine does not get this one back: only a new confirmation grants it again.
func (p machineAccessPolicy) active(t corehost.MachineAccessTarget) *machineScope {
	if p.Target != t.ID || p.Owner != t.Owner || p.OwnerSince != t.OwnerSince || t.Owner == "" {
		return nil
	}
	return p.Grant
}

// snapshotMachineAccess captures the hire's effective machine grants at the start of a turn.
// Only active policy entries (grants or denial generations) are included, never pending requests.
func (c hire) snapshotMachineAccess() *turnMachineAccess {
	snap := &turnMachineAccess{
		Machines: slices.Clone(c.Machines),
	}
	for name, entry := range c.MachineAccess {
		if entry.Generation != "" || entry.Grant != nil {
			if snap.MachineAccess == nil {
				snap.MachineAccess = map[string]machineAccessPolicy{}
			}
			entry.Request = nil
			if entry.Grant != nil {
				g := *entry.Grant
				g.Folders = slices.Clone(g.Folders)
				entry.Grant = &g
			}
			snap.MachineAccess[name] = entry
		}
	}
	return snap
}

// machineScopeCovers reports whether live authorizes everything old authorized.
func machineScopeCovers(live, old machineScope) bool {
	if old.Read && !live.Read {
		return false
	}
	if !old.Start {
		return true
	}
	if !live.Start || (old.StopOwn && !live.StopOwn) || (old.Args && !live.Args) || (old.AllFolders && !live.AllFolders) {
		return false
	}
	if live.AllFolders {
		return true
	}
	for _, folder := range old.Folders {
		if !slices.Contains(live.Folders, folder) {
			return false
		}
	}
	return true
}

// stillAllowsMachineAccess reports whether every machine permission active in snap is still
// authorized under c's live machine settings. Any revocation, narrowing, ownership/instance
// change, or replacement of a legacy machine grant with a scoped grant returns false.
func (c hire) stillAllowsMachineAccess(snap *turnMachineAccess) bool {
	if snap == nil {
		return false
	}
	if slices.Contains(snap.Machines, hireapi.All) {
		if !slices.Contains(c.Machines, hireapi.All) {
			return false
		}
		// Any machine that relied on legacy "*" (not overridden in snap.MachineAccess) cannot
		// acquire a scoped override or revocation without losing legacy terminal control or access.
		for name, live := range c.MachineAccess {
			if live.Generation == "" && live.Grant == nil {
				continue
			}
			if _, had := snap.MachineAccess[name]; !had {
				return false
			}
		}
	}
	for _, name := range snap.Machines {
		if name == hireapi.All {
			continue
		}
		if _, overridden := snap.MachineAccess[name]; overridden {
			continue
		}
		if !slices.Contains(c.Machines, hireapi.All) && !slices.Contains(c.Machines, name) {
			return false
		}
		if live := c.MachineAccess[name]; live.Generation != "" || live.Grant != nil {
			return false
		}
	}
	for name, old := range snap.MachineAccess {
		if old.Grant == nil {
			continue
		}
		live := c.MachineAccess[name]
		if live.Grant == nil || live.Target != old.Target || live.Owner != old.Owner || live.OwnerSince != old.OwnerSince {
			return false
		}
		if !machineScopeCovers(*live.Grant, *old.Grant) {
			return false
		}
	}
	return true
}

// turnMachineAccessFor computes the effective machine policy for an in-flight turn whose live
// machine grants expanded since claim: permissions are capped to snap intersected with live policy.
func (c hire) turnMachineAccessFor(snap *turnMachineAccess, t corehost.MachineAccessTarget) corehost.MachineAccess {
	live := c.MachineAccess[t.Name]
	old, hadOld := snap.MachineAccess[t.Name]
	if !hadOld {
		if live.Generation != "" || live.Grant != nil {
			return corehost.MachineAccess{ID: "turn-snapshot"}
		}
		return corehost.MachineAccess{}
	}
	out := corehost.MachineAccess{ID: cmp.Or(old.Generation, live.Generation, "turn-snapshot")}
	oldActive := old.active(t)
	liveActive := live.active(t)
	if oldActive == nil || liveActive == nil {
		return out
	}
	out.Read = oldActive.Read && liveActive.Read
	if oldActive.Start && liveActive.Start && c.has("start_agent") {
		scope := oldActive.HireStartScope
		scope.StopOwn = scope.StopOwn && liveActive.StopOwn
		scope.Folders = slices.Clone(scope.Folders)
		out.Start = &agentapi.AuthorizedHireStart{HireStartScope: scope, TargetCredentialHash: t.CredentialHash}
	}
	return out
}

// MachineAccess is used by the core tools. An override with an invalid machine or ownership epoch
// fails closed instead of falling through to the hire's own list of machines. When turn is non-empty,
// access is also bound to that active turn and capped to the turn's pre-grant snapshot so an in-flight
// turn never gains expanded permissions mid-turn.
func (e *Ext) MachineAccess(org, id, turn string, t corehost.MachineAccessTarget) (corehost.MachineAccess, error) {
	if !e.ready {
		return corehost.MachineAccess{}, errNoAgent
	}
	m, _, ok := agentapi.SplitID(id)
	if !ok || !agentapi.IsAgentMachine(m) {
		return corehost.MachineAccess{}, errNoAgent
	}
	c, err := e.get(org, strings.TrimPrefix(m, agentapi.AgentPrefix))
	if err != nil || c.id(org) != id {
		return corehost.MachineAccess{}, errNoAgent
	}
	if turn != "" {
		j := c.turnJob()
		if j == nil || j.ID != turn || !c.turnScopeValid(*j) {
			return corehost.MachineAccess{ID: "turn-ended"}, nil
		}
		if j.TurnAccess != nil && !c.unchanged(*j) {
			return c.turnMachineAccessFor(j.TurnAccess, t), nil
		}
	}
	p := c.MachineAccess[t.Name]
	out := corehost.MachineAccess{ID: p.Generation}
	if g := p.active(t); g != nil {
		out.Read = g.Read
		if g.Start && c.has("start_agent") {
			out.Start = &agentapi.AuthorizedHireStart{HireStartScope: g.HireStartScope, TargetCredentialHash: t.CredentialHash}
		}
	}
	return out, nil
}

type machineAccessView struct {
	Current     *machineScope `json:"current,omitempty"`
	LegacyGiven bool          `json:"legacy_given,omitempty"`
	ID          string        `json:"id"`
	Hire        string        `json:"hire"`
	HireID      string        `json:"hire_id"`
	Machine     string        `json:"machine"`
	MachineName string        `json:"machine_name"`
	Scope       machineScope  `json:"scope"`
	Status      string        `json:"status"`
	Expires     time.Time     `json:"expires_at"`
	CanConfirm  bool          `json:"can_confirm"`
	URL         string        `json:"url"`
}

func accessView(base, org string, c hire, t corehost.MachineAccessTarget, req machineAccessRequest, user string) machineAccessView {
	status := req.Status
	if status == "pending" && !time.Now().Before(req.Expires) {
		status = "expired"
	}
	q := url.Values{"machine_access_request": {req.ID}, "org": {org}}
	p := c.MachineAccess[t.Name]
	legacy := p.Generation == "" && (slices.Contains(c.Machines, hireapi.All) || slices.Contains(c.Machines, t.Name))
	return machineAccessView{Current: p.active(t), LegacyGiven: legacy, ID: req.ID, Hire: c.preferred(), HireID: c.id(org), Machine: t.ID, MachineName: t.Name, Scope: req.Scope,
		Status: status, Expires: req.Expires, CanConfirm: status == "pending" && user != "" && user == req.Owner,
		URL: strings.TrimRight(base, "/") + "/?" + q.Encode()}
}

type machineAccessRow struct {
	ID           string              `json:"id"`
	Name         string              `json:"name"`
	OwnerName    string              `json:"owner_name"`
	CanRequest   bool                `json:"can_request"`
	CanManage    bool                `json:"can_manage"`
	CanRevoke    bool                `json:"can_revoke"`
	LegacyGiven  bool                `json:"legacy_given"`
	LegacyTarget string              `json:"legacy_target,omitempty"`
	Revoked      bool                `json:"revoked"`
	Grant        *machineScope       `json:"grant"`
	Pending      []machineAccessView `json:"pending"`
}

type machineAccessInput struct {
	Machine string       `json:"machine"`
	Scope   machineScope `json:"scope"`
}

var (
	errAccessForbidden = agentapi.Errorf("forbidden", "only the machine owner or an org owner can request access. Only the signed-in machine owner can confirm")
	errAccessGone      = agentapi.Errorf("not_found", "that hire, joined machine, or request is no longer available")
	errAccessDecided   = agentapi.Errorf("gone", "the request already ended; nothing changed")
	errAccessTarget    = agentapi.Errorf("bad_request", "choose one exact joined machine with a signed-in owner; a cloud hire cannot infer which computer you mean")
)

func accessError(w http.ResponseWriter, err error) {
	var perr *agentapi.Error
	if !errors.As(err, &perr) {
		sdk.WriteError(w, http.StatusInternalServerError, "failed", "could not update machine access")
		return
	}
	code := map[string]int{"bad_request": 400, "forbidden": 403, "not_found": 404, "gone": 410}[perr.Code]
	sdk.WriteError(w, code, perr.Code, perr.Message)
}

func (e *Ext) accessBase(r *http.Request) string {
	if base := e.host.ConsoleBase(); base != "" || r == nil {
		return base
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func (e *Ext) registerMachineAccess(mux *http.ServeMux, h sdk.Host) {
	mux.HandleFunc("GET /api/agents/{name}/machine-access", h.Web(e.webMachineAccess))
	mux.HandleFunc("PUT /api/agents/{name}/machine-access", h.Web(e.webSaveMachineAccess))
	mux.HandleFunc("POST /api/agents/{name}/machine-access", h.Web(e.webRequestMachineAccess))
	mux.HandleFunc("DELETE /api/agents/{name}/machine-access/{machine}", h.Web(e.webRevokeMachineAccess))
	mux.HandleFunc("GET /api/agent-machine-access/{id}", h.Web(e.webMachineAccessRequest))
	mux.HandleFunc("POST /api/agent-machine-access/{id}/confirm", h.Web(e.webDecideMachineAccess))
}

func (e *Ext) webMachineAccess(w http.ResponseWriter, r *http.Request, viewer sdk.WebCaller) {
	c, ok := e.webNamed(w, r, viewer)
	if !ok {
		return
	}
	targets, err := e.host.MachineAccessTargets(viewer.Org)
	if err != nil {
		accessError(w, err)
		return
	}
	rows := []machineAccessRow{}
	edits := mayEdit(viewer)
	joined := make(map[string]bool, len(targets))
	for _, t := range targets {
		joined[t.Name] = true
		owns := viewer.UserID != "" && viewer.UserID == t.Owner
		if !edits && !owns {
			continue
		}
		p := c.MachineAccess[t.Name]
		g := p.active(t)
		given := slices.Contains(c.Machines, hireapi.All) || slices.Contains(c.Machines, t.Name)
		row := machineAccessRow{ID: t.ID, Name: t.Name, OwnerName: t.OwnerName, CanRequest: canRequestAccess(viewer.UserID, edits, t), CanManage: owns,
			CanRevoke: owns || edits, LegacyGiven: given && p.Generation == "", Revoked: p.Generation != "" && g == nil, Grant: g, Pending: []machineAccessView{}}
		if req := p.Request; visibleRequest(t, p, viewer.UserID, edits) && req.Status == "pending" && time.Now().Before(req.Expires) {
			row.Pending = append(row.Pending, accessView(e.accessBase(r), viewer.Org, c, t, *req, viewer.UserID))
		}
		rows = append(rows, row)
	}
	if edits {
		if slices.Contains(c.Machines, hireapi.All) {
			rows = append(rows, machineAccessRow{
				ID: legacyAllID, Name: "Future machines", OwnerName: "Any machine that joins",
				CanRevoke: true, LegacyGiven: true, LegacyTarget: "future", Pending: []machineAccessView{},
			})
		}
		seen := map[string]bool{}
		for _, name := range c.Machines {
			if name == hireapi.All || joined[name] || seen[name] || c.MachineAccess[name].Generation != "" {
				continue
			}
			seen[name] = true
			rows = append(rows, machineAccessRow{
				ID: legacyMachineIDPrefix + name, Name: name, OwnerName: "Not joined",
				CanRevoke: true, LegacyGiven: true, LegacyTarget: "unjoined", Pending: []machineAccessView{},
			})
		}
	}
	sdk.WriteJSON(w, 200, map[string]any{"machines": rows})
}

func visibleRequest(t corehost.MachineAccessTarget, p machineAccessPolicy, viewer string, edits bool) bool {
	return viewer != "" && t.Owner != "" && p.Target == t.ID && p.Request != nil &&
		p.Request.Owner == t.Owner && p.Request.OwnerSince == t.OwnerSince && (edits || viewer == t.Owner)
}

func (e *Ext) accessTarget(org, key string, byName bool) (corehost.MachineAccessTarget, error) {
	if key == "" {
		return corehost.MachineAccessTarget{}, errAccessTarget
	}
	targets, err := e.host.MachineAccessTargets(org)
	if err != nil {
		return corehost.MachineAccessTarget{}, err
	}
	for _, t := range targets {
		if byName && t.Name == key || !byName && t.ID == key {
			return t, nil
		}
	}
	return corehost.MachineAccessTarget{}, errAccessTarget
}

// updateAccess serializes decisions, revocations, and hire edits on the same row. Recheck the exact
// hire instance, joined machine, current membership and owner inside that transaction.
func (e *Ext) updateAccess(ctx context.Context, org string, cur hire, t corehost.MachineAccessTarget, actor string, extra []string,
	fn func(*hire, corehost.AccessMember, map[string]corehost.AccessMember) error) error {
	if actor == "" {
		return errAccessForbidden
	}
	var st orgState
	return e.host.UpdateMachineAccess(ctx, Name, org, &st, func(check corehost.CheckMachineAccess) error {
		c := st.Agents[cur.Name]
		if c == nil || c.id(org) != cur.id(org) {
			return errAccessGone
		}
		people := append([]string{actor, t.Owner}, extra...)
		live, members, err := check(t.Name, people...)
		if err != nil {
			return err
		}
		if live.ID != t.ID || live.Owner != t.Owner || live.OwnerSince != t.OwnerSince {
			return errAccessGone
		}
		me := members[actor]
		if me.Since == "" {
			return errAccessForbidden
		}
		if c.MachineAccess == nil {
			c.MachineAccess = map[string]machineAccessPolicy{}
		}
		return fn(c, me, members)
	})
}

// An org owner may ask on someone else's behalf. Any current member may ask on their own machine.
func canRequestAccess(actor string, orgOwner bool, target corehost.MachineAccessTarget) bool {
	return actor != "" && target.Owner != "" && (orgOwner || actor == target.Owner)
}

func (e *Ext) stageMachineAccess(ctx context.Context, org string, cur hire, t corehost.MachineAccessTarget, actor, since, turn string, scope machineScope) (req machineAccessRequest, err error) {
	if t.Owner == "" {
		return req, errAccessTarget
	}
	if err := scope.validate(); err != nil {
		return req, agentapi.Errorf("bad_request", "%v", err)
	}
	err = e.updateAccess(ctx, org, cur, t, actor, nil, func(c *hire, m corehost.AccessMember, _ map[string]corehost.AccessMember) error {
		if !canRequestAccess(actor, m.Owner, t) || (since != "" && since != m.Since) {
			return errAccessForbidden
		}
		if turn != "" {
			j := c.turnJob()
			if j == nil || j.ID != turn || j.App != nil || !c.has(requestMachineAccess) ||
				!slices.ContainsFunc(c.inTurn(*j, nil), func(p job) bool { return p.Requester == actor && p.MemberSince == since }) {
				return errAccessForbidden
			}
		}
		p := c.MachineAccess[t.Name]
		if old := p.Request; visibleRequest(t, p, actor, true) && old.Status == "pending" && time.Now().Before(old.Expires) &&
			old.Requester == actor && old.RequesterSince == m.Since && old.Scope.Read == scope.Read && old.Scope.Start == scope.Start &&
			old.Scope.StopOwn == scope.StopOwn && old.Scope.Args == scope.Args && old.Scope.AllFolders == scope.AllFolders && slices.Equal(old.Scope.Folders, scope.Folders) {
			req = *old
			return nil
		}
		req = machineAccessRequest{ID: rand.Text(), Scope: scope, Status: "pending", Expires: time.Now().UTC().Add(machineAccessTTL),
			Requester: actor, RequesterSince: m.Since, Owner: t.Owner, OwnerSince: t.OwnerSince}
		if p.Target != t.ID {
			p.Grant = nil
		}
		p.Target, p.Request = t.ID, &req
		c.MachineAccess[t.Name] = p
		return nil
	})
	return req, err
}

func (e *Ext) guardedAccessHire(w http.ResponseWriter, r *http.Request, viewer sdk.WebCaller) (hire, bool) {
	c, ok := e.webNamed(w, r, viewer)
	if ok {
		if id := r.URL.Query().Get("agent"); id != "" && id != c.id(viewer.Org) {
			agentChanged(w, c.Name)
			return c, false
		}
	}
	return c, ok
}

// Only the signed-in console can replace a grant directly. Requests from keys
// and chat still need the owner to review and confirm a pending request.
func (e *Ext) webSaveMachineAccess(w http.ResponseWriter, r *http.Request, viewer sdk.WebCaller) {
	c, ok := e.guardedAccessHire(w, r, viewer)
	if !ok {
		return
	}
	var in machineAccessInput
	if !sdk.Decode(w, r, &in) {
		return
	}
	t, err := e.accessTarget(viewer.Org, in.Machine, false)
	if err != nil {
		accessError(w, err)
		return
	}
	if viewer.UserID == "" || viewer.UserID != t.Owner {
		accessError(w, errAccessForbidden)
		return
	}
	if r.URL.Query().Get("agent") == "" {
		bad(w, "choose the exact hire")
		return
	}
	if err := in.Scope.validate(); err != nil {
		bad(w, "%v", err)
		return
	}
	err = e.updateAccess(r.Context(), viewer.Org, c, t, viewer.UserID, nil, func(cur *hire, _ corehost.AccessMember, _ map[string]corehost.AccessMember) error {
		cur.MachineAccess[t.Name] = machineAccessPolicy{Target: t.ID, Generation: newID(), Grant: &in.Scope, Owner: t.Owner, OwnerSince: t.OwnerSince}
		cur.Machines = withoutMachine(cur.Machines, t.Name)
		return nil
	})
	if err != nil {
		accessError(w, err)
		return
	}
	e.host.Changed(r, viewer.Org, viewer.Name, "machine access for "+c.preferred()+" on "+t.Name)
	w.WriteHeader(http.StatusNoContent)
}

func (e *Ext) webRequestMachineAccess(w http.ResponseWriter, r *http.Request, viewer sdk.WebCaller) {
	c, ok := e.guardedAccessHire(w, r, viewer)
	if !ok {
		return
	}
	var in machineAccessInput
	if !sdk.Decode(w, r, &in) {
		return
	}
	t, err := e.accessTarget(viewer.Org, in.Machine, false)
	if err != nil {
		accessError(w, err)
		return
	}
	if !canRequestAccess(viewer.UserID, mayEdit(viewer), t) {
		accessError(w, errAccessForbidden)
		return
	}
	req, err := e.stageMachineAccess(r.Context(), viewer.Org, c, t, viewer.UserID, "", "", in.Scope)
	if err != nil {
		accessError(w, err)
		return
	}
	sdk.WriteJSON(w, 201, accessView(e.accessBase(r), viewer.Org, c, t, req, viewer.UserID))
}

func (e *Ext) findAccessRequest(org, id string) (hire, corehost.MachineAccessTarget, machineAccessPolicy, error) {
	st, err := e.all(org)
	if err != nil {
		return hire{}, corehost.MachineAccessTarget{}, machineAccessPolicy{}, err
	}
	for _, c := range st.Agents {
		for name, p := range c.MachineAccess {
			if p.Request != nil && p.Request.ID == id {
				t, err := e.accessTarget(org, name, true)
				if err == errAccessTarget {
					err = errAccessGone
				}
				return *c, t, p, err
			}
		}
	}
	return hire{}, corehost.MachineAccessTarget{}, machineAccessPolicy{}, errAccessGone
}

func (e *Ext) webMachineAccessRequest(w http.ResponseWriter, r *http.Request, viewer sdk.WebCaller) {
	c, t, p, err := e.findAccessRequest(viewer.Org, r.PathValue("id"))
	if err == nil && !visibleRequest(t, p, viewer.UserID, mayEdit(viewer)) {
		err = errAccessGone
	}
	if err != nil {
		accessError(w, err)
		return
	}
	sdk.WriteJSON(w, 200, accessView(e.accessBase(r), viewer.Org, c, t, *p.Request, viewer.UserID))
}

func (e *Ext) webDecideMachineAccess(w http.ResponseWriter, r *http.Request, viewer sdk.WebCaller) {
	var in struct {
		Approve *bool `json:"approve"`
		StopOwn bool  `json:"stop_own"`
	}
	if !sdk.Decode(w, r, &in) {
		return
	}
	if in.Approve == nil {
		bad(w, "choose approve or deny")
		return
	}
	c, t, p, err := e.findAccessRequest(viewer.Org, r.PathValue("id"))
	if err != nil {
		accessError(w, err)
		return
	}
	if viewer.UserID == "" || viewer.UserID != t.Owner {
		accessError(w, errAccessForbidden)
		return
	}
	var decided machineAccessRequest
	err = e.updateAccess(r.Context(), viewer.Org, c, t, viewer.UserID, []string{p.Request.Requester}, func(cur *hire, _ corehost.AccessMember, people map[string]corehost.AccessMember) error {
		p := cur.MachineAccess[t.Name]
		req := p.Request
		if !visibleRequest(t, p, viewer.UserID, false) || req.ID != r.PathValue("id") {
			return errAccessGone
		}
		if req.Status != "pending" || !time.Now().Before(req.Expires) {
			return errAccessDecided
		}
		if *in.Approve {
			// A pending request may predate the restriction on custom arguments.
			if err := req.Scope.validate(); err != nil {
				return agentapi.Errorf("bad_request", "%v", err)
			}
			// Older consoles cannot show this permission. Never let one approve it silently.
			if in.StopOwn != req.Scope.StopOwn {
				return agentapi.Errorf("bad_request", "reload to review the stop permission before approving")
			}
			maker := people[req.Requester]
			if maker.Since == "" || maker.Since != req.RequesterSince || !canRequestAccess(req.Requester, maker.Owner, t) {
				return errAccessDecided
			}
			req.Status = "approved"
			p.Generation, p.Grant, p.Owner, p.OwnerSince = req.ID, &req.Scope, t.Owner, t.OwnerSince
			cur.Machines = withoutMachine(cur.Machines, t.Name)
		} else {
			req.Status = "denied"
		}
		cur.MachineAccess[t.Name], decided, c = p, *req, *cur
		return nil
	})
	if err != nil {
		accessError(w, err)
		return
	}
	if *in.Approve {
		e.host.Changed(r, viewer.Org, viewer.Name, "machine access for "+c.preferred()+" on "+t.Name)
	}
	sdk.WriteJSON(w, 200, accessView(e.accessBase(r), viewer.Org, c, t, decided, viewer.UserID))
}

func (e *Ext) webRevokeMachineAccess(w http.ResponseWriter, r *http.Request, viewer sdk.WebCaller) {
	c, ok := e.guardedAccessHire(w, r, viewer)
	if !ok {
		return
	}
	target := r.PathValue("machine")
	if target == legacyAllID || strings.HasPrefix(target, legacyMachineIDPrefix) {
		e.revokeLegacyAccess(w, r, viewer, c, target)
		return
	}
	t, err := e.accessTarget(viewer.Org, target, false)
	if err == nil {
		err = e.updateAccess(r.Context(), viewer.Org, c, t, viewer.UserID, nil, func(cur *hire, m corehost.AccessMember, _ map[string]corehost.AccessMember) error {
			if viewer.UserID != t.Owner && !m.Owner {
				return errAccessForbidden
			}
			cur.MachineAccess[t.Name] = machineAccessPolicy{Target: t.ID, Generation: newID()}
			cur.Machines = withoutMachine(cur.Machines, t.Name)
			return nil
		})
	}
	if err != nil {
		accessError(w, err)
		return
	}
	e.host.Changed(r, viewer.Org, viewer.Name, "revoked machine access for "+c.preferred()+" on "+t.Name)
	w.WriteHeader(http.StatusNoContent)
}

func (e *Ext) revokeLegacyAccess(w http.ResponseWriter, r *http.Request, viewer sdk.WebCaller, cur hire, target string) {
	if viewer.UserID == "" {
		accessError(w, errAccessForbidden)
		return
	}
	future := target == legacyAllID
	name, _ := strings.CutPrefix(target, legacyMachineIDPrefix)
	if !future && (name == "" || name == hireapi.All) {
		accessError(w, errAccessGone)
		return
	}
	var st orgState
	err := e.host.UpdateLegacyMachineAccess(r.Context(), Name, viewer.Org, &st, func(check corehost.CheckLegacyMachineAccess) error {
		c := st.Agents[cur.Name]
		if c == nil || c.id(viewer.Org) != cur.id(viewer.Org) {
			return errAccessGone
		}
		joined, members, err := check(viewer.UserID)
		if err != nil {
			return err
		}
		me := members[viewer.UserID]
		if me.Since == "" || !me.Owner {
			return errAccessForbidden
		}
		if c.MachineAccess == nil {
			c.MachineAccess = map[string]machineAccessPolicy{}
		}
		if future {
			if !slices.Contains(c.Machines, hireapi.All) {
				return nil
			}
			// Preserve every currently joined machine that relied on "*" so revoking future-machine
			// legacy access never silently drops an existing machine's permissions.
			next := []string{}
			for _, existing := range c.Machines {
				if existing != hireapi.All && c.MachineAccess[existing].Generation == "" {
					next = append(next, existing)
				}
			}
			for _, t := range joined {
				if c.MachineAccess[t.Name].Generation == "" {
					next = append(next, t.Name)
				}
			}
			slices.Sort(next)
			c.Machines = slices.Compact(next)
			return nil
		}
		if !slices.Contains(c.Machines, name) {
			return errAccessGone
		}
		c.Machines = withoutMachine(c.Machines, name)
		var targetID string
		if liveIdx := slices.IndexFunc(joined, func(t corehost.MachineAccessTarget) bool { return t.Name == name }); liveIdx >= 0 {
			targetID = joined[liveIdx].ID
		}
		// Record a denial generation even when unjoined so a concurrent "*" wildcard cannot grant access on later join.
		c.MachineAccess[name] = machineAccessPolicy{Target: targetID, Generation: newID()}
		return nil
	})
	if err != nil {
		accessError(w, err)
		return
	}
	if future {
		e.host.Changed(r, viewer.Org, viewer.Name, "revoked legacy future-machine access for "+cur.preferred())
	} else {
		e.host.Changed(r, viewer.Org, viewer.Name, "revoked legacy machine access for "+cur.preferred()+" on "+name)
	}
	w.WriteHeader(http.StatusNoContent)
}

func withoutMachine(machines []string, name string) []string {
	if !slices.Contains(machines, name) {
		return machines
	}
	next := make([]string, 0, len(machines))
	for _, m := range machines {
		if m != name {
			next = append(next, m)
		}
	}
	return next
}

func (e *Ext) toolMachineAccess(ctx context.Context, org string, c hire, in tool) (string, error) {
	// Any of the people the turn has messages from may be who asks, and each may only ask for what they could alone.
	var askers []job
	if j := c.turnJob(); j != nil && j.App == nil && j.ID == in.Turn {
		for _, p := range c.inTurn(*j, in.Seen) {
			if p.Requester != "" && p.MemberSince != "" && !slices.ContainsFunc(askers, func(a job) bool { return a.Requester == p.Requester }) {
				askers = append(askers, p)
			}
		}
	}
	if len(askers) == 0 {
		return "", errors.New("a signed-in person's current message is required to request access; use the hire's Settings in the console")
	}
	var input machineAccessInput
	if err := json.Unmarshal(in.Args, &input); err != nil {
		return "", err
	}
	// With no explicit target, return candidates to ask about, never select one (even if there's only one).
	if input.Machine == "" {
		targets, err := e.host.MachineAccessTargets(org)
		if err != nil {
			return "", err
		}
		var names []string
		for _, a := range askers {
			_, since, ok, err := e.host.Member(org, a.Requester)
			if err != nil || !ok || since != a.MemberSince {
				return "", errAccessForbidden
			}
			for _, t := range targets {
				if t.Owner == a.Requester {
					names = append(names, t.Name)
				}
			}
		}
		if len(names) == 0 {
			return "No joined machines are owned by the person who asked. Ask for the exact name of the joined machine; nothing was changed.", nil
		}
		return "Ask them which joined machine they mean: " + strings.Join(names, ", ") + ". Nothing was changed.", nil
	}
	t, err := e.accessTarget(org, input.Machine, true)
	if err != nil {
		return "", err
	}
	// The machine's owner asks before anyone else does for them.
	if i := slices.IndexFunc(askers, func(a job) bool { return a.Requester == t.Owner }); i > 0 {
		askers[0], askers[i] = askers[i], askers[0]
	}
	var req machineAccessRequest
	for _, a := range askers {
		if req, err = e.stageMachineAccess(ctx, org, c, t, a.Requester, a.MemberSince, in.Turn, input.Scope); !errors.Is(err, errAccessForbidden) {
			break
		}
	}
	if err != nil {
		return "", err
	}
	view := accessView(e.accessBase(nil), org, c, t, req, "")
	return fmt.Sprintf("Nothing has changed yet. %s, the owner of %s, must sign in and confirm the exact scope for %s: %s", t.OwnerName, t.Name, c.preferred(), view.URL), nil
}

// onlyReduces reports whether next, a hire's machines as the console sends them, adds none to old: a machine is added
// only by its owner confirming a request.
func onlyReduces(old, next []string) bool {
	if len(next) == 0 || len(next) == 1 && next[0] == hireapi.None || slices.Contains(old, hireapi.All) {
		return true
	}
	for _, name := range next {
		if !slices.Contains(old, name) {
			return false
		}
	}
	return true
}
