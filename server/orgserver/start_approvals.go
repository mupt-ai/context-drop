package orgserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/client/agents"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/server/db"
)

// A hire works for whoever sent the message it is on: the server binds that person to the turn
// when the message arrives (pool.Origin.Requester), from how they signed in or linked their account, never
// from what the message says. A personal hire defaults to its own person when no requester is
// bound to the turn. It starts an agent on a machine at once only for the person who owns the machine. For
// anyone else, or for nobody the server knows, the machine's owner approves that one start first, in the
// console, as an org's owner approves a machine's change (approvals.go). A machine nobody owns, in an org
// without sign-in, has nobody to ask, and starts agents as it always did.
//
// The first start_agent asks, and answers at once with the link to pass on. When the owner approves on
// /approve, the server claims that approval, executes the start automatically, and messages the requesting
// hire with the outcome (or tells it if the owner turned it down).

// startDetail is a start that waits on a machine owner, as they see it before deciding.
type startDetail struct {
	// Requester names the person the start is for, "" when the server knows of nobody.
	Requester string               `json:"requester,omitempty"`
	Harness   string               `json:"harness"`
	Name      string               `json:"name"`
	Cwd       string               `json:"cwd,omitempty"`
	Session   string               `json:"session,omitempty"`
	Worktree  *agents.WorktreeSpec `json:"worktree,omitempty"`
	Launcher  string               `json:"launcher,omitempty"`
	Words     []string             `json:"words,omitempty"`
	Prompt    string               `json:"prompt"`
}

// pendingStartRun holds what the server needs to execute a pending start automatically once the owner
// approves it on /approve, and to deliver the outcome back to the requesting hire. It is stored
// inside approvals.detail alongside startDetail and never returned by Store.Approval.
type pendingStartRun struct {
	CallerName string            `json:"caller_name,omitempty"`
	UserID     string            `json:"user_id,omitempty"`
	For        string            `json:"for,omitempty"`
	ReplyTo    string            `json:"reply_to,omitempty"`
	ByName     bool              `json:"by_name,omitempty"`
	Requester  string            `json:"requester_id,omitempty"`
	Request    pool.StartRequest `json:"request"`
	Grant      string            `json:"machine_access_generation,omitempty"`
}

// storedStart is what approvals.detail stores for an agents.start request.
type storedStart struct {
	startDetail
	Run pendingStartRun `json:"run"`
}

// startBinding is what one approval is for: whose start it is, and all of what it starts.
func startBinding(requester string, req pool.StartRequest) string {
	raw, _ := json.Marshal(struct {
		Requester string
		Request   pool.StartRequest
	}{requester, req})
	return hash(string(raw))
}

// startDecision is where a request to start stands.
type startDecision int

const (
	startUnasked startDecision = iota
	startWaiting
	startApproved
	startClaimed
	startDenied
)

// startClaimedPrefix marks an approvals.approved_by value that /approve claimed to execute automatically,
// encoded as "claimed:<userID>", until the start completes or its execution-bounded TTL expires.
const startClaimedPrefix = "claimed:"

// startExecTimeout bounds both the execution context of an auto-started agent and its claimed row's TTL.
func startExecTimeout(req pool.StartRequest) time.Duration {
	return min(approvalTTL, pool.StartWaitFor(req.AppearWithin())+30*time.Second)
}

// startRequest finds where the live requests a hire made for a start stand. There may be more
// than one, such as two calls that asked at once: an approval of any of them, by someone who still owns the
// machine, is the answer, then a claimed auto-start, then a refusal of any; one approved by someone who no
// longer owns it is no answer. row names the approval to spend (its code_hash), and who is who approved it,
// claimed it, or turned it down.
func (s *Store) startRequest(org, asker string, c change) (d startDecision, row, who string, err error) {
	rows, err := s.db.Query(`SELECT a.code_hash, a.approved_by, a.denied_by,
			(SELECT count(*) FROM machine_owners o WHERE o.org = a.org AND o.machine = a.subject AND o.user_id = a.approved_by)
		FROM approvals a WHERE a.org = ? AND a.machine = ? AND a.action = ? AND a.subject = ? AND a.binding = ? AND a.expires > ?
		ORDER BY a.created DESC`, org, asker, c.action, c.subject, c.binding, time.Now().UnixMilli())
	if err != nil {
		return startUnasked, "", "", err
	}
	defer rows.Close()
	d = startUnasked
	var claimedCode, claimedUser string
	for rows.Next() {
		var code, by, denier string
		var owns int
		if err := rows.Scan(&code, &by, &denier, &owns); err != nil {
			return startUnasked, "", "", err
		}
		switch {
		case denier == "" && by != "" && owns > 0:
			return startApproved, code, by, nil
		case denier == "" && strings.HasPrefix(by, startClaimedPrefix) && claimedCode == "":
			if uid := strings.TrimPrefix(by, startClaimedPrefix); uid != "" {
				claimedCode, claimedUser = code, uid
			}
		case denier != "" && d != startDenied:
			d, who = startDenied, denier
		case denier == "" && by == "" && d == startUnasked:
			d = startWaiting
		}
	}
	if err := rows.Err(); err != nil {
		return startUnasked, "", "", err
	}
	if claimedCode != "" {
		return startClaimed, claimedCode, claimedUser, nil
	}
	return d, "", who, nil
}

