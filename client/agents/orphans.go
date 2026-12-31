package agents

import (
	"context"
	"errors"
	"fmt"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// Starter is the agent a start is for, when an agent asks for it: ID is its session on this machine, or
// its org ID when it runs elsewhere, and PID its process when it runs here.
type Starter struct {
	ID  string
	PID int
}

// startedBy notes the agent the launch was for. A starter here is kept with its process's start time,
// so a reused PID is never taken for it.
func (r launchRecord) startedBy(ctx context.Context, e *Env, by Starter) launchRecord {
	r.StartedBy = by.ID
	if by.ID == "" || by.PID <= 0 {
		return r
	}
	if p, ok := e.Alive(ctx, by.PID); ok {
		r.StarterPID, r.StarterStarted = by.PID, p.Start
	}
	return r
}

// launches reads the launch records.
func (e *Env) launches() ([]launchRecord, error) {
	var records []launchRecord
	err := updateJSON(e.launchesPath(), &records, func() (bool, error) { return false, nil })
	return records, err
}

// launchOf is the record of the pane `start` opened for s, while s still runs in it: the same session
// in the same process. Pi can replace its session ID while its process runs, so for Pi the process alone
// is enough.
func (e *Env) launchOf(ctx context.Context, s Session) (launchRecord, bool, error) {
	if s.PID <= 0 {
		return launchRecord{}, false, nil
	}
	records, err := e.launches()
	if err != nil {
		return launchRecord{}, false, err
	}
	p, alive := e.Alive(ctx, s.PID)
	if !alive {
		return launchRecord{}, false, nil
	}
	for i := len(records) - 1; i >= 0; i-- {
		r := records[i]
		same := r.Session == s.ID || (r.Agent == agentapi.Pi && s.Agent == agentapi.Pi && r.Session != "")
		if r.Pane != "" && same && r.PID == s.PID && (r.Started.IsZero() || r.Started.Equal(p.Start)) {
			return r, true, nil
		}
	}
	return launchRecord{}, false, nil
}

// StartedFor is the agent s was started for, when `start` opened its pane at an agent's request and s
// still runs in it; "" for any other session, a person's included. Such a session may stop itself once
// its work is done, which closes its pane: the tab was only ever its own.
func (e *Env) StartedFor(ctx context.Context, s Session) (string, error) {
	r, ok, err := e.launchOf(ctx, s)
	if err != nil || !ok {
		return "", err
	}
	return r.StartedBy, nil
}

// OrphanIdle is how long an agent that outlived its starter is left idle before a Reaper stops it:
// time for it to send what it found, and for anyone looking at it to say otherwise.
const OrphanIdle = 2 * time.Minute

// Orphan is an agent a Reaper stopped, and how.
type Orphan struct {
	Session   Session
	StartedBy string
	How       string
}

// MayHaveOrphans reports whether an agent `start` opened a pane for still runs there, started for an
// agent here that no longer runs in its process: a cheap look, before the discovery a Reaper needs.
func MayHaveOrphans(ctx context.Context, env *Env) bool {
	records, err := env.launches()
	if err != nil {
		return false
	}
	procs, err := env.Procs(ctx)
	if err != nil {
		return false
	}
	for _, r := range records {
		if r.StarterPID > 0 && r.Session != "" && r.Pane != "" && runs(procs, r.PID, r.Started) && !runs(procs, r.StarterPID, r.StarterStarted) {
			return true
		}
	}
	return false
}

// runs reports whether pid is the process that started at started, when that is known.
func runs(procs map[int]Process, pid int, started time.Time) bool {
	p, ok := procs[pid]
	return ok && (started.IsZero() || p.Start.IsZero() || p.Start.Equal(started))
}

// Reaper stops the agents `start` opened a pane for at the request of an agent on this machine that has
// since ended (End). An agent started for another is that agent's helper, and with nobody left to report
// to, its tab only piles up. It is kept across sweeps: few agents say when they were last active, so it
// remembers since when each orphan has been idle.
type Reaper struct {
	// Idle is how long an orphan has to have been idle before it is stopped (OrphanIdle in the daemon).
	Idle time.Duration
	// Now is the clock; nil is time.Now.
	Now   func() time.Time
	since map[string]time.Time
}

// End stops the orphans that have been idle for r.Idle. A starter has ended when its process is gone and
// no session by its ID runs (a resumed starter keeps its ID). An orphan counts as idle from the first
// sweep that saw it idle with its starter gone, and from its own last activity when its agent says; one
// at work or at a prompt is left, and its wait starts again. Stopping it closes the pane opened for it,
// as Stop does, and nothing else: a split beside other panes leaves them, and a worktree it worked in
// stays. An agent started from another machine, or by a person, is never stopped here.
func (r *Reaper) End(ctx context.Context, env *Env, idx Index) ([]Orphan, error) {
	records, err := env.launches()
	if err != nil {
		return nil, err
	}
	procs, err := env.Procs(ctx)
	if err != nil {
		return nil, fmt.Errorf("cannot read the process table: %w", err)
	}
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	live := map[string]bool{}
	byID := map[string]Session{}
	piByPID := map[int]Session{}
	for _, s := range idx.Sessions {
		if s.PID > 0 && runs(procs, s.PID, time.Time{}) {
			live[s.ID] = true
		}
		if s.Subagent {
			continue
		}
		byID[s.ID] = s
		if s.Agent == agentapi.Pi && s.PID > 0 {
			piByPID[s.PID] = s
		}
	}
	since := map[string]time.Time{}
	handled := map[string]bool{}
	var stopped []Orphan
	var errs []error
	for _, rec := range records {
		if rec.StarterPID <= 0 || rec.Session == "" || rec.Pane == "" {
			continue
		}
		if runs(procs, rec.StarterPID, rec.StarterStarted) || live[rec.StartedBy] {
			continue
		}
		s, ok := byID[rec.Session]
		if !ok && rec.Agent == agentapi.Pi {
			// Pi replaces its session ID while the same process runs.
			s, ok = piByPID[rec.PID]
		}
		if !ok || s.PID != rec.PID || !runs(procs, s.PID, rec.Started) || s.Status != agentapi.StatusIdle {
			continue
		}
		if handled[s.ID] {
			continue // another record of the same agent
		}
		handled[s.ID] = true
		first, seen := r.since[s.ID]
		if !seen {
			first = now
		}
		since[s.ID] = first
		if now.Sub(first) < r.Idle || (!s.UpdatedAt.IsZero() && now.Sub(s.UpdatedAt) < r.Idle) {
			continue
		}
		action, err := Stop(ctx, env, s, StopOptions{})
		if err != nil {
			errs = append(errs, fmt.Errorf("stop %s, started for %s: %w", s.ID, rec.StartedBy, err))
			continue
		}
		delete(since, s.ID)
		stopped = append(stopped, Orphan{Session: s, StartedBy: rec.StartedBy, How: action.How})
	}
	r.since = since
	return stopped, errors.Join(errs...)
}
