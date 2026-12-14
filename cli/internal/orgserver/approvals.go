package orgserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/pool"
)

// Once an org has an owner, its machines no longer change it on their own say. Connecting or
// disconnecting Slack or Linear, deploying a mod, and removing a machine that chose whose messages it
// takes each need an owner to approve them in the browser, as `cdrop join` needs a person to approve a
// machine: the command shows a short code and a link, the owner sees which machine asks for
// what and from where, and one approval lets that one change through. An org with no people in it, on
// a server without sign-in or started from a machine nobody has opened the console for, has nobody to
// ask, so its machines make these changes directly.

const (
	approvalTTL = 10 * time.Minute
	// approvalStarts caps the requests one machine can make an hour.
	approvalStarts = 60
)

const approvalSchema = `
CREATE TABLE IF NOT EXISTS approvals (
	code_hash TEXT PRIMARY KEY,
	poll_hash TEXT NOT NULL UNIQUE,
	org TEXT NOT NULL,
	machine TEXT NOT NULL,
	action TEXT NOT NULL,
	subject TEXT NOT NULL,
	binding TEXT NOT NULL,
	ip TEXT NOT NULL,
	created BIGINT NOT NULL,
	expires BIGINT NOT NULL,
	approved_by TEXT NOT NULL DEFAULT ''
)`

// The changes an owner approves. Extensions also ask approval with "<ext>.connect" and "<ext>.disconnect".
const (
	actModDeploy     = "mod.deploy"     // subject is the mod's name, binding a hash of its source
	actMachineRemove = "machine.remove" // subject is the machine
	// A persistent agent's, which its package names: persistent.Name and what is done to it.
	actAgentCreate = "agents.create"
	actAgentEdit   = "agents.edit"
	actAgentRemove = "agents.remove"
	actAgentKey    = "agents.key"
	// actAgentKeyTools gives an API key the persistent agent's tools, or takes them back: asked for as itself, so
	// an owner never approves it as a plain key.
	actAgentKeyTools = "agents.key.tools"
	// Adding or removing a remote extension for the org.
	actExtensionAdd    = "extension.add"
	actExtensionRemove = "extension.remove"
	// A persistent agent's start of an agent on a machine for someone other than its owner, which the
	// machine's owner approves, not the org's (see start_approvals.go): machine is the persistent agent's,
	// subject the machine it starts on, and binding a hash of the start and whose it is.
	actAgentStart = "agents.start"
)

// change is what a machine asks to do to its org. An approval is for one change: the same action on
// the same subject, and where the subject does not pin it down, the same binding.
type change struct{ action, subject, binding string }

// phrase says a change as the refusal an older CLI prints: "deploying the mod standup".
func (c change) phrase() string {
	switch c.action {
	case actModDeploy:
		return "deploying the mod " + c.subject
	case actMachineRemove:
		return "removing " + c.subject + ", which chose whose messages it takes,"
	case actAgentCreate:
		return "making a persistent agent"
	case actAgentEdit:
		return "changing a persistent agent"
	case actAgentRemove:
		return "removing a persistent agent"
	case actAgentKey:
		return "making or revoking a persistent agent's API key"
	case actAgentKeyTools:
		return "trusting a persistent agent's API key with the agent's tools, or taking that back,"
	case actExtensionAdd:
		return "adding extension " + c.subject
	case actExtensionRemove:
		return "removing extension " + c.subject
	case actAgentStart:
		return "starting an agent on " + c.subject
	}
	if ext, ok := strings.CutSuffix(c.action, ".connect"); ok && ext != "" {
		return "connecting " + ext
	}
	if ext, ok := strings.CutSuffix(c.action, ".disconnect"); ok && ext != "" {
		return "disconnecting " + ext
	}
	return "this change"
}

// errApprovalGone means a request for approval expired, was turned down, or was already used.
var errApprovalGone = errors.New("this request expired, was turned down, or was already used; run the command again")