// openStart asks a machine's owner to approve a start, storing run so approving on /approve can execute
// it automatically and notify the requesting hire.
func (s *Store) openStart(org, asker string, c change, detail startDetail, run pendingStartRun) (string, error) {
	raw, err := json.Marshal(storedStart{startDetail: detail, Run: run})
	if err != nil {
		return "", err
	}
	code := deviceCode()
	return code, s.insertStart(s.db, org, asker, c, hash(plainCode(code)), "", string(raw))
}

// execer is the database, or a transaction on it.
type execer interface {
	Exec(q string, args ...any) (sql.Result, error)
}

func (s *Store) insertStart(on execer, org, asker string, c change, codeHash, approvedBy, detail string) error {
	_, err := on.Exec(`INSERT INTO approvals (code_hash, poll_hash, org, machine, action, subject, binding, ip, created, expires, detail, approved_by)
		VALUES (?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?)`,
		codeHash, hash("cda_"+secret()), org, asker, c.action, c.subject, c.binding, time.Now().UnixMilli(), time.Now().Add(approvalTTL).UnixMilli(), detail, approvedBy)
	return err
}

// claimStart approves an agents.start request on behalf of the machine's owner. It atomically marks every
// pending row for the same start as claimed (bounded to the start execution timeout) and returns the run so
// the server can execute it once immediately.
func (s *Store) claimStart(code, userID string) (run pendingStartRun, ch change, err error) {
	now := time.Now().UnixMilli()
	codeHash := hash(plainCode(code))
	err = s.db.InTx(context.Background(), func(tx *db.Tx) error {
		var org, asker, subject, binding, detail string
		err := tx.QueryRow(`SELECT a.org, a.machine, a.subject, a.binding, a.detail FROM approvals a
			WHERE a.code_hash = ? AND a.action = ? AND a.approved_by = '' AND a.denied_by = '' AND a.expires > ?
			AND EXISTS (SELECT 1 FROM machine_owners o WHERE o.org = a.org AND o.machine = a.subject AND o.user_id = ?)`,
			codeHash, actAgentStart, now, userID).Scan(&org, &asker, &subject, &binding, &detail)
		if db.NoRows(err) {
			return errApprovalGone
		}
		if err != nil {
			return err
		}
		var stored storedStart
		if err := json.Unmarshal([]byte(detail), &stored); err != nil {
			return err
		}
		claimTTL := startExecTimeout(stored.Run.Request)
		res, err := tx.Exec(`UPDATE approvals SET approved_by = ?, detail = '', expires = ?
			WHERE org = ? AND machine = ? AND action = ? AND subject = ? AND binding = ? AND approved_by = '' AND denied_by = ''
			AND EXISTS (SELECT 1 FROM approvals a WHERE a.code_hash = ? AND a.org = ? AND a.action = ? AND a.approved_by = '' AND a.denied_by = '' AND a.expires > ?
				AND EXISTS (SELECT 1 FROM machine_owners o WHERE o.org = a.org AND o.machine = a.subject AND o.user_id = ?))
			AND NOT EXISTS (SELECT 1 FROM approvals b WHERE b.org = ? AND b.machine = ? AND b.action = ? AND b.subject = ? AND b.binding = ? AND b.denied_by = '' AND b.expires > ?
				AND (b.approved_by LIKE ? OR EXISTS (SELECT 1 FROM machine_owners mo WHERE mo.org = b.org AND mo.machine = b.subject AND mo.user_id = b.approved_by)))`,
			startClaimedPrefix+userID, time.Now().Add(claimTTL).UnixMilli(),
			org, asker, actAgentStart, subject, binding,
			codeHash, org, actAgentStart, now, userID,
			org, asker, actAgentStart, subject, binding, now, startClaimedPrefix+"%")
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return errApprovalGone
		}
		run = stored.Run
		ch = change{action: actAgentStart, subject: subject, binding: binding}
		return nil
	})
	return run, ch, err
}

