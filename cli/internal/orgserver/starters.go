package orgserver

import (
	"time"

	"contextdrop.dev/context-drop/internal/pool"
)

// An agent started from another machine with `cdrop start` belongs to whoever asked for it: the person
// behind the agent that asked. That is who started that agent, if it too was started this way, or else
// whoever owns the machine it runs on. The console shows it as the agent's owner; an agent started on its
// own machine, of which the server hears nothing, is its machine's owner's. Rows go after starterKept.

const starterSchema = `
CREATE TABLE IF NOT EXISTS agent_starters (
	org TEXT NOT NULL,
	agent TEXT NOT NULL,
	user_id TEXT NOT NULL,
	at BIGINT NOT NULL,
	PRIMARY KEY (org, agent)
)`

const starterKept = 30 * 24 * time.Hour

// RecordStarter notes that the person userID started the agent.
func (s *Store) RecordStarter(org, agent, userID string) error {
	_, err := s.db.Exec(`INSERT INTO agent_starters (org, agent, user_id, at) VALUES (?, ?, ?, ?)
		ON CONFLICT (org, agent) DO UPDATE SET user_id = excluded.user_id, at = excluded.at`, org, agent, userID, time.Now().UnixMilli())
	return err
}

// Starter is the person who started the agent from another machine, or empty.
func (s *Store) Starter(org, agent string) string {
	var id string
	_ = s.db.QueryRow(`SELECT user_id FROM agent_starters WHERE org = ? AND agent = ?`, org, agent).Scan(&id)
	return id
}

// Starters maps each agent in the org started from another machine to the person who started it.
func (s *Store) Starters(org string) (map[string]string, error) {
	rows, err := s.db.Query(`SELECT agent, user_id FROM agent_starters WHERE org = ?`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var agent, user string
		if err := rows.Scan(&agent, &user); err != nil {
			return nil, err
		}
		out[agent] = user
	}
	return out, rows.Err()
}

// starterOf is the person behind an agent on machine, the one asking to start another: whoever started
// it, or the agent it runs inside, from another machine; else the machine's owner. agent is empty when
// the caller named none.
func (s *Server) starterOf(org, machine, agent string) string {
	if agent != "" {
		if id := s.store.Starter(org, agent); id != "" {
			return id
		}
		for _, a := range s.agents(org) {
			if a.ID == agent && a.Root != "" {
				if id := s.store.Starter(org, a.Root); id != "" {
					return id
				}
			}
		}
	}
	return s.store.Owner(org, machine)
}

// noteStarter records who started the agent a start call made, from the target machine's answer.
func (s *Server) noteStarter(org, machine, agent string, res pool.StartResult) {
	if res.ID == "" {
		return
	}
	who := s.starterOf(org, machine, agent)
	if who == "" {
		return
	}
	if err := s.store.RecordStarter(org, res.ID, who); err != nil {
		s.log.Warn("starter", "err", err)
	}
}
