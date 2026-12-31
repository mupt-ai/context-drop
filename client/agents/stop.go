package agents

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// launchRecord remembers a pane `start` opened for a session, so `stop` can
// close panes Context Drop created and leave panes the user opened alone.
// The session's process is part of the key: pane IDs (tmux "%3") are reused
// after a restart, and a resumed session keeps its ID but not its process.
type launchRecord struct {
	Session  string    `json:"session"`
	Agent    string    `json:"agent,omitempty"`
	PID      int       `json:"pid,omitempty"`
	Started  time.Time `json:"started,omitempty"`
	Mux      string    `json:"mux"`
	Pane     string    `json:"pane"`
	Scope    string    `json:"scope,omitempty"`
	RepoRoot string    `json:"repo_root,omitempty"`
	Worktree string    `json:"worktree,omitempty"`
	At       time.Time `json:"at"`
	// StartedBy is the agent the start was for, when an agent asked for it (Starter): a session here, or
	// an org ID for one elsewhere. StarterPID and StarterStarted are that session's process here, which
	// tells when the agent has outlived its starter (Reaper).
	StartedBy      string    `json:"started_by,omitempty"`
	StarterPID     int       `json:"starter_pid,omitempty"`
	StarterStarted time.Time `json:"starter_started,omitempty"`
}

// maxLaunchRecords bounds old pane records, but never evicts an existing owned checkout.
const maxLaunchRecords = 500

func (e *Env) launchesPath() string { return filepath.Join(e.ContextDropHome(), "launched.json") }

func (e *Env) launchIdentity(s Session, at Location) launchRecord {
	r := launchRecord{Session: s.ID, Agent: s.Agent, PID: s.PID, Mux: at.Mux, Pane: at.Pane, Scope: at.scope, At: time.Now()}
	if s.PID > 0 {
		if p, ok := e.Alive(context.Background(), s.PID); ok {
			r.Started = p.Start
		}
	}
	return r
}

func (e *Env) saveLaunch(r launchRecord) error {
	var records []launchRecord
	return updateJSON(e.launchesPath(), &records, func() (bool, error) {
		records = append(records, r)
		if len(records) > maxLaunchRecords {
			i := slices.IndexFunc(records, func(r launchRecord) bool {
				if r.Worktree == "" {
					return true
				}
				_, err := os.Lstat(r.Worktree)
				return os.IsNotExist(err)
			})
			if i >= 0 {
				records = slices.Delete(records, i, i+1)
			}
		}
		return true, nil
	})
}

// bindLaunch upgrades the pending record instead of appending a second claim.
// A concurrent stop may already have claimed it by its pane and cwd.
func (e *Env) bindLaunch(s Session, at Location, w checkout) error {
	r := e.launchIdentity(s, at)
	r.RepoRoot, r.Worktree = w.root, w.Worktree
	var records []launchRecord
	return updateJSON(e.launchesPath(), &records, func() (bool, error) {
		for i, old := range records {
			if old.Session == "" && old.Worktree == r.Worktree && old.Mux == r.Mux && old.Pane == r.Pane && old.Scope == r.Scope {
				r.StartedBy, r.StarterPID, r.StarterStarted = old.StartedBy, old.StarterPID, old.StarterStarted
				records[i] = r
				return true, nil
			}
		}
		return false, fmt.Errorf("pending launch record for %s no longer exists", w.Worktree)
	})
}

type launchClaim struct {
	original launchRecord
	cleanup  launchRecord // A worktree record without pane-closing authority.
}

func (r launchRecord) processExited(procs map[int]Process) bool {
	p, alive := procs[r.PID]
	return !alive || (!r.Started.IsZero() && !p.Start.IsZero() && !p.Start.Equal(r.Started))
}

func (r launchRecord) matchesProcess(s Session, proc Process) bool {
	return s.PID > 0 && r.Session != "" && r.Session == s.ID && r.Agent == s.Agent &&
		r.PID == s.PID && !r.Started.IsZero() && r.Started.Equal(proc.Start)
}