// takeStart spends an approved start, once, and only while whoever approved it (row) still owns the machine.
// Every request for the same start goes with it, approved or not, so one decision starts one agent however
// many links went out for it.
func (s *Store) takeStart(org, asker string, c change, row string) error {
	return s.decide(`DELETE FROM approvals WHERE org = ? AND machine = ? AND action = ? AND subject = ? AND binding = ?
		AND EXISTS (SELECT 1 FROM approvals a WHERE a.code_hash = ? AND a.org = ? AND a.action = ? AND a.expires > ? AND a.denied_by = ''
			AND a.approved_by IN (SELECT user_id FROM machine_owners WHERE org = ? AND machine = ?))`,
		org, asker, c.action, c.subject, c.binding, row, org, actAgentStart, time.Now().UnixMilli(), org, c.subject)
}

// endClaimedStart forgets a claimed start once the server has carried it out, so the same start may be
// asked for again.
func (s *Store) endClaimedStart(on execer, org, asker string, c change) error {
	_, err := on.Exec(`DELETE FROM approvals WHERE org = ? AND machine = ? AND action = ? AND subject = ? AND binding = ? AND approved_by LIKE ?`,
		org, asker, c.action, c.subject, c.binding, startClaimedPrefix+"%")
	return err
}

// restoreStart gives back an approval takeStart or claimStart spent on a start that never began, for the
// same call made again.
func (s *Store) restoreStart(org, asker string, c change, approvedBy string) error {
	return s.db.InTx(context.Background(), func(tx *db.Tx) error {
		if err := s.endClaimedStart(tx, org, asker, c); err != nil {
			return err
		}
		return s.insertStart(tx, org, asker, c, hash("restored:"+secret()), approvedBy, "")
	})
}

// denyStart turns a start down, and returns it, so the server can tell the hire that asked. The request
// stays until it expires, so the same start asked for again is refused.
func (s *Store) denyStart(code, userID string) (run pendingStartRun, err error) {
	now := time.Now().UnixMilli()
	codeHash := hash(plainCode(code))
	err = s.db.InTx(context.Background(), func(tx *db.Tx) error {
		var detail string
		err := tx.QueryRow(`SELECT a.detail FROM approvals a
			WHERE a.code_hash = ? AND a.action = ? AND a.approved_by = '' AND a.denied_by = '' AND a.expires > ?
			AND EXISTS (SELECT 1 FROM machine_owners o WHERE o.org = a.org AND o.machine = a.subject AND o.user_id = ?)`,
			codeHash, actAgentStart, now, userID).Scan(&detail)
		if db.NoRows(err) {
			return errApprovalGone
		}
		if err != nil {
			return err
		}
		res, err := tx.Exec(`UPDATE approvals SET denied_by = ?
			WHERE code_hash = ? AND action = ? AND approved_by = '' AND denied_by = '' AND expires > ?
			AND EXISTS (SELECT 1 FROM machine_owners o WHERE o.org = approvals.org AND o.machine = approvals.subject AND o.user_id = ?)`,
			userID, codeHash, actAgentStart, now, userID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return errApprovalGone
		}
		var stored storedStart
		err = json.Unmarshal([]byte(detail), &stored)
		run = stored.Run
		return err
	})
	return run, err
}

// machineOwners are the names of the people who added a machine.
func (s *Store) machineOwners(org, machine string) ([]string, error) {
	rows, err := s.db.Query(`SELECT user_id FROM machine_owners WHERE org = ? AND machine = ? ORDER BY user_id`, org, machine)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	names := []string{}
	for _, id := range ids {
		names = append(names, s.nameOf(id))
	}
	return names, nil
}

