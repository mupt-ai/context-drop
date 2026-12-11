package orgserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/pool"
)

// A persistent agent works for whoever sent the message it is on: the server binds that person to the turn
// when the message arrives (pool.Origin.Requester), from how they signed in or linked their account, never
// from what the message says. It starts an agent on a machine at once only for the person who owns the
// machine. For anyone else, or for nobody the server knows, the machine's owner approves that one start
// first, in the console, as an org's owner approves a machine's change (approvals.go). A machine nobody
// owns, in an org without sign-in, has nobody to ask, and starts agents as it always did.
//
// The first start_agent asks, and answers at once with the link to pass on. The same call made again
// waits a while for the owner's answer, then starts the agent, says it was turned down, or says it is still
// waiting. An approval is for that one start: the same machine, request, and requester, used once.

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
	startDenied
)

// startRequest finds the latest live request a persistent agent made for a start, and where it stands; denier
// is who turned it down. One approved by someone who no longer owns the machine is no request: it is asked
// again.
func (s *Store) startRequest(org, asker string, c change) (d startDecision, denier string, err error) {
	var by string
	var owns int
	err = s.db.QueryRow(`SELECT a.approved_by, a.denied_by, (SELECT count(*) FROM machine_owners o WHERE o.org = a.org AND o.machine = a.subject AND o.user_id = a.approved_by)
		FROM approvals a WHERE a.org = ? AND a.machine = ? AND a.action = ? AND a.subject = ? AND a.binding = ? AND a.expires > ?
		ORDER BY a.created DESC LIMIT 1`, org, asker, c.action, c.subject, c.binding, time.Now().UnixMilli()).Scan(&by, &denier, &owns)
	switch {
	case db.NoRows(err):
		return startUnasked, "", nil
	case err != nil:
		return startUnasked, "", err
	case denier != "":
		return startDenied, denier, nil
	case by != "" && owns > 0:
		return startApproved, "", nil
	case by != "":
		return startUnasked, "", nil
	}
	return startWaiting, "", nil
}

// openStart asks a machine's owner to approve a start, and returns the code they approve it by.
func (s *Store) openStart(org, asker string, c change, detail startDetail) (string, error) {
	raw, err := json.Marshal(detail)
	if err != nil {
		return "", err
	}
	code, poll := deviceCode(), "cda_"+secret()
	_, err = s.db.Exec(`INSERT INTO approvals (code_hash, poll_hash, org, machine, action, subject, binding, ip, created, expires, detail) VALUES (?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?)`,
		hash(plainCode(code)), hash(poll), org, asker, c.action, c.subject, c.binding, time.Now().UnixMilli(), time.Now().Add(approvalTTL).UnixMilli(), string(raw))
	return code, err
}

// takeStart spends an approved start, once, and only while whoever approved it still owns the machine.
func (s *Store) takeStart(org, asker string, c change) error {
	return s.decide(`DELETE FROM approvals WHERE org = ? AND machine = ? AND action = ? AND subject = ? AND binding = ? AND expires > ? AND denied_by = ''
		AND approved_by IN (SELECT user_id FROM machine_owners WHERE org = ? AND machine = ?)`,
		org, asker, c.action, c.subject, c.binding, time.Now().UnixMilli(), org, c.subject)
}

// denyStart turns a start down. The request stays until it expires, so the agent that asked is told.
func (s *Store) denyStart(code, userID string) error {
	return s.decide(`UPDATE approvals SET denied_by = ? WHERE code_hash = ? AND action = ? AND approved_by = '' AND denied_by = '' AND expires > ?`,
		userID, hash(plainCode(code)), actAgentStart, time.Now().UnixMilli())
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

// startApproval returns nil when a persistent agent may start the agent req asks for now: the machine is the
// requester's, or nobody's, or its owner approved this start, which is then spent. Otherwise it returns what
// to tell the agent, having asked the owner if nobody had yet. asker is the persistent agent's machine.
func (s *Server) startApproval(ctx context.Context, c Caller, asker string, req pool.StartRequest) error {
	owner := s.store.Owner(c.Org, req.Machine)
	if owner == "" || c.Requester != "" && s.store.Owns(c.Org, c.Requester, req.Machine) {
		return nil
	}
	ownerName := s.store.nameOf(owner)
	whose := "nobody Context Drop knows asked for it"
	if c.Requester != "" {
		whose = s.store.nameOf(c.Requester) + " asked for it"
	}
	ch := change{action: actAgentStart, subject: req.Machine, binding: startBinding(c.Requester, req)}
	deadline := time.Now().Add(startApprovalWait)
	waited := false
	for {
		d, denier, err := s.store.startRequest(c.Org, asker, ch)
		if err != nil {
			return err
		}
		switch d {
		case startApproved:
			err := s.store.takeStart(c.Org, asker, ch)
			if errors.Is(err, errApprovalGone) {
				// Another call just like this one spent it first, and started the agent.
				return fmt.Errorf("nothing started: %s's approval for this start was already used. Call start_agent again to ask for another", ownerName)
			}
			return err
		case startDenied:
			return fmt.Errorf("%s turned down starting this agent on %s, so nothing started. Tell whoever asked; start it on a machine of theirs instead, if one fits",
				s.store.nameOf(denier), req.Machine)
		case startWaiting:
			if waited && time.Now().After(deadline) {
				return fmt.Errorf("nothing started: %s has not yet approved starting this agent on %s. Call start_agent again with the same arguments to keep waiting", ownerName, req.Machine)
			}
			waited = true
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(startApprovalPoll):
			}
			continue
		}
		if waited {
			return fmt.Errorf("nothing started: the request for %s's approval to start this agent on %s expired. Call start_agent again to ask again", ownerName, req.Machine)
		}
		if !s.devices.allow("approval:"+c.Org+"/"+asker, approvalStarts) {
			return fmt.Errorf("you have asked for too many approvals this hour; try again later. Nothing started")
		}
		detail := startDetail{Harness: req.Kind, Name: req.Name, Cwd: req.Dir, Session: req.Session, Worktree: req.Worktree, Launcher: req.Launcher,
			Words: append(append([]string{}, req.LauncherArgs...), req.Args...), Prompt: req.Prompt}
		if c.Requester != "" {
			detail.Requester = s.store.nameOf(c.Requester)
		}
		code, err := s.store.openStart(c.Org, asker, ch, detail)
		if err != nil {
			return err
		}
		return fmt.Errorf("nothing started yet: %s is %s's machine and %s, so %s approves this start first. Send %s this link to approve it or turn it down: %s (code %s), and tell whoever asked that it waits on %s. "+
			"Once %s has decided, call start_agent again with exactly the same arguments: it waits up to %s for the answer, then starts the agent or says it was turned down",
			req.Machine, ownerName, whose, ownerName, ownerName, s.approveLink(code), code, ownerName, ownerName, startApprovalWait)
	}
}

// approveLink is where a person decides on the request a code is for.
func (s *Server) approveLink(code string) string {
	return strings.TrimRight(firstOf(s.ConsoleURL, s.PublicURL), "/") + "/approve?code=" + code
}
