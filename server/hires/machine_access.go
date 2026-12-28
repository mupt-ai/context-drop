package hires

import (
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

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/server/corehost"
)

const machineAccessTTL = 30 * time.Minute
const requestMachineAccess = "request_machine_access"

type machineScope struct {
	Read  bool `json:"read"`
	Start bool `json:"start"`
	pool.HireStartScope
}

func (s *machineScope) validate() error {
	if !s.Read && !s.Start {
		return errors.New("choose read access, start access, or both")
	}
	if s.Start && !s.HireStartScope.Validate() {
		return errors.New("choose absolute, clean start folders or explicitly choose all folders")
	}
	if !s.Start && (s.Args || s.AllFolders || len(s.Folders) != 0) {
		return errors.New("folders and arguments require start access")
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

// MachineAccess is used by the core tools. An override with an invalid machine or ownership epoch
// fails closed instead of falling through to the hire's own list of machines.
func (e *Ext) MachineAccess(org, id string, t corehost.MachineAccessTarget) (corehost.MachineAccess, error) {
	if !e.ready {
		return corehost.MachineAccess{}, errNoAgent
	}
	m, _, ok := pool.SplitID(id)
	if !ok || !pool.IsAgentMachine(m) {
		return corehost.MachineAccess{}, errNoAgent
	}
	c, err := e.get(org, strings.TrimPrefix(m, pool.AgentPrefix))
	if err != nil || c.id(org) != id {
		return corehost.MachineAccess{}, errNoAgent
	}
	p := c.MachineAccess[t.Name]
	out := corehost.MachineAccess{ID: p.Generation}
	if g := p.active(t); g != nil {
		out.Read = g.Read
		if g.Start && c.has("start_agent") {
			out.Start = &pool.AuthorizedHireStart{HireStartScope: g.HireStartScope, TargetCredentialHash: t.CredentialHash}
		}
	}
	return out, nil
}

type machineAccessView struct {
	ID          string       `json:"id"`
	Hire        string       `json:"hire"`
	HireID      string       `json:"hire_id"`
	Machine     string       `json:"machine"`
	MachineName string       `json:"machine_name"`
	Scope       machineScope `json:"scope"`
	Status      string       `json:"status"`
	Expires     time.Time    `json:"expires_at"`
	CanConfirm  bool         `json:"can_confirm"`
	URL         string       `json:"url"`
}

func accessView(base, org string, c hire, t corehost.MachineAccessTarget, req machineAccessRequest, user string) machineAccessView {
	status := req.Status
	if status == "pending" && !time.Now().Before(req.Expires) {
		status = "expired"
	}
	q := url.Values{"machine_access_request": {req.ID}, "org": {org}}
	return machineAccessView{ID: req.ID, Hire: c.preferred(), HireID: c.id(org), Machine: t.ID, MachineName: t.Name, Scope: req.Scope,
		Status: status, Expires: req.Expires, CanConfirm: status == "pending" && user != "" && user == req.Owner,
		URL: strings.TrimRight(base, "/") + "/?" + q.Encode()}
}

type machineAccessRow struct {
	ID          string              `json:"id"`
	Name        string              `json:"name"`
	OwnerName   string              `json:"owner_name"`
	CanRequest  bool                `json:"can_request"`
	CanManage   bool                `json:"can_manage"`
	CanRevoke   bool                `json:"can_revoke"`
	LegacyGiven bool                `json:"legacy_given"`
	Revoked     bool                `json:"revoked"`
	Grant       *machineScope       `json:"grant"`
	Pending     []machineAccessView `json:"pending"`
}

type machineAccessInput struct {
	Machine string       `json:"machine"`
	Scope   machineScope `json:"scope"`
}

var (
	errAccessForbidden = pool.Errorf("forbidden", "only the signed-in machine owner can confirm; only a hire editor can request access")
	errAccessGone      = pool.Errorf("not_found", "that hire, joined machine, or request is no longer available")
	errAccessDecided   = pool.Errorf("gone", "the request already ended; nothing changed")
	errAccessTarget    = pool.Errorf("bad_request", "choose one exact joined machine with a signed-in owner; a cloud hire cannot infer which computer you mean")
)

func accessError(w http.ResponseWriter, err error) {
	var perr *pool.Error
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
	edits := mayEdit(viewer, c)
	for _, t := range targets {
		owns := viewer.UserID != "" && viewer.UserID == t.Owner
		if !edits && !owns {
			continue
		}
		p := c.MachineAccess[t.Name]
		g := p.active(t)
		given := slices.Contains(c.Machines, hireapi.All) || slices.Contains(c.Machines, t.Name) ||
			c.DelegateCreator && c.Owner != "" && c.Owner == t.Owner && slices.Contains(c.Machines, "mine")
		row := machineAccessRow{ID: t.ID, Name: t.Name, OwnerName: t.OwnerName, CanRequest: edits && t.Owner != "", CanManage: owns,
			CanRevoke: owns || edits, LegacyGiven: given && p.Generation == "", Revoked: p.Generation != "" && g == nil, Grant: g, Pending: []machineAccessView{}}
		if req := p.Request; visibleRequest(t, p, viewer.UserID, edits) && req.Status == "pending" && time.Now().Before(req.Expires) {
			row.Pending = append(row.Pending, accessView(e.accessBase(r), viewer.Org, c, t, *req, viewer.UserID))
		}
		rows = append(rows, row)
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

func (e *Ext) stageMachineAccess(ctx context.Context, org string, cur hire, t corehost.MachineAccessTarget, actor, since, turn string, scope machineScope) (req machineAccessRequest, err error) {
	if t.Owner == "" {
		return req, errAccessTarget
	}
	if err := scope.validate(); err != nil {
		return req, pool.Errorf("bad_request", "%v", err)
	}
	err = e.updateAccess(ctx, org, cur, t, actor, nil, func(c *hire, m corehost.AccessMember, _ map[string]corehost.AccessMember) error {
		if !mayEdit(sdk.WebCaller{UserID: actor, Owner: m.Owner}, *c) || (since != "" && since != m.Since) {
			return errAccessForbidden
		}
		if turn != "" {
			j := c.turnJob()
			if j == nil || j.ID != turn || j.App != nil || j.Requester != actor || j.MemberSince != since || !c.has(requestMachineAccess) {
				return errAccessForbidden
			}
		}
		p := c.MachineAccess[t.Name]
		if old := p.Request; visibleRequest(t, p, actor, true) && old.Status == "pending" && time.Now().Before(old.Expires) &&
			old.Requester == actor && old.RequesterSince == m.Since && old.Scope.Read == scope.Read && old.Scope.Start == scope.Start &&
			old.Scope.Args == scope.Args && old.Scope.AllFolders == scope.AllFolders && slices.Equal(old.Scope.Folders, scope.Folders) {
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

func (e *Ext) webRequestMachineAccess(w http.ResponseWriter, r *http.Request, viewer sdk.WebCaller) {
	c, ok := e.guardedAccessHire(w, r, viewer)
	if !ok || !webMine(w, viewer, c) {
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
	if err == nil && !visibleRequest(t, p, viewer.UserID, mayEdit(viewer, c)) {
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
			maker := people[req.Requester]
			if maker.Since != req.RequesterSince || !mayEdit(sdk.WebCaller{UserID: req.Requester, Owner: maker.Owner}, *cur) {
				return errAccessDecided
			}
			req.Status = "approved"
			p.Generation, p.Grant, p.Owner, p.OwnerSince = req.ID, &req.Scope, t.Owner, t.OwnerSince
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
	t, err := e.accessTarget(viewer.Org, r.PathValue("machine"), false)
	if err == nil {
		err = e.updateAccess(r.Context(), viewer.Org, c, t, viewer.UserID, nil, func(cur *hire, m corehost.AccessMember, _ map[string]corehost.AccessMember) error {
			if viewer.UserID != t.Owner && !mayEdit(sdk.WebCaller{UserID: viewer.UserID, Owner: m.Owner}, *cur) {
				return errAccessForbidden
			}
			cur.MachineAccess[t.Name] = machineAccessPolicy{Target: t.ID, Generation: newID()}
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

func (e *Ext) toolMachineAccess(ctx context.Context, org string, c hire, in tool) (string, error) {
	j := c.turnJob()
	if j == nil || j.App != nil || j.ID != in.Turn || j.MemberSince == "" || j.Requester == "" {
		return "", errors.New("a signed-in person's current message is required to request access; use the hire's Settings in the console")
	}
	var input machineAccessInput
	if err := json.Unmarshal(in.Args, &input); err != nil {
		return "", err
	}
	// With no explicit target, return candidates to ask about, never select one (even if there's only one).
	if input.Machine == "" {
		_, since, ok, err := e.host.Member(org, j.Requester)
		if err != nil || !ok || since != j.MemberSince {
			return "", errAccessForbidden
		}
		targets, err := e.host.MachineAccessTargets(org)
		if err != nil {
			return "", err
		}
		var names []string
		for _, t := range targets {
			if t.Owner == j.Requester {
				names = append(names, t.Name)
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
	req, err := e.stageMachineAccess(ctx, org, c, t, j.Requester, j.MemberSince, j.ID, input.Scope)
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