// startApproval returns a nil error when a hire may start the agent req asks for now: the
// machine is the requester's, or nobody's, or its owner approved this start, which is then spent; restore
// gives a spent approval back, for a start that never began. Otherwise it returns what to tell the agent,
// having asked the owner if nobody had yet.
func (s *Server) startApproval(c Caller, req pool.StartRequest, generation string) (restore func(), err error) {
	restore = func() {}
	asker, requester := c.hire(), c.requester()
	owner := s.store.Owner(c.Org, req.Machine)
	if owner == "" || requester != "" && s.store.Owns(c.Org, requester, req.Machine) {
		return restore, nil
	}
	ownerName := s.store.nameOf(owner)
	whose := "nobody Context Drop knows asked for it"
	if requester != "" {
		whose = s.store.nameOf(requester) + " asked for it"
	}
	binding := startBinding(requester, req)
	if generation != "" {
		binding = hash(binding + "\n" + generation)
	}
	ch := change{action: actAgentStart, subject: req.Machine, binding: binding}
	d, row, who, err := s.store.startRequest(c.Org, asker, ch)
	if err != nil {
		return restore, err
	}
	switch d {
	case startApproved:
		err := s.store.takeStart(c.Org, asker, ch, row)
		if errors.Is(err, errApprovalGone) {
			// Another call just like this one spent it first, and started the agent.
			return restore, fmt.Errorf("nothing started: %s's approval for this start was already used. Call start_agent again to ask for another", ownerName)
		}
		if err != nil {
			return restore, err
		}
		return func() {
			if err := s.store.restoreStart(c.Org, asker, ch, who); err != nil {
				s.log.Warn("start approval not given back", "org", c.Org, "machine", req.Machine, "err", err)
			}
		}, nil
	case startClaimed:
		return restore, fmt.Errorf("%s already approved this start on %s and the server is starting it automatically; wait for the follow-up message with the result instead of calling start_agent again (if no result arrives within a few minutes, try again)",
			s.store.nameOf(who), req.Machine)
	case startDenied:
		return restore, fmt.Errorf("%s turned down starting this agent on %s, so nothing started. Tell whoever asked; start it on a machine of theirs instead, if one fits",
			s.store.nameOf(who), req.Machine)
	case startWaiting:
		return restore, fmt.Errorf("nothing started yet: %s has not decided on starting this agent on %s. Once they do, you will receive a message with the result; do not call start_agent again until then", ownerName, req.Machine)
	}
	if !s.devices.allow("approval:"+c.Org+"/"+asker, approvalStarts) {
		return restore, fmt.Errorf("you have asked for too many approvals this hour; try again later. Nothing started")
	}
	detail := startDetail{Harness: req.Kind, Name: req.Name, Cwd: req.Dir, Session: req.Session, Worktree: req.Worktree, Launcher: req.Launcher,
		Words: append(append([]string{}, req.LauncherArgs...), req.Args...), Prompt: req.Prompt}
	if requester != "" {
		detail.Requester = s.store.nameOf(requester)
	}
	run := pendingStartRun{
		CallerName: c.Name,
		UserID:     c.UserID,
		For:        c.For,
		ReplyTo:    c.ReplyTo,
		ByName:     c.ByName,
		Requester:  requester,
		Request:    req,
		Grant:      generation,
	}
	code, err := s.store.openStart(c.Org, asker, ch, detail, run)
	if err != nil {
		return restore, err
	}
	return restore, fmt.Errorf("nothing started yet: %s is %s's machine and %s, so %s approves this start first. Send %s this link to approve it or turn it down: %s (code %s), and tell whoever asked that it waits on %s. "+
		"Once %s approves it, the agent starts automatically and you will receive a message with the result (or a message if %s turns it down) — do not call start_agent again unless starting it fails",
		req.Machine, ownerName, whose, ownerName, ownerName, s.consoleBase()+"/approve?code="+code, code, ownerName, ownerName, ownerName)
}

// acquireBG reserves a background task slot bound to the server's lifetime. It returns ok=false if the
// server is already shutting down, so callers can fail before mutating state. On ok=true, callers must
// either hand release to a goroutine or invoke it before returning.
func (s *Server) acquireBG() (base context.Context, release func(), ok bool) {
	s.mu.Lock()
	if s.bgStopping {
		s.mu.Unlock()
		return nil, nil, false
	}
	base = s.bgCtx
	if base == nil {
		base = context.Background()
	}
	s.bgWG.Add(1)
	s.mu.Unlock()
	var once sync.Once
	return base, func() { once.Do(s.bgWG.Done) }, true
}

// decideStart carries out what a machine's owner decided on a hire's start: approved, the server starts the
// agent in the background; either way the hire is told what came of it.
func (s *Server) decideStart(w http.ResponseWriter, r *http.Request, owner *User, req ApprovalRequest, code string, approve bool) {
	base, release, ok := s.acquireBG()
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "server is shutting down; try again in a moment")
		return
	}
	var finish func()
	defer func() {
		if finish == nil {
			release()
		}
	}()
	if approve {
		_, _, _, err := s.resolveAgent(req.Org, req.startReplyTo)
		if isNotFound(err) {
			writeError(w, http.StatusGone, "expired", "the hire that requested this start is no longer running")
			return
		}
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "unavailable", "could not reach the requesting hire right now; try approving again")
			return
		}
		run, ch, err := s.store.claimStart(code, owner.ID)
		if err != nil {
			approvalError(w, err)
			return
		}
		finish = func() { s.runApprovedStart(base, req.Org, req.Machine, owner, ch, run) }
	} else {
		run, err := s.store.denyStart(code, owner.ID)
		if err != nil {
			approvalError(w, err)
			return
		}
		finish = func() {
			s.notifyStartAgent(base, req.Org, run, owner.Name, fmt.Sprintf("%s turned down starting %s (%q) on %s, so nothing started. Tell whoever asked; start it on a machine of theirs instead, if one fits.",
				owner.Name, run.Request.Kind, run.Request.Name, run.Request.Machine))
		}
	}
	s.recordDecision(r, req, owner, approve)
	go func() {
		defer release()
		finish()
	}()
	w.WriteHeader(http.StatusNoContent)
}