// StartApproval opens a machine's request for an owner's approval, and returns the code an owner
// approves it by and the secret the machine waits and then acts with.
func (s *Store) StartApproval(org, machine string, c change, ip string) (code, poll string, err error) {
	code, poll = deviceCode(), "cda_"+secret()
	_, err = s.db.Exec(`INSERT INTO approvals (code_hash, poll_hash, org, machine, action, subject, binding, ip, created, expires) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		hash(plainCode(code)), hash(poll), org, machine, c.action, c.subject, c.binding, ip, time.Now().UnixMilli(), time.Now().Add(approvalTTL).UnixMilli())
	return code, poll, err
}

// ApprovalRequest is a machine's request, as the person deciding on it sees it.
type ApprovalRequest struct {
	Org     string `json:"org"`
	Machine string `json:"machine"`
	Action  string `json:"action"`
	Subject string `json:"subject,omitempty"`
	// IP is the address the request came from, and Requested when, in Unix milliseconds.
	IP        string `json:"ip,omitempty"`
	Requested int64  `json:"requested"`
	// Start is what a persistent agent asks to start, for an agents.start request.
	Start *startDetail `json:"start,omitempty"`
	// startReplyTo is the requesting persistent agent's full ID from stored execution metadata (not exposed via JSON).
	startReplyTo string
}

// Approval returns the request a code is for, while nobody has decided on it.
func (s *Store) Approval(code string) (req ApprovalRequest, err error) {
	var detail string
	err = s.db.QueryRow(`SELECT org, machine, action, subject, ip, created, detail FROM approvals WHERE code_hash = ? AND approved_by = '' AND denied_by = '' AND expires > ?`,
		hash(plainCode(code)), time.Now().UnixMilli()).Scan(&req.Org, &req.Machine, &req.Action, &req.Subject, &req.IP, &req.Requested, &detail)
	if db.NoRows(err) {
		return req, errApprovalGone
	}
	if err == nil && req.Action == actAgentStart && detail != "" {
		var stored storedStart
		if json.Unmarshal([]byte(detail), &stored) == nil {
			d := stored.startDetail
			req.Start = &d
			if stored.Run != nil {
				req.startReplyTo = stored.Run.ReplyTo
			}
		}
	}
	return req, err
}

// Approve lets the change a code is for through, on an owner's say. The machine gets a fresh ten
// minutes to act on it.
func (s *Store) Approve(code, userID string) error {
	return s.decide(`UPDATE approvals SET approved_by = ?, expires = ? WHERE code_hash = ? AND approved_by = '' AND denied_by = '' AND expires > ?`,
		userID, time.Now().Add(approvalTTL).UnixMilli(), hash(plainCode(code)), time.Now().UnixMilli())
}

// DenyApproval turns a request down.
func (s *Store) DenyApproval(code string) error {
	return s.decide(`DELETE FROM approvals WHERE code_hash = ? AND approved_by = '' AND expires > ?`, hash(plainCode(code)), time.Now().UnixMilli())
}

func (s *Store) decide(q string, args ...any) error {
	res, err := s.db.Exec(q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errApprovalGone
	}
	return nil
}

// Approved reports whether the request a machine waits on has been approved yet.
func (s *Store) Approved(poll, org, machine string) (bool, error) {
	var by string
	err := s.db.QueryRow(`SELECT approved_by FROM approvals WHERE poll_hash = ? AND org = ? AND machine = ? AND denied_by = '' AND expires > ?`,
		hash(poll), org, machine, time.Now().UnixMilli()).Scan(&by)
	if db.NoRows(err) {
		return false, errApprovalGone
	}
	return by != "", err
}

// TakeApproval spends an approval for the change it was given for, and no other: once, and only while
// whoever gave it is still an owner.
func (s *Store) TakeApproval(poll, org, machine string, c change) error {
	return s.decide(`DELETE FROM approvals WHERE poll_hash = ? AND org = ? AND machine = ? AND action = ? AND subject = ? AND binding = ?
		AND expires > ? AND approved_by IN (SELECT user_id FROM org_members WHERE org = ? AND role = ?)`,
		hash(poll), org, machine, c.action, c.subject, c.binding, time.Now().UnixMilli(), org, roleOwner)
}

// approved reports whether a machine may make a change to its org now, and answers the request when
// it may not. In an org with an owner, the machine's CLI asks for approval (pool.ApprovalAsk), waits
// for an owner, and sends the request again with the approval it got.
func (s *Server) approved(w http.ResponseWriter, r *http.Request, org, machine string, c change) bool {
	return s.approveChange(w, r, org, machine, c, "")
}

func (s *Server) approveChange(w http.ResponseWriter, r *http.Request, org, machine string, c change, ownerCap string) bool {
	owned, err := s.store.HasOwner(org)
	if err != nil { // not knowing is no reason to let the change through
		storeError(w, err)
		return false
	}
	if !owned {
		if ownerCap != "" {
			writeError(w, http.StatusForbidden, "forbidden", "claim ownership of this org before deploying a "+ownerCap+" Mod")
			return false
		}
		return true
	}
	needs := c.phrase() + " needs approval from an owner of " + org
	switch tok := r.Header.Get(pool.ApprovalHeader); tok {
	case "":
		writeError(w, http.StatusForbidden, "approval_required", needs+"; update cdrop (`cdrop update`), which asks for it")
	case pool.ApprovalAsk:
		if !s.devices.allow("approval:"+org+"/"+machine, approvalStarts) {
			writeError(w, http.StatusTooManyRequests, "rate_limited", "too many requests for approval from this machine; try again in an hour")
			return false
		}
		code, poll, err := s.store.StartApproval(org, machine, c, s.client(r))
		if err != nil {
			storeError(w, err)
			return false
		}
		writeJSON(w, http.StatusForbidden, map[string]*pool.Error{"error": {Code: "approval_required", Message: needs,
			Approval: &pool.Approval{Code: code, URL: s.consoleOrigin(r) + "/approve?code=" + code, Poll: poll}}})
	default:
		if err := s.store.TakeApproval(tok, org, machine, c); err != nil {
			approvalError(w, err)
			return false
		}
		return true
	}
	return false
}

func approvalError(w http.ResponseWriter, err error) {
	if errors.Is(err, errApprovalGone) {
		writeError(w, http.StatusGone, "expired", err.Error())
		return
	}
	storeError(w, err)
}

func (s *Server) registerApprovals(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/{org}/approvals/poll", s.authed(s.handleApprovalPoll))
	mux.HandleFunc("GET /approve", s.console(s.webFile("web/index.html", "text/html; charset=utf-8")))
	mux.HandleFunc("GET /api/approval", s.webAPI(person, s.handleWebApproval))
	mux.HandleFunc("POST /api/approval", s.webAPI(person, s.handleWebApprovalDecide))
}

// handleApprovalPoll tells a waiting machine whether an owner has approved its request yet.
func (s *Server) handleApprovalPoll(w http.ResponseWriter, r *http.Request, c caller) {
	if !machinesOnly(w, c) {
		return
	}
	var in struct {
		Poll string `json:"poll"`
	}
	if !decode(w, r, &in) {
		return
	}
	ok, err := s.store.Approved(in.Poll, c.org, c.machine)
	if err != nil {
		approvalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"approved": ok})
}

// webApproval is a request for approval, as the page that decides on it shows it.
type webApproval struct {
	ApprovalRequest
	// OtherNetwork is set when the request came from another address than the person looking at it.
	OtherNetwork bool `json:"other_network"`
	// Role is the role of the person looking in the request's org, and Owners who can approve it: the org's
	// owners, or for an agents.start request the machine's. CanDecide is whether the person looking can.
	Role      string   `json:"role"`
	Owners    []string `json:"owners"`
	CanDecide bool     `json:"can_decide"`
}

// decides reports whether a person, of a role in the request's org, decides on it: an owner of the org
// does, except on a persistent agent's start, which is the machine's owner's to decide.
func (s *Server) decides(req ApprovalRequest, userID, role string) bool {
	if req.Action == actAgentStart {
		return s.store.Owns(req.Org, userID, req.Subject)
	}
	return role == roleOwner
}

// approvers are the names of the people who decide on a request.
func (s *Server) approvers(req ApprovalRequest) ([]string, error) {
	if req.Action != actAgentStart {
		return s.store.Owners(req.Org)
	}
	return s.store.machineOwners(req.Org, req.Subject)
}

// approvalFor finds the request a code is for, for a person in its org. Anyone else hears what they
// would for a code that never existed.
func (s *Server) approvalFor(w http.ResponseWriter, c webCaller, code string) (req ApprovalRequest, role string, ok bool) {
	if !s.looked(w, c) {
		return req, "", false
	}
	req, err := s.store.Approval(code)
	if err == nil {
		if role = s.store.Role(req.Org, c.user.ID); role == "" {
			err = errApprovalGone
		}
	}
	if err != nil {
		approvalError(w, err)
		return req, "", false
	}
	return req, role, true
}

// handleWebApproval shows a person in the org what a machine asks to do, and who can approve it.
func (s *Server) handleWebApproval(w http.ResponseWriter, r *http.Request, c webCaller) {
	req, role, ok := s.approvalFor(w, c, r.URL.Query().Get("code"))
	if !ok {
		return
	}
	owners, err := s.approvers(req)
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, webApproval{ApprovalRequest: req, OtherNetwork: req.IP != "" && req.IP != s.client(r), Role: role, Owners: owners,
		CanDecide: s.decides(req, c.user.ID, role)})
}

// handleWebApprovalDecide approves a machine's request, or turns it down; only an owner may.
func (s *Server) handleWebApprovalDecide(w http.ResponseWriter, r *http.Request, c webCaller) {
	var in struct {
		Code    string `json:"code"`
		Approve bool   `json:"approve"`
	}
	if !decode(w, r, &in) {
		return
	}
	req, role, ok := s.approvalFor(w, c, in.Code)
	if !ok {
		return
	}
	if !s.decides(req, c.user.ID, role) {
		who := "an owner of " + req.Org
		if req.Action == actAgentStart {
			who = "the owner of " + req.Subject
		}
		writeError(w, http.StatusForbidden, "forbidden", "only "+who+" decides on this")
		return
	}
	var (
		event     = evChangeDenied
		startRun  *pendingStartRun
		startCh   change
		bgBase    context.Context
		bgRelease func()
		err       error
	)
	defer func() {
		if bgRelease != nil {
			bgRelease()
		}
	}()
	switch {
	case req.Action == actAgentStart && in.Approve:
		var ok bool
		bgBase, bgRelease, ok = s.acquireBG()
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "unavailable", "server is shutting down; try approving again in a moment")
			return
		}
		if req.startReplyTo != "" {
			if _, _, _, err := s.resolveAgent(req.Org, req.startReplyTo); err != nil {
				var perr *pool.Error
				if errors.As(err, &perr) && perr.Code == "not_found" {
					writeError(w, http.StatusGone, "expired", "the persistent agent that requested this start is no longer running")
					return
				}
				writeError(w, http.StatusServiceUnavailable, "unavailable", "could not reach the requesting persistent agent right now; try approving again")
				return
			}
		}
		event = evChangeApproved
		startRun, startCh, err = s.store.claimStart(in.Code, c.user.ID)
	case req.Action == actAgentStart:
		var ok bool
		bgBase, bgRelease, ok = s.acquireBG()
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "unavailable", "server is shutting down; try again in a moment")
			return
		}
		// The persistent agent waiting on it is told it was turned down, rather than finding it gone.
		startRun, err = s.store.denyStartRun(in.Code, c.user.ID)
	case in.Approve:
		event = evChangeApproved
		err = s.store.Approve(in.Code, c.user.ID)
	default:
		err = s.store.DenyApproval(in.Code)
	}
	if err != nil {
		approvalError(w, err)
		return
	}
	s.log.Info(event, "org", req.Org, "machine", req.Machine, "action", req.Action, "subject", req.Subject, "user", c.user.ID)
	detail := req.Action
	if req.Subject != "" {
		detail += " " + req.Subject
	}
	s.record(r, req.Org, Event{Event: event, Actor: c.user.Name, Target: req.Machine, Detail: detail})
	if startRun != nil {
		rel := bgRelease
		bgRelease = nil
		if in.Approve {
			s.launchApprovedStart(bgBase, rel, req.Org, req.Machine, c.user.ID, c.user.Name, startCh, startRun)
		} else {
			s.launchStartDenied(bgBase, rel, req.Org, c.user.Name, startRun)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
