package orgserver

import (
	"context"
	"time"

	"contextdrop.dev/context-drop/services/server/db"

	"contextdrop.dev/context-drop/core/agentapi"
)

// An agent started from another machine with `cdrop start` belongs to whoever asked for it: the person
// behind the agent that asked. That is who started that agent, if it too was started this way, or else
// whoever owns the machine it runs on. The console shows it as the agent's owner, and the agent that
// asked, so a chain of them can be followed back; an agent started on its own machine, of which the
// server hears nothing, is its machine's owner's. Rows go after starterKept.
//
// A start can come back without the new agent's ID: it was asked not to wait (--timeout 0), the agent
// is held at a startup screen, or it does not show up until someone gives it a first message. Then the
// pane it was opened in is kept as a pending start, and the first agent to show up in that pane after
// the start is taken as the one it made. One not claimed within pendingKept is forgotten.

const starterSchema = `
CREATE TABLE IF NOT EXISTS agent_starters (
	org TEXT NOT NULL,
	agent TEXT NOT NULL,
	user_id TEXT NOT NULL,
	from_id TEXT NOT NULL,
	at BIGINT NOT NULL,
	PRIMARY KEY (org, agent)
)`

const pendingStartSchema = `
CREATE TABLE IF NOT EXISTS pending_starts (
	org TEXT NOT NULL,
	machine TEXT NOT NULL,
	mux TEXT NOT NULL,
	pane TEXT NOT NULL,
	user_id TEXT NOT NULL,
	from_id TEXT NOT NULL,
	at BIGINT NOT NULL,
	PRIMARY KEY (org, machine, mux, pane)
)`

const (
	starterKept = 30 * 24 * time.Hour
	pendingKept = 24 * time.Hour
	// clockSlack allows for the target machine's clock being behind the server's when an agent's start
	// time is compared with when it was asked for.
	clockSlack = 2 * time.Minute
)

// Started is who started an agent from another machine: the person, and where from. From is the org ID
// of the agent that asked (like laptop/cc-1234abcd), or the machine's name when a person ran
// `cdrop start` there themselves.
type Started struct {
	Person string `json:"person"`
	From   string `json:"from"`
}

// RecordStarter notes who started the agent.
func (s *Store) RecordStarter(org, agent string, by Started) error {
	_, err := s.db.Exec(`INSERT INTO agent_starters (org, agent, user_id, from_id, at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (org, agent) DO UPDATE SET user_id = excluded.user_id, from_id = excluded.from_id, at = excluded.at`,
		org, agent, by.Person, by.From, time.Now().UnixMilli())
	return err
}

// launchedByHire checks direct attribution only. Pi may have registered
// under a provisional process ID before its session file appeared. A record
// for the current ID always wins, even if it names a different starter.
func (s *Server) launchedByHire(org, machine, id, hire string) bool {
	if !agentapi.IsHireID(hire) {
		return false
	}
	var from string
	lookup := func(key string) error {
		return s.store.db.QueryRow("SELECT from_id FROM agent_starters WHERE org=? AND agent=?", org, key).Scan(&from)
	}
	if err := lookup(id); !db.NoRows(err) {
		return err == nil && from == hire
	}
	_, session, _ := agentapi.SplitID(id)
	if agentapi.KindOf(session) != agentapi.Pi {
		return false
	}
	for _, a := range s.agents(org) {
		if a.ID == id && a.Machine == machine && a.Kind == agentapi.Pi && a.Role == agentapi.RoleMain && a.Process != "" {
			provisional := machine + "/" + agentapi.MakeID(agentapi.Pi, "pid-"+a.Process)
			return lookup(provisional) == nil && from == hire
		}
	}
	return false
}

// Starter is the person who started the agent from another machine, or empty.
func (s *Store) Starter(org, agent string) string {
	id, _ := s.starter(org, agent)
	return id
}

// starter is Starter, and whether the agent's start was recorded at all: a hire's start for
// nobody the server knew is recorded with no person, so the agent is nobody's rather than its machine owner's.
func (s *Store) starter(org, agent string) (id string, recorded bool) {
	err := s.db.QueryRow(`SELECT user_id FROM agent_starters WHERE org = ? AND agent = ?`, org, agent).Scan(&id)
	return id, err == nil
}

