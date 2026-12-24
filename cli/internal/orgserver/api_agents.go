package orgserver

import (
	"time"

	"contextdrop.dev/context-drop/internal/pool"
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
)`

const (
	// apiAgentKept is how long an agent that is gone keeps its ID, for when its session is resumed.
	apiAgentKept = 90 * 24 * time.Hour
	// apiAgentSeenEvery is how often an ID in use is noted as such.
	apiAgentSeenEvery = 24 * time.Hour
)

type apiAgentRow struct {
	id, machine, session, process string
	seen                          int64
}

func (s *Store) apiAgentRows(org string) ([]*apiAgentRow, error) {
	rows, err := s.db.Query(`SELECT id, machine, session, process, seen FROM api_agents WHERE org = ?`, org)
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

// APIAgentIDs is the API's ID of each of an org's agents, by the ID its machine gives it. Agents it has not
// met get one.
func (s *Store) APIAgentIDs(org string, agents []pool.Agent) (map[string]string, error) {
	rows, err := s.apiAgentRows(org)
	if err != nil {
		return nil, err
	}
	bySession, byProcess := map[string]*apiAgentRow{}, map[string]*apiAgentRow{}
	for _, r := range rows {
		bySession[r.machine+"/"+r.session] = r
		if r.process != "" {
			byProcess[r.machine+"/"+r.process] = r
		}
	}
	live := map[string]bool{}
	for _, a := range agents {
		live[a.ID] = true
	}
	now, wrote := time.Now(), false
	exec := func(query string, args ...any) error {
		wrote = true
		_, err := s.db.Exec(query, args...)
		return err
	}
	for _, a := range agents {
		machine, session, ok := pool.SplitID(a.ID)
		if !ok {
			continue
		}
		r := bySession[a.ID]
		if r == nil && a.Process != "" {
			// The same process on another session, unless its last one runs elsewhere now.
			if p := byProcess[machine+"/"+a.Process]; p != nil && !live[machine+"/"+p.session] {
				r = p
			}
		}
		switch {
		case r == nil:
			err = exec(`INSERT INTO api_agents (id, org, machine, session, process, seen) VALUES (?, ?, ?, ?, ?, ?)
				ON CONFLICT (org, machine, session) DO NOTHING`, "agent_"+newID()[:12], org, machine, session, a.Process, now.UnixMilli())
		case r.session != session || a.Process != "" && r.process != a.Process || now.Sub(time.UnixMilli(r.seen)) > apiAgentSeenEvery:
			process := a.Process
			if process == "" {
				process = r.process
			}
			// Only from the session it was read on: another server may have moved it already.
			err = exec(`UPDATE api_agents SET session = ?, process = ?, seen = ? WHERE id = ? AND session = ?
				AND NOT EXISTS (SELECT 1 FROM api_agents o WHERE o.org = ? AND o.machine = ? AND o.session = ? AND o.id <> ?)`,
				session, process, now.UnixMilli(), r.id, r.session, org, machine, session, r.id)
		}
		if err == nil && a.Process != "" && (r == nil || r.process != a.Process) {
			// It holds this agent now, and no other: an ID it once held does not follow it.
			err = exec(`UPDATE api_agents SET process = '' WHERE org = ? AND machine = ? AND process = ? AND session <> ?`, org, machine, a.Process, session)
		}
		if err != nil {
			return nil, err
		}
	}
	for _, r := range rows {
		if !live[r.machine+"/"+r.session] && now.Sub(time.UnixMilli(r.seen)) > apiAgentKept {
			// Not if it was moved to another session just now, which noted it as seen.
			if err := exec(`DELETE FROM api_agents WHERE id = ? AND seen = ?`, r.id, r.seen); err != nil {
				return nil, err
			}
		}
	}
	if wrote {
		// What the table says now, whoever wrote it.
		if rows, err = s.apiAgentRows(org); err != nil {
			return nil, err
		}
	}
	out := map[string]string{}
	for _, r := range rows {
		out[r.machine+"/"+r.session] = r.id
	}
	return out, nil
}
