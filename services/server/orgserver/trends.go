package orgserver

import (
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// An org's trend is how many agents it had, how many were working, and how many machines were online,
// sampled every trendStep, for the small graphs beside those counts on the Agents page. Every server
// samples every org; servers sharing a database write each slot once, whichever comes first.

const trendSchema = `
CREATE TABLE IF NOT EXISTS trends (
	org TEXT NOT NULL,
	at BIGINT NOT NULL,
	agents INTEGER NOT NULL,
	working INTEGER NOT NULL,
	online INTEGER NOT NULL,
	PRIMARY KEY (org, at)
)`

const (
	trendStep = 5 * time.Minute
	// trendSettle is how long after starting a server takes its first sample: long enough for machines
	// that were connected to a server that stopped to reconnect, so the sample is not a dip.
	trendSettle = 30 * time.Second
	// trendShown is how far back the console's graphs go, and trendKept how long samples stay.
	trendShown = 24 * time.Hour
	trendKept  = 7 * 24 * time.Hour
)

// TrendPoint is one sample of an org's counts, counted as the Agents page counts them: the agents it
// lists, with subagents and without hires, which have a page of their own.
type TrendPoint struct {
	At      int64 `json:"at"` // Unix milliseconds, the start of the sample's slot
	Agents  int   `json:"agents"`
	Working int   `json:"working"`
	Online  int   `json:"online"`
}

// listed reports whether a is on the Agents page and in its counts: a main agent, or a subagent that did
// something lately. A finished subagent would bury the sessions people ask about.
func listed(a agentapi.Agent) bool {
	if a.Role == agentapi.RoleMain {
		return true
	}
	t, err := time.Parse(time.RFC3339Nano, a.LastActive)
	return err == nil && time.Since(t) <= subagentShown
}

// countTrend counts an org's agents and machines for its trend.
func countTrend(agents []agentapi.Agent, machines []agentapi.MachineInfo) TrendPoint {
	var p TrendPoint
	for _, a := range agents {
		if !listed(a) || agentapi.IsHireID(a.ID) {
			continue
		}
		p.Agents++
		if a.Status == "working" {
			p.Working++
		}
	}
	for _, m := range machines {
		if m.Online {
			p.Online++
		}
	}
	return p
}

// RecordTrend keeps p as the org's sample for the slot at falls in, unless that slot has one.
func (s *Store) RecordTrend(org string, at time.Time, p TrendPoint) error {
	_, err := s.db.Exec(`INSERT INTO trends (org, at, agents, working, online) VALUES (?, ?, ?, ?, ?) ON CONFLICT (org, at) DO NOTHING`,
		org, at.Truncate(trendStep).UnixMilli(), p.Agents, p.Working, p.Online)
	return err
}

// Trend returns the org's samples since then, oldest first.
func (s *Store) Trend(org string, since time.Time) ([]TrendPoint, error) {
	rows, err := s.db.Query(`SELECT at, agents, working, online FROM trends WHERE org = ? AND at >= ? ORDER BY at`, org, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TrendPoint{}
	for rows.Next() {
		var p TrendPoint
		if err := rows.Scan(&p.At, &p.Agents, &p.Working, &p.Online); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// sampleTrends records every org's counts now. An org with no machines has nothing to graph.
func (s *Server) sampleTrends() {
	now := time.Now()
	for _, org := range s.store.Orgs() {
		machines, err := s.store.Machines(org)
		if err != nil {
			s.log.Warn("trend", "err", err)
			continue
		}
		if len(machines) == 0 {
			continue
		}
		list := s.agents(org)
		s.claimStarts(org, list)
		if err := s.store.RecordTrend(org, now, countTrend(list, machines)); err != nil {
			s.log.Warn("trend", "err", err)
		}
	}
}