// Starters maps each agent in the org started from another machine to who started it.
func (s *Store) Starters(org string) (map[string]Started, error) {
	rows, err := s.db.Query(`SELECT agent, user_id, from_id FROM agent_starters WHERE org = ?`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Started{}
	for rows.Next() {
		var agent string
		var by Started
		if err := rows.Scan(&agent, &by.Person, &by.From); err != nil {
			return nil, err
		}
		out[agent] = by
	}
	return out, rows.Err()
}

// starterOf is the person behind an agent on machine, the one asking to start another: whoever started
// it, or the agent it runs inside, from another machine; else the machine's owner. agent is empty when
// the caller named none. A start recorded for nobody makes the agent nobody's: recorded reports that the
// answer came from a record, so that what the agent starts in turn is recorded as nobody's too.
func (s *Server) starterOf(org, machine, agent string) (who string, recorded bool) {
	if agent != "" {
		if id, ok := s.store.starter(org, agent); ok {
			return id, true
		}
		list := s.agents(org)
		// The asking agent may be one a start left pending.
		if s.claimStarts(org, list) {
			if id, ok := s.store.starter(org, agent); ok {
				return id, true
			}
		}
		for _, a := range list {
			if a.ID == agent && a.Root != "" {
				if id, ok := s.store.starter(org, a.Root); ok {
					return id, true
				}
			}
		}
	}
	return s.store.Owner(org, machine), false
}

// machineSourceFor identifies the recipient's current machine membership, the same way its sends do.
func (s *Store) machineSourceFor(org, machine string) (string, error) {
	var joined string
	if err := s.db.QueryRow("SELECT joined_at FROM machines WHERE org = ? AND name = ?", org, machine).Scan(&joined); err != nil {
		return "", err
	}
	at, err := time.Parse(time.RFC3339Nano, joined)
	if err != nil {
		return "", err
	}
	return (caller{machine: machine, joinedAt: at}).machineSource(), nil
}

// noteStarter records who started the agent a start call made, from the target machine's answer. asker
// is the machine that asked, and agent the session on it, if any; requester, when set, is whose request it
// was; target is where the agent started.
func (s *Server) noteStarter(org, asker, agent, requester, target string, began time.Time, res agentapi.StartResult) {
	if res.ID == "" && (res.Mux == "" || res.Pane == "") {
		return
	}
	who, recorded := requester, false
	if who == "" {
		who, recorded = s.starterOf(org, asker, agent)
	}
	// A hire's start for nobody it knew, and a start by an agent that is nobody's, are recorded
	// with no person: the agent started is nobody's, not its machine owner's (see start_approvals.go).
	if who == "" && !recorded && !agentapi.IsAgentMachine(asker) {
		return
	}
	from := agent
	if from == "" {
		from = asker
	}
	by := Started{Person: who, From: from}
	var err error
	if res.ID != "" {
		err = s.store.RecordStarter(org, res.ID, by)
	} else {
		err = s.store.recordPending(org, target, res.Mux, res.Pane, by, began)
	}
	if err != nil {
		s.log.Warn("starter", "err", err)
	}
}

// pendingStart is a start whose agent had not shown up when the call returned.
type pendingStart struct {
	machine, mux, pane string
	by                 Started
	at                 time.Time
}

func (s *Store) recordPending(org, machine, mux, pane string, by Started, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO pending_starts (org, machine, mux, pane, user_id, from_id, at) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (org, machine, mux, pane) DO UPDATE SET user_id = excluded.user_id, from_id = excluded.from_id, at = excluded.at`,
		org, machine, mux, pane, by.Person, by.From, at.UnixMilli())
	return err
}

func (s *Store) pendingStarts(org string) ([]pendingStart, error) {
	rows, err := s.db.Query(`SELECT machine, mux, pane, user_id, from_id, at FROM pending_starts WHERE org = ? AND at >= ?`,
		org, time.Now().Add(-pendingKept).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pendingStart
	for rows.Next() {
		var p pendingStart
		var at int64
		if err := rows.Scan(&p.machine, &p.mux, &p.pane, &p.by.Person, &p.by.From, &at); err != nil {
			return nil, err
		}
		p.at = time.UnixMilli(at)
		out = append(out, p)
	}
	return out, rows.Err()
}

// claimPending records the agent as the one a pending start made, and drops the pending start. Another
// server may have claimed it first, or a newer start in the same pane replaced it; then nothing changes.
func (s *Store) claimPending(org string, p pendingStart, agent string) error {
	return s.db.InTx(context.Background(), func(tx *db.Tx) error {
		res, err := tx.Exec(`DELETE FROM pending_starts WHERE org = ? AND machine = ? AND mux = ? AND pane = ? AND at = ?`,
			org, p.machine, p.mux, p.pane, p.at.UnixMilli())
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		_, err = tx.Exec(`INSERT INTO agent_starters (org, agent, user_id, from_id, at) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (org, agent) DO UPDATE SET user_id = excluded.user_id, from_id = excluded.from_id, at = excluded.at`,
			org, agent, p.by.Person, p.by.From, time.Now().UnixMilli())
		return err
	})
}

// claimStarts matches the org's pending starts with the agents now running: the earliest main agent in
// a start's pane that began after it was asked for. It says whether any was claimed.
func (s *Server) claimStarts(org string, list []agentapi.Agent) bool {
	pending, err := s.store.pendingStarts(org)
	if err != nil {
		s.log.Warn("starter", "err", err)
		return false
	}
	claimed := false
	for _, p := range pending {
		var pick string
		var first time.Time
		for _, a := range list {
			l := a.Location
			if a.Machine != p.machine || a.Role != agentapi.RoleMain || l == nil || l.Mux != p.mux || l.Pane == nil || l.Pane.ID != p.pane {
				continue
			}
			began, err := time.Parse(time.RFC3339, a.StartedAt)
			if err != nil || began.Before(p.at.Add(-clockSlack)) {
				continue
			}
			if pick == "" || began.Before(first) {
				pick, first = a.ID, began
			}
		}
		if pick == "" {
			continue
		}
		if err := s.store.claimPending(org, p, pick); err != nil {
			s.log.Warn("starter", "err", err)
			continue
		}
		claimed = true
	}
	return claimed
}

// visibleStarter resolves names within the caller's machine grants. An ordinary session can have
// exited since a recorded start. A hire's name belongs only to its current session.
func (s *Server) visibleStarter(org, self string, reads func(string) bool) func(string) (string, error) {
	currentIDs := map[string]string{}
	selfMachine, _, _ := agentapi.SplitID(self)
	return func(id string) (string, error) {
		if id == self && agentapi.IsHireID(self) {
			return self, nil
		}
		machine, _, full := agentapi.SplitID(id)
		if !full {
			if !agentapi.ValidMachineName(id) {
				return "", nil
			}
			machine = id
		}
		// The caller can name itself even when its grants omit its own virtual machine.
		canRead := reads(machine)
		if !canRead && !(agentapi.IsHireID(self) && id == selfMachine) {
			return "", nil
		}
		if !agentapi.IsAgentAddress(machine) {
			return id, nil
		}
		current, cached := currentIDs[machine]
		if !cached {
			resolved, err := s.address(org, machine)
			if err != nil && err.Code != "not_found" {
				return "", err
			}
			if err == nil && agentapi.IsHireID(resolved) {
				current = resolved
			}
			currentIDs[machine] = current
		}
		if (full && current != id) || (!canRead && current != self) {
			return "", nil
		}
		return current, nil
	}
}

// fleet contains only edges visible to the caller. A nil members map means an unfiltered list.
type fleet struct {
	direct  map[string]string
	members map[string]bool
}

// listFleet claims pending starts against the full snapshot. Retained starter records supply
// edges even after an intermediate session exits, as long as its machine is readable.
func (s *Server) listFleet(org string, snapshot []agentapi.Agent, reads func(string) bool, self, filter string) (fleet, error) {
	s.claimStarts(org, snapshot)
	records, err := s.store.Starters(org)
	if err != nil {
		return fleet{}, err
	}
	visible := s.visibleStarter(org, self, reads)
	f := fleet{direct: map[string]string{}}
	children := map[string][]string{}
	add := func(child, parent string, direct bool) error {
		machine, _, ok := agentapi.SplitID(child)
		if !ok || !reads(machine) || agentapi.IsAgentAddress(parent) {
			return nil
		}
		if agentapi.IsAgentMachine(machine) {
			if id, err := visible(child); id == "" || err != nil {
				return err
			}
		}
		parent, err := visible(parent)
		if err != nil || parent == "" {
			return err
		}
		if direct {
			f.direct[child] = parent
		}
		if filter != "" {
			children[parent] = append(children[parent], child)
		}
		return nil
	}
	for id, by := range records {
		if err := add(id, by.From, true); err != nil {
			return fleet{}, err
		}
	}
	if filter == "" {
		return f, nil
	}
	seed, err := visible(filter)
	if err != nil {
		return fleet{}, err
	}
	f.members = map[string]bool{}
	if seed == "" {
		return f, nil
	}
	for _, a := range snapshot {
		if rootMachine, _, ok := agentapi.SplitID(a.Root); ok && rootMachine == a.Machine && a.Role != agentapi.RoleMain {
			if err := add(a.ID, a.Root, false); err != nil {
				return fleet{}, err
			}
		}
	}
	f.members[seed] = true
	queue := []string{seed}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		for _, child := range children[id] {
			if !f.members[child] {
				f.members[child] = true
				queue = append(queue, child)
			}
		}
	}
	delete(f.members, seed)
	return f, nil
}
