package orgserver

import (
	"time"

	"contextdrop.dev/context-drop/internal/pool"
)

// An agent started from another machine with `cdrop start` belongs to whoever asked for it: the person
// behind the agent that asked. That is who started that agent, if it too was started this way, or else
// whoever owns the machine it runs on. The console shows it as the agent's owner, and the agent that
// asked, so a chain of them can be followed back; an agent started on its own machine, of which the
// server hears nothing, is its machine's owner's. Rows go after starterKept.

const starterSchema = `
CREATE TABLE IF NOT EXISTS agent_starters (
	org TEXT NOT NULL,
	agent TEXT NOT NULL,
	user_id TEXT NOT NULL,
	from_id TEXT NOT NULL,
	at BIGINT NOT NULL,
	PRIMARY KEY (org, agent)
)`

const starterKept = 30 * 24 * time.Hour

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

// Starter is the person who started the agent from another machine, or empty.
func (s *Store) Starter(org, agent string) string {
	var id string
	_ = s.db.QueryRow(`SELECT user_id FROM agent_starters WHERE org = ? AND agent = ?`, org, agent).Scan(&id)
	return id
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
	from := agent
	if from == "" {
		from = machine
	}
	if err := s.store.RecordStarter(org, res.ID, Started{Person: who, From: from}); err != nil {
		s.log.Warn("starter", "err", err)
	}
}