// Pi can acquire a session file after launch. Only accept a change from
// the provisional ID derived from this exact live process, never another file.
func (r launchRecord) matchesOwnLaunch(s Session, proc Process) bool {
	if r.Session != s.ID && s.Agent == agentapi.Pi {
		s.ID = agentapi.MakeID(agentapi.Pi, fmt.Sprintf("pid-%d-%d", s.PID, proc.Start.Unix()))
	}
	return r.matchesProcess(s, proc)
}

// takeLaunch atomically claims the pane but keeps worktree ownership on disk.
// A failed journal read/write must never be mistaken for a missing record.
func (e *Env) takeLaunch(ctx context.Context, s Session, opts StopOptions, proc Process, alive bool) (claim launchClaim, ok bool, err error) {
	var records []launchRecord
	var here Location
	var located, looked bool
	inPane := func(r launchRecord) bool {
		if !looked {
			looked = true
			here, located = locate(ctx, e, s.PID, s.TTY)
		}
		return located && here.Mux == r.Mux && here.Pane == r.Pane && (r.Scope == "" || here.scope == r.Scope)
	}
	err = updateJSON(e.launchesPath(), &records, func() (bool, error) {
		for i, r := range records {
			if opts.StartedBy != "" && (!alive || r.StartedBy != opts.StartedBy || !r.matchesOwnLaunch(s, proc) || r.Pane == "" || !inPane(r)) {
				continue
			}
			if !alive && r.Worktree != "" {
				if !opts.RemoveWorktree || !r.matchesProcess(s, proc) {
					continue
				}
			} else if !alive && opts.RemoveWorktree && s.PID > 0 {
				continue // Do not close a pane based on a dead process with no worktree to clean up.
			} else if r.Session == "" { // Pending: cwd alone would let a different pane claim ownership.
				if r.Worktree == "" || r.Agent != s.Agent || !alive || s.Cwd == "" {
					continue
				}
				cwd, err := filepath.EvalSymlinks(s.Cwd)
				if err != nil {
					continue
				}
				if _, inside := relativeInside(r.Worktree, cwd); !inside || !inPane(r) {
					continue
				}
			} else {
				sameProcess := r.PID == s.PID && (r.Started.IsZero() || (alive && proc.Start.Equal(r.Started)))
				if !sameProcess {
					continue
				}
				if r.Session != s.ID {
					// Pi can replace its session ID while the same process runs.
					// After closing the pane, only a positive process identity proves a rename.
					if r.Agent != agentapi.Pi || s.Agent != agentapi.Pi || !alive ||
						(r.Pane != "" && !inPane(r)) || (r.Pane == "" && r.Started.IsZero()) {
						continue
					}
				}
			}
			if opts.RemoveWorktree && !opts.Force {
				if err := checkClean(ctx, e, r, alive); err != nil {
					return false, err
				}
			}
			claim.original, ok = r, true
			if r.Worktree == "" {
				records = slices.Delete(records, i, i+1)
				return true, nil
			}
			claim.cleanup = r
			if r.Pane == "" {
				return false, nil // Ownership remains; retry cleanup without rewriting its identity.
			}
			// The pane is about to be closed: what is left is the checkout alone.
			claim.cleanup.Mux, claim.cleanup.Pane, claim.cleanup.Scope = "", "", ""
			if alive {
				claim.cleanup.Session, claim.cleanup.PID = s.ID, s.PID
				claim.cleanup.Started = proc.Start
			}
			records[i] = claim.cleanup
			return claim.cleanup != r, nil
		}
		return false, nil
	})
	return
}

// updateCleanup changes only the cleanup record for this launch. If another
// stop already finished it, there is nothing to update or remove.
func (e *Env) updateCleanup(r launchRecord, edit func(*[]launchRecord, int) error) error {
	var records []launchRecord
	return updateJSON(e.launchesPath(), &records, func() (bool, error) {
		for i, old := range records {
			if old.Worktree == r.Worktree && old.Pane == "" && old.At.Equal(r.At) {
				return true, edit(&records, i)
			}
		}
		return false, nil
	})
}