func isNotFound(err error) bool {
	var perr *pool.Error
	return errors.As(err, &perr) && perr.Code == "not_found"
}

// runApprovedStart executes the start the machine's owner approved on /approve and delivers the outcome to
// the requesting hire as a message.
func (s *Server) runApprovedStart(base context.Context, org, asker string, owner *User, ch change, run pendingStartRun) {
	restored := false
	restore := func() {
		restored = true
		if err := s.store.restoreStart(org, asker, ch, owner.ID); err != nil {
			s.log.Warn("start approval not given back", "org", org, "machine", run.Request.Machine, "err", err)
		}
	}
	endClaim := func() {
		if err := s.store.endClaimedStart(s.store.db, org, asker, ch); err != nil {
			s.log.Warn("claimed start not forgotten", "org", org, "machine", run.Request.Machine, "err", err)
		}
	}
	approved := fmt.Sprintf("%s approved your start of %s (%q) on %s", owner.Name, run.Request.Kind, run.Request.Name, run.Request.Machine)
	if _, _, _, err := s.resolveAgent(org, run.ReplyTo); isNotFound(err) {
		endClaim()
		s.log.Warn("approved start skipped: requesting agent is gone", "org", org, "agent", run.ReplyTo, "err", err)
		return
	} else if err != nil {
		s.log.Warn("approved start deferred: requesting agent lookup failed", "org", org, "agent", run.ReplyTo, "err", err)
		restore()
		s.notifyStartAgent(base, org, run, owner.Name, fmt.Sprintf("%s, but starting it failed: %v. Your approval was kept; call start_agent again with the same arguments to retry.", approved, err))
		return
	}
	c := Caller{org, sdk.ToolCaller{Name: run.CallerName, UserID: run.UserID, For: run.For, ReplyTo: run.ReplyTo, Starts: true, ByName: run.ByName, Requester: run.Requester}}
	if c.UserID == "" {
		c.Machine = asker
	}
	ctx, cancel := context.WithTimeout(base, startExecTimeout(run.Request))
	defer cancel()
	// An approval consents to one request. It cannot restore a revoked
	// machine or start tool grant while the approval was waiting.
	given := func(machine string) bool {
		for _, ext := range s.Extensions {
			if grants, ok := ext.(interface {
				AllowsStart(org, id, machine string) bool
			}); ok {
				return grants.AllowsStart(org, run.ReplyTo, machine)
			}
		}
		return false
	}
	var text string
	err := s.mayStart(c, run.Request.Machine, given, s.hirePolicy(c, run.Request.Machine))
	if err != nil {
		restore()
	} else {
		text, err = s.finishStart(ctx, c, run.Request, run.Grant, restore)
	}
	if !restored {
		endClaim()
	}
	if err != nil {
		s.notifyStartAgent(base, org, run, owner.Name, fmt.Sprintf("%s, but starting it failed: %v", approved, err))
		return
	}
	s.notifyStartAgent(base, org, run, owner.Name, approved+".\n\n"+text)
}

// notifyStartAgent tells the hire that requested a start what came of it, keeping the original requester
// bound to the turn so approving one start does not escalate privileges.
func (s *Server) notifyStartAgent(base context.Context, org string, run pendingStartRun, from, text string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(base), 10*time.Second)
	defer cancel()
	_, machine, session, err := s.resolveAgent(org, run.ReplyTo)
	if err != nil {
		s.log.Warn("start approval notice not delivered", "org", org, "agent", run.ReplyTo, "err", err)
		return
	}
	msg := pool.LocalSend{ID: session, Text: text, From: from, Origin: &pool.Origin{Requester: run.Requester}}
	if _, perr := s.call(ctx, org, machine, "send", msg); perr != nil {
		s.log.Warn("start approval notice not delivered", "org", org, "agent", run.ReplyTo, "err", perr)
	}
}
