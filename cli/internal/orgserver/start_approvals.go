package orgserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/pool"
)

// A persistent agent works for whoever sent the message it is on: the server binds that person to the turn
// when the message arrives (pool.Origin.Requester), from how they signed in or linked their account, never
// from what the message says. A personal persistent agent defaults to its own person when no requester is
// bound to the turn. It starts an agent on a machine at once only for the person who owns the machine. For
// anyone else, or for nobody the server knows, the machine's owner approves that one start first, in the
// console, as an org's owner approves a machine's change (approvals.go). A machine nobody owns, in an org
// without sign-in, has nobody to ask, and starts agents as it always did.
//
// The first start_agent asks, and answers at once with the link to pass on. When the owner approves on
// /approve, the server claims that approval, executes the start automatically, and messages the requesting
// persistent agent with the outcome (or tells it if the owner turned it down). Legacy requests without
// stored execution data, or approvals made outside the web endpoint, can still be completed by calling
// start_agent again with the same arguments.

// startApprovalWait is how long start_agent waits on an owner who has been asked and not yet answered. A
// start takes up to pool.StartWait after it, and both fit in the server's ToolWait.
const startApprovalWait = 2 * time.Minute

// startApprovalPoll is how often it looks for the owner's answer meanwhile.
const startApprovalPoll = 500 * time.Millisecond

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
// approves it on /approve, and to deliver the outcome back to the requesting persistent agent. It is stored
// inside approvals.detail alongside startDetail and never returned by Store.Approval.
type pendingStartRun struct {
	CallerName string            `json:"caller_name,omitempty"`
	UserID     string            `json:"user_id,omitempty"`
	For        string            `json:"for,omitempty"`
	ReplyTo    string            `json:"reply_to,omitempty"`
	ByName     bool              `json:"by_name,omitempty"`
	Requester  string            `json:"requester_id,omitempty"`
	Request    pool.StartRequest `json:"request"`
}

