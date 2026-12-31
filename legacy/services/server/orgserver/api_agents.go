package orgserver

import (
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/services/server/db"
)

// The API names an agent by an ID of its own. The ID a machine gives one is its session's, and an agent
// takes a new session as it goes: Claude Code's /clear starts one in the same process. So the server
// remembers, for each ID it gave out, the session the agent is on and the process that holds it, and an
// agent keeps its ID while either stays the same.

const apiAgentSchema = `
CREATE TABLE IF NOT EXISTS api_agents (
	id TEXT PRIMARY KEY,
	org TEXT NOT NULL,
	machine TEXT NOT NULL,
	session TEXT NOT NULL,
	process TEXT NOT NULL,
	seen BIGINT NOT NULL,
	UNIQUE (org, machine, session)
);
DELETE FROM api_agents WHERE machine LIKE 'agent-%' AND id NOT LIKE 'hire%'`

const (
	// agentPrefix starts every ID given out to an agent on a machine, and hirePrefix to a hire.
	agentPrefix = "agent_"
	hirePrefix  = "hire_"
	// apiAgentKept is how long an agent that is gone keeps its ID, for when its session is resumed.
	apiAgentKept = 90 * 24 * time.Hour
	// apiAgentSeenEvery is how often an ID in use is noted as such.
	apiAgentSeenEvery = 24 * time.Hour
)

type apiAgentRow struct {
	id, machine, session, process string
	seen                          int64
}

// at is the ID the row's machine gives the agent.
func (r *apiAgentRow) at() string { return r.machine + "/" + r.session }

func apiAgentRows(q querier, org string) ([]*apiAgentRow, error) {
	rows, err := q.Query(`SELECT id, machine, session, process, seen FROM api_agents WHERE org = ? ORDER BY seen, id`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*apiAgentRow
	for rows.Next() {
		var r apiAgentRow
		if err := rows.Scan(&r.id, &r.machine, &r.session, &r.process, &r.seen); err != nil {
			return nil, err
		}
		out = append(out, &r)
	}
	return out, rows.Err()
}

// APIAgents is the agents the API tells of, the most recently active first, with the API's ID of each by the
// ID its machine gives it. They are the ones people's machines share and the org's hires, without subagents. also are agents known to run that their
// machine may not have reported yet.
func (s *Store) APIAgents(org string, also ...agentapi.Agent) ([]agentapi.Agent, map[string]string, error) {
	var list []agentapi.Agent
	var ids map[string]string
	read := func(q querier) (changed, gone []*apiAgentRow, err error) {
		all, err := agentsOf(q, org)
		if err != nil {
			return nil, nil, err
		}
		for _, a := range also {
			if !slices.ContainsFunc(all, func(o agentapi.Agent) bool { return o.ID == a.ID }) {
				all = append(all, a)
			}
		}
		list = slices.DeleteFunc(byLastActive(all), func(a agentapi.Agent) bool {
			return a.Role != agentapi.RoleMain
		})
		rows, err := apiAgentRows(q, org)
		if err != nil {
			return nil, nil, err
		}
		ids, changed, gone = settleIDs(list, rows, time.Now())
		return changed, gone, nil
	}
	changed, gone, err := read(s.db)
	if err != nil || len(changed)+len(gone) == 0 {
		return list, ids, err
	}
	// One server at a time writes what changed, from what the machines report by then: an older report never
	// undoes what a newer one said.
	err = s.inOrg(org, func(tx *db.Tx) error {
		changed, gone, err := read(tx)
		if err != nil {
			return err
		}
		for _, r := range gone {
			if _, err := tx.Exec(`DELETE FROM api_agents WHERE id = ?`, r.id); err != nil {
				return err
			}
		}
		for _, r := range changed {
			if _, err := tx.Exec(`INSERT INTO api_agents (id, org, machine, session, process, seen) VALUES (?, ?, ?, ?, ?, ?)
				ON CONFLICT (id) DO UPDATE SET session = excluded.session, process = excluded.process, seen = excluded.seen`,
				r.id, org, r.machine, r.session, r.process, r.seen); err != nil {
				return err
			}
		}
		return nil
	})
	return list, ids, err
}

// isLasting reports whether id is one given out here.
func isLasting(id string) bool {
	return strings.HasPrefix(id, agentPrefix) || strings.HasPrefix(id, hirePrefix)
}

// sessions turns the IDs given out here among ids into the ones the agents' machines give them now, or gave them
// last. Any other is left as it is.
func (s *Store) sessions(org string, ids []string) ([]string, error) {
	if !slices.ContainsFunc(ids, isLasting) {
		return ids, nil
	}
	if _, _, err := s.APIAgents(org); err != nil { // which notes the session each agent is on now
		return nil, err
	}
	rows, err := apiAgentRows(s.db, org)
	if err != nil {
		return nil, err
	}
	out := slices.Clone(ids)
	for _, r := range rows {
		if i := slices.Index(out, r.id); i >= 0 {
			out[i] = r.at()
		}
	}
	return out, nil
}

// settleIDs matches agents to the IDs given out, by session and then by process, and makes one for each agent
// that has none. It returns each agent's ID, the rows that are new or differ, and the ones to forget.
func settleIDs(list []agentapi.Agent, rows []*apiAgentRow, now time.Time) (ids map[string]string, changed, gone []*apiAgentRow) {
	live := map[string]bool{}
	for _, a := range list {
		live[a.ID] = true
	}
	touched := map[*apiAgentRow]bool{}
	change := func(r *apiAgentRow) {
		if !touched[r] {
			touched[r] = true
			changed = append(changed, r)
		}
	}
	ids = map[string]string{}
	for _, a := range list {
		machine, session, ok := agentapi.SplitID(a.ID)
		if !ok {
			continue
		}
		var r *apiAgentRow
		for _, o := range rows {
			if o.machine != machine {
				continue
			}
			if o.session == session {
				r = o
				break
			}
			// The same process on another session, unless its last one runs elsewhere now.
			if a.Process != "" && o.process == a.Process && !live[o.at()] {
				r = o
			}
		}
		if r == nil {
			prefix := agentPrefix
			if agentapi.IsAgentMachine(machine) {
				prefix = hirePrefix
			}
			r = &apiAgentRow{id: prefix + newID()[:12], machine: machine}
			rows = append(rows, r)
		}
		if a.Process != "" && r.process != a.Process {
			// It holds this agent now, and no other: an ID it once held does not follow it.
			for _, o := range rows {
				if o.machine == machine && o.process == a.Process {
					o.process = ""
					change(o)
				}
			}
			r.process = a.Process
			change(r)
		}
		if r.session != session || now.Sub(time.UnixMilli(r.seen)) > apiAgentSeenEvery {
			r.session, r.seen = session, now.UnixMilli()
			change(r)
		}
		ids[a.ID] = r.id
	}
	for _, r := range rows {
		if !live[r.at()] && now.Sub(time.UnixMilli(r.seen)) > apiAgentKept {
			gone = append(gone, r)
		}
	}
	return ids, slices.DeleteFunc(changed, func(r *apiAgentRow) bool { return slices.Contains(gone, r) }), gone
}