func (c launchClaim) restorePane(e *Env) error {
	if c.cleanup.Worktree == "" {
		return e.saveLaunch(c.original)
	}
	return e.updateCleanup(c.cleanup, func(records *[]launchRecord, i int) error {
		(*records)[i] = c.original
		return nil
	})
}

// StopAction holds the outcome and, for a managed worktree, cleanup ownership.
// Unless Exited is set, the caller must observe the session end before
// finishing the worktree.
type StopAction struct {
	How    string
	Exited bool // The resolved session's process was already gone; no pane or signal was needed.
	record launchRecord
}

// Ended checks the fresh discovery scan, including the original process for
// worktrees: Pi can change IDs without exiting, and discovery can miss a
// session if it could not read the process table.
func (a StopAction) Ended(ctx context.Context, scan *Env, idx Index, id string) (bool, error) {
	r := a.record
	if _, err := idx.Resolve(id); !errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if r.Worktree == "" || r.PID <= 0 {
		return true, nil
	}
	procs, err := scan.Procs(ctx)
	if err != nil {
		return false, err
	}
	return r.processExited(procs), nil
}

// FinishWorktree drops the cleanup record after an observed exit. If requested,
// it first removes the recorded checkout. A failure leaves ownership intact.
func (a StopAction) FinishWorktree(ctx context.Context, e *Env, remove, force bool) (path string, err error) {
	r := a.record
	if r.Worktree == "" {
		return "", nil
	}
	err = e.updateCleanup(r, func(records *[]launchRecord, i int) error {
		if remove {
			var err error
			path, err = removeCheckout(ctx, e, r.RepoRoot, r.Worktree, force)
			if err != nil {
				return err
			}
		}
		*records = slices.Delete(*records, i, i+1)
		return nil
	})
	return
}

type StopOptions struct {
	RemoveWorktree, Force bool
	// StartedBy restricts a scoped stop to an exact, live launch by this hire.
	StartedBy string
}