// storedStart is what approvals.detail stores for an agents.start request.
type storedStart struct {
	startDetail
	Run *pendingStartRun `json:"run,omitempty"`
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
// encoded as "claimed:<serverID>:<userID>". Concurrent approvals return 410 Gone, waiting start_agent calls
// see startClaimed while the claiming server is alive, and claims left by a crashed server stop blocking
// retries once that server's heartbeat expires.
const startClaimedPrefix = "claimed:"

// startClaimedGrace is how long a claimed row remains visible after auto-start finishes so any polling
// start_agent call (polling every startApprovalPoll) observes startClaimed rather than expiry, while still
// letting the same start be requested again shortly afterward.
const startClaimedGrace = 5 * time.Second

func (s *Store) serverLive(serverID string) bool {
	if serverID == "" {
		return false
	}
	var seen int64
	if err := s.db.QueryRow(`SELECT seen FROM servers WHERE id = ?`, serverID).Scan(&seen); err != nil {
		return false
	}
	return time.Since(time.UnixMilli(seen)) <= serverTTL
}

// startRequest finds where the live requests a persistent agent made for a start stand. There may be more
// than one, such as two calls that asked at once: an approval of any of them, by someone who still owns the
// machine, is the answer, then a claimed auto-start on a live server, then a refusal of any; one approved
// by someone who no longer owns it is no answer. row names the approval to spend (its code_hash), and who
// is who approved it, claimed it, or turned it down.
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
	type claimedRow struct{ code, srv, uid string }
	var claimed []claimedRow
	for rows.Next() {
		var code, by, denier string
		var owns int
		if err := rows.Scan(&code, &by, &denier, &owns); err != nil {
			return startUnasked, "", "", err
		}
		switch {
		case denier == "" && by != "" && owns > 0:
			return startApproved, code, by, nil
		case denier == "" && strings.HasPrefix(by, startClaimedPrefix):
			if srv, uid, ok := strings.Cut(strings.TrimPrefix(by, startClaimedPrefix), ":"); ok && srv != "" && uid != "" {
				claimed = append(claimed, claimedRow{code, srv, uid})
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
	rows.Close()
	for _, cl := range claimed {
		if s.serverLive(cl.srv) {
			return startClaimed, cl.code, cl.uid, nil
		}
	}
	return d, "", who, nil
}

// openStart asks a machine's owner to approve a start, and returns the code they approve it by.
func (s *Store) openStart(org, asker string, c change, detail startDetail) (string, error) {
	return s.openStartRun(org, asker, c, detail, nil)
}

// openStartRun asks a machine's owner to approve a start, storing run so approving on /approve can execute
// it automatically and notify the requesting persistent agent.
func (s *Store) openStartRun(org, asker string, c change, detail startDetail, run *pendingStartRun) (string, error) {
	raw, err := json.Marshal(storedStart{startDetail: detail, Run: run})
	if err != nil {
		return "", err
	}
	code := deviceCode()
	return code, s.insertStart(org, asker, c, hash(plainCode(code)), "", string(raw))
}

func (s *Store) insertStart(org, asker string, c change, codeHash, approvedBy, detail string) error {
	_, err := s.db.Exec(`INSERT INTO approvals (code_hash, poll_hash, org, machine, action, subject, binding, ip, created, expires, detail, approved_by)
		VALUES (?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?)`,
		codeHash, hash("cda_"+secret()), org, asker, c.action, c.subject, c.binding, time.Now().UnixMilli(), time.Now().Add(approvalTTL).UnixMilli(), detail, approvedBy)
	return err
}

// claimStart approves an agents.start request on behalf of the machine's owner. When the request carries
// stored execution data (Run), claimStart atomically marks every pending row for the same start as claimed
// by serverID (bounded to the start execution timeout) and returns the run so the server can execute it
// once immediately. Legacy rows without Run are marked approved for the agent's next start_agent call.
func (s *Store) claimStart(code, userID, serverID string) (run *pendingStartRun, ch change, err error) {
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
		if detail != "" {
			_ = json.Unmarshal([]byte(detail), &stored)
		}
		if stored.Run == nil {
			res, err := tx.Exec(`UPDATE approvals SET approved_by = ?, expires = ?
				WHERE code_hash = ? AND action = ? AND approved_by = '' AND denied_by = '' AND expires > ?
				AND EXISTS (SELECT 1 FROM machine_owners o WHERE o.org = approvals.org AND o.machine = approvals.subject AND o.user_id = ?)`,
				userID, time.Now().Add(approvalTTL).UnixMilli(), codeHash, actAgentStart, now, userID)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return errApprovalGone
			}
			return nil
		}
		// Drop stale claims left by dead servers so a re-requested approval can proceed cleanly.
		claimedRows, err := tx.Query(`SELECT code_hash, approved_by FROM approvals
			WHERE org = ? AND machine = ? AND action = ? AND subject = ? AND binding = ? AND approved_by LIKE ? AND denied_by = '' AND expires > ?`,
			org, asker, actAgentStart, subject, binding, startClaimedPrefix+"%", now)
		if err != nil {
			return err
		}
		type claimedEntry struct{ codeHash, srv string }
		var claimedList []claimedEntry
		for claimedRows.Next() {
			var h, by string
			if err := claimedRows.Scan(&h, &by); err != nil {
				claimedRows.Close()
				return err
			}
			srv, _, _ := strings.Cut(strings.TrimPrefix(by, startClaimedPrefix), ":")
			claimedList = append(claimedList, claimedEntry{h, srv})
		}
		if err := claimedRows.Err(); err != nil {
			claimedRows.Close()
			return err
		}
		claimedRows.Close()
		cutoff := time.Now().Add(-serverTTL).UnixMilli()
		for _, cl := range claimedList {
			if cl.srv != "" {
				var seen int64
				if err := tx.QueryRow(`SELECT seen FROM servers WHERE id = ?`, cl.srv).Scan(&seen); err == nil && seen >= cutoff {
					continue
				}
			}
			if _, err := tx.Exec(`DELETE FROM approvals WHERE code_hash = ? AND approved_by LIKE ?`, cl.codeHash, startClaimedPrefix+"%"); err != nil {
				return err
			}
		}
		claimTTL := min(approvalTTL, pool.StartWaitFor(stored.Run.Request.AppearWithin())+30*time.Second)
		res, err := tx.Exec(`UPDATE approvals SET approved_by = ?, detail = '', expires = ?
			WHERE org = ? AND machine = ? AND action = ? AND subject = ? AND binding = ? AND approved_by = '' AND denied_by = ''
			AND EXISTS (SELECT 1 FROM approvals a WHERE a.code_hash = ? AND a.org = ? AND a.action = ? AND a.approved_by = '' AND a.denied_by = '' AND a.expires > ?
				AND EXISTS (SELECT 1 FROM machine_owners o WHERE o.org = a.org AND o.machine = a.subject AND o.user_id = ?))
			AND NOT EXISTS (SELECT 1 FROM approvals b WHERE b.org = ? AND b.machine = ? AND b.action = ? AND b.subject = ? AND b.binding = ? AND b.denied_by = '' AND b.expires > ?
				AND (b.approved_by LIKE ? OR EXISTS (SELECT 1 FROM machine_owners mo WHERE mo.org = b.org AND mo.machine = b.subject AND mo.user_id = b.approved_by)))`,
			startClaimedPrefix+serverID+":"+userID, time.Now().Add(claimTTL).UnixMilli(),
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

// finishClaimedStart shortens a claimed row's expiry once auto-start has completed so waiting start_agent
// polls still see startClaimed without blocking a future request with the same arguments for the full TTL.
func (s *Store) finishClaimedStart(org, asker string, c change) {
	grace := time.Now().Add(startClaimedGrace).UnixMilli()
	_, _ = s.db.Exec(`UPDATE approvals SET expires = ?
		WHERE org = ? AND machine = ? AND action = ? AND subject = ? AND binding = ? AND approved_by LIKE ? AND expires > ?`,
		grace, org, asker, c.action, c.subject, c.binding, startClaimedPrefix+"%", grace)
}

// restoreStart gives back an approval takeStart or claimStart spent on a start that never began, for the
// same call made again.
func (s *Store) restoreStart(org, asker string, c change, approvedBy string) error {
	return s.db.InTx(context.Background(), func(tx *db.Tx) error {
		if _, err := tx.Exec(`DELETE FROM approvals WHERE org = ? AND machine = ? AND action = ? AND subject = ? AND binding = ? AND approved_by LIKE ?`,
			org, asker, c.action, c.subject, c.binding, startClaimedPrefix+"%"); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO approvals (code_hash, poll_hash, org, machine, action, subject, binding, ip, created, expires, detail, approved_by)
			VALUES (?, ?, ?, ?, ?, ?, ?, '', ?, ?, '', ?)`,
			hash("restored:"+secret()), hash("cda_"+secret()), org, asker, c.action, c.subject, c.binding, time.Now().UnixMilli(), time.Now().Add(approvalTTL).UnixMilli(), approvedBy)
		return err
	})
}

// denyStart turns a start down. The request stays until it expires, so the agent that asked is told.
func (s *Store) denyStart(code, userID string) error {
	_, err := s.denyStartRun(code, userID)
	return err
}

// denyStartRun turns a start down and returns its stored execution context, if any, so the server can notify
// the requesting persistent agent immediately.
func (s *Store) denyStartRun(code, userID string) (run *pendingStartRun, err error) {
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
		if detail != "" && json.Unmarshal([]byte(detail), &stored) == nil {
			run = stored.Run
		}
		return nil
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

// startApproval returns a nil error when a persistent agent may start the agent req asks for now: the
// machine is the requester's, or nobody's, or its owner approved this start, which is then spent; restore
// gives a spent approval back, for a start that never began. Otherwise it returns what to tell the agent,
// having asked the owner if nobody had yet. asker is the persistent agent's machine.
func (s *Server) startApproval(ctx context.Context, c Caller, asker string, req pool.StartRequest) (restore func(), err error) {
	restore = func() {}
	requester := c.requester()
	owner := s.store.Owner(c.Org, req.Machine)
	if owner == "" || requester != "" && s.store.Owns(c.Org, requester, req.Machine) {
		return restore, nil
	}
	ownerName := s.store.nameOf(owner)
	whose := "nobody Context Drop knows asked for it"
	if requester != "" {
		whose = s.store.nameOf(requester) + " asked for it"
	}
	ch := change{action: actAgentStart, subject: req.Machine, binding: startBinding(requester, req)}
	deadline := time.Now().Add(startApprovalWait)
	waited := false
	for {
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
			return restore, fmt.Errorf("%s already approved this start on %s and the server is starting it automatically; wait for the follow-up message with the result instead of calling start_agent again",
				s.store.nameOf(who), req.Machine)
		case startDenied:
			return restore, fmt.Errorf("%s turned down starting this agent on %s, so nothing started. Tell whoever asked; start it on a machine of theirs instead, if one fits",
				s.store.nameOf(who), req.Machine)
		case startWaiting:
			if waited && time.Now().After(deadline) {
				return restore, fmt.Errorf("nothing started: %s has not yet approved starting this agent on %s. Call start_agent again with the same arguments to keep waiting", ownerName, req.Machine)
			}
			waited = true
			select {
			case <-ctx.Done():
				return restore, ctx.Err()
			case <-time.After(startApprovalPoll):
			}
			continue
		}
		if waited {
			return restore, fmt.Errorf("nothing started: the request for %s's approval to start this agent on %s expired. Call start_agent again to ask again", ownerName, req.Machine)
		}
		if !s.devices.allow("approval:"+c.Org+"/"+asker, approvalStarts) {
			return restore, fmt.Errorf("you have asked for too many approvals this hour; try again later. Nothing started")
		}
		detail := startDetail{Harness: req.Kind, Name: req.Name, Cwd: req.Dir, Session: req.Session, Worktree: req.Worktree, Launcher: req.Launcher,
			Words: append(append([]string{}, req.LauncherArgs...), req.Args...), Prompt: req.Prompt}
		if requester != "" {
			detail.Requester = s.store.nameOf(requester)
		}
		run := &pendingStartRun{
			CallerName: c.Name,
			UserID:     c.UserID,
			For:        c.For,
			ReplyTo:    c.ReplyTo,
			ByName:     c.ByName,
			Requester:  requester,
			Request:    req,
		}
		code, err := s.store.openStartRun(c.Org, asker, ch, detail, run)
		if err != nil {
			return restore, err
		}
		return restore, fmt.Errorf("nothing started yet: %s is %s's machine and %s, so %s approves this start first. Send %s this link to approve it or turn it down: %s (code %s), and tell whoever asked that it waits on %s. "+
			"Once %s approves it, the agent starts automatically and you will receive a message with the result (or a message if %s turns it down) — do not call start_agent again unless starting it fails",
			req.Machine, ownerName, whose, ownerName, ownerName, s.approveLink(code), code, ownerName, ownerName, ownerName)
	}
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

// launchApprovedStart runs an already-reserved background goroutine that executes the start the machine's
// owner approved on /approve and delivers the outcome to the requesting persistent agent as a message.
func (s *Server) launchApprovedStart(base context.Context, release func(), org, asker, approverID, approverName string, ch change, run *pendingStartRun) {
	if run == nil {
		release()
		return
	}
	go func() {
		defer release()
		restored := false
		restore := func() {
			restored = true
			if err := s.store.restoreStart(org, asker, ch, approverID); err != nil {
				s.log.Warn("start approval not given back", "org", org, "machine", run.Request.Machine, "err", err)
			}
		}
		who := firstOf(approverName, "The machine's owner")
		if _, _, _, err := s.resolveAgent(org, run.ReplyTo); err != nil {
			var perr *pool.Error
			if errors.As(err, &perr) && perr.Code == "not_found" {
				s.store.finishClaimedStart(org, asker, ch)
				s.log.Warn("approved start skipped: requesting agent is gone", "org", org, "agent", run.ReplyTo, "err", err)
				return
			}
			s.log.Warn("approved start deferred: requesting agent lookup failed", "org", org, "agent", run.ReplyTo, "err", err)
			restore()
			msg := fmt.Sprintf("%s approved your start of %s (%q) on %s, but starting it failed: %v. Your approval was kept; call start_agent again with the same arguments to retry.",
				who, run.Request.Kind, run.Request.Name, run.Request.Machine, err)
			s.notifyStartAgent(base, org, run.ReplyTo, run.Requester, approverName, msg)
			return
		}
		c := Caller{
			Org:       org,
			Name:      run.CallerName,
			UserID:    run.UserID,
			For:       run.For,
			ReplyTo:   run.ReplyTo,
			Starts:    true,
			ByName:    run.ByName,
			Requester: run.Requester,
		}
		if c.UserID == "" {
			c.Machine = asker
		}
		ctx, cancel := context.WithTimeout(base, pool.StartWaitFor(run.Request.AppearWithin())+30*time.Second)
		defer cancel()
		var text string
		var err error
		if _, err = s.starter(c, run.Request.Machine, func(string) bool { return true }); err != nil {
			restore()
		} else {
			text, err = s.finishStart(ctx, c, asker, run.Request, restore)
		}
		if !restored {
			s.store.finishClaimedStart(org, asker, ch)
		}
		var msg string
		if err != nil {
			msg = fmt.Sprintf("%s approved your start of %s (%q) on %s, but starting it failed: %v", who, run.Request.Kind, run.Request.Name, run.Request.Machine, err)
		} else {
			msg = fmt.Sprintf("%s approved your start of %s (%q) on %s.\n\n%s", who, run.Request.Kind, run.Request.Name, run.Request.Machine, text)
		}
		s.notifyStartAgent(base, org, run.ReplyTo, run.Requester, approverName, msg)
	}()
}

// launchStartDenied runs an already-reserved background goroutine that tells the requesting persistent
// agent the machine's owner turned down the start.
func (s *Server) launchStartDenied(base context.Context, release func(), org, approverName string, run *pendingStartRun) {
	if run == nil {
		release()
		return
	}
	go func() {
		defer release()
		who := firstOf(approverName, "The machine's owner")
		msg := fmt.Sprintf("%s turned down starting %s (%q) on %s, so nothing started. Tell whoever asked; start it on a machine of theirs instead, if one fits.",
			who, run.Request.Kind, run.Request.Name, run.Request.Machine)
		s.notifyStartAgent(base, org, run.ReplyTo, run.Requester, approverName, msg)
	}()
}

// notifyStartAgent delivers an approval outcome message to the persistent agent that requested the start,
// keeping the original requester bound to the turn so approving one start does not escalate privileges.
func (s *Server) notifyStartAgent(base context.Context, org, agentID, requester, approverName, text string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(base), 10*time.Second)
	defer cancel()
	_, machine, session, err := s.resolveAgent(org, agentID)
	if err != nil {
		s.log.Warn("start approval notice not delivered", "org", org, "agent", agentID, "err", err)
		return
	}
	origin := &pool.Origin{Requester: requester}
	from := firstOf(approverName, "Context Drop")
	if _, perr := s.call(ctx, org, machine, "send", pool.LocalSend{ID: session, Text: text, From: from, Origin: origin}); perr != nil {
		s.log.Warn("start approval notice not delivered", "org", org, "agent", agentID, "err", perr)
	}
}

// approveLink is where a person decides on the request a code is for.
func (s *Server) approveLink(code string) string {
	return strings.TrimRight(firstOf(s.ConsoleURL, s.PublicURL), "/") + "/approve?code=" + code
}