// Stop ends a session. A session in a pane that `start` opened for it has
// that pane closed, found from the launch record even when the session's
// process does not lead to it (OpenCode, a Codex app-server thread). Any
// other session gets SIGTERM, so a pane the user opened keeps its shell.
// Processes that serve several sessions (a Codex app-server, `opencode
// serve`) are never signalled. A T3 Code thread that Context Drop started is
// forgotten too, so it does not stay listed; with no process, that is all
// there is to do. It returns what it did.
func Stop(ctx context.Context, env *Env, s Session, opts StopOptions) (StopAction, error) {
	var action StopAction
	if opts.StartedBy != "" && (opts.Force || opts.RemoveWorktree || s.Status != agentapi.StatusIdle || asleep(s)) {
		return action, agentapi.Errorf("forbidden", "only idle launches can be stopped without force or cleanup")
	}
	if s.Subagent {
		return action, fmt.Errorf("%s is a subagent; stop its parent %s instead", s.ID, s.ParentID)
	}
	if asleep(s) {
		// Nothing runs it; all Context Drop holds is the way to wake it.
		if err := env.forgetThread(s.ID); err != nil {
			return action, err
		}
		action.How = fmt.Sprintf("forgot %s thread %s; it stays in the app", AppLabel(s.App), s.HostThread)
		return action, nil
	}
	proc, alive, err := stopProcess(ctx, env, s, opts.RemoveWorktree)
	if err != nil {
		return action, err
	}
	if claim, ok, err := env.takeLaunch(ctx, s, opts, proc, alive); err != nil {
		return action, err
	} else if ok {
		r := claim.original
		action.record = claim.cleanup
		if !alive && claim.cleanup.Worktree != "" {
			action.How, action.Exited = "process already exited", true
			return action, nil
		}
		if r.Pane != "" {
			at := Location{Mux: r.Mux, Pane: r.Pane, scope: r.Scope}
			m, err := muxFor(at.Mux)
			if err != nil {
				return StopAction{}, errors.Join(err, claim.restorePane(env))
			}
			if err := m.close(ctx, env, at); err != nil {
				// A failed or interrupted close may have reached the mux. For a
				// worktree, restore pane authority only if the session is still there.
				if r.Worktree == "" || stillInPane(ctx, env, m, claim.cleanup, at) {
					err = errors.Join(err, claim.restorePane(env))
				}
				return StopAction{}, err
			}
			action.How = "closed " + at.describe()
			return action, nil
		}
	}

	if opts.StartedBy != "" {
		return action, agentapi.Errorf("forbidden", "cannot verify this hire launched the session in this pane")
	}
	if !alive {
		return action, fmt.Errorf("%s has no running process to stop", s.ID)
	}
	if s.daemonPID == 0 && SharedServer(proc.Command) {
		return action, fmt.Errorf("%s is served by a shared process (pid %d, %s) that other sessions use; close its terminal instead",
			s.ID, proc.PID, oneLine(proc.Command, 60))
	}
	if env.Signal == nil {
		return action, fmt.Errorf("cannot signal processes here")
	}
	if s.HostThread != "" {
		// Forget the thread before its agent ends, or the session would be listed again, asleep, the
		// moment it does. Only now, when nothing else can refuse the stop.
		if err := env.forgetThread(s.ID); err != nil {
			return action, err
		}
	}
	if err := env.Signal(proc.PID, syscall.SIGTERM); err != nil {
		if s.HostThread != "" {
			_ = env.rememberThread(s) // not stopped, so still reachable
		}
		return action, fmt.Errorf("signal %s (pid %d): %w", s.ID, proc.PID, err)
	}
	action.How = fmt.Sprintf("sent SIGTERM to %s (pid %d)", commandBase(proc.Command), proc.PID)
	return action, nil
}

// For worktree cleanup, recheck the process table after discovery. A failed
// read is not evidence of exit, and a reused PID must not be signalled.
func stopProcess(ctx context.Context, e *Env, s Session, remove bool) (Process, bool, error) {
	if !remove || s.PID <= 0 {
		p, wasAlive := e.Alive(ctx, s.PID)
		return p, wasAlive, nil
	}
	snapshot, err := e.Procs(ctx)
	if err != nil {
		return Process{}, false, fmt.Errorf("cannot check process %d: %w", s.PID, err)
	}
	p, wasAlive := snapshot[s.PID]
	procs, err := e.FreshProcs(ctx)
	if err != nil {
		return p, false, fmt.Errorf("cannot check process %d: %w", s.PID, err)
	}
	if current, alive := procs[s.PID]; alive {
		if !wasAlive || !p.Start.Equal(current.Start) {
			return p, false, fmt.Errorf("process %d changed since discovery; retry with the live session", s.PID)
		}
		return current, true, nil
	}
	if !wasAlive {
		p.Start = s.StartedAt // Only an exact match to the recorded process start can prove ownership.
	}
	return p, false, nil
}

func stillInPane(ctx context.Context, e *Env, m multiplexer, r launchRecord, at Location) bool {
	if ctx.Err() != nil {
		return false
	}
	// The original Env has pre-stop snapshots of both processes and panes.
	scan := &Env{Run: e.Run, Getenv: e.Getenv, Processes: e.Processes}
	p, alive := scan.Alive(ctx, r.PID)
	if !alive || !p.Start.Equal(r.Started) {
		return false
	}
	here, ok := m.locate(ctx, scan, r.PID, p.TTY)
	return ok && here.Pane == at.Pane && (at.scope == "" || here.scope == at.scope)
}

// SharedServer reports whether a command line is a server that runs several sessions in one process, such as
// a Codex app-server.
func SharedServer(command string) bool {
	f := strings.Fields(command)
	for i, w := range f {
		if i > 0 && (w == "app-server" || w == "serve") {
			return true
		}
	}
	return false
}
