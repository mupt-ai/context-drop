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
}

// maxLaunchRecords bounds old pane records, but never evicts an existing owned checkout.
const maxLaunchRecords = 500

func (e *Env) launchesPath() string { return filepath.Join(e.ContextDropHome(), "launched.json") }

// recordLaunch notes that the session runs in a pane `start` opened.
func (e *Env) recordLaunch(s Session, at Location) error {
	return e.saveLaunch(e.launchIdentity(s, at))
}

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
				records[i] = r
				return true, nil
			}
		}
		return false, fmt.Errorf("pending launch record for %s no longer exists", w.Worktree)
	})
}

// takeLaunch claims the entire record before closing anything. A failed journal
// read/write must never be mistaken for a missing record and a license to signal.
func (e *Env) takeLaunch(ctx context.Context, s Session, requireClean bool) (found launchRecord, ok bool, err error) {
	var records []launchRecord
	proc, alive := e.Alive(ctx, s.PID)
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
			if r.Session == "" { // Pending: cwd alone would let a different pane claim ownership.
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
				if !sameProcess || r.Session != s.ID && !(r.Agent == Pi && s.Agent == Pi && r.PID > 0 && alive && inPane(r)) {
					continue
				}
			}
			if requireClean {
				if err := checkClean(ctx, e, r); err != nil {
					return false, err
				}
			}
			found, ok = r, true
			records = slices.Delete(records, i, i+1)
			return true, nil
		}
		return false, nil
	})
	return
}

// StopAction holds the outcome and (only for an owned pane) its checkout. The
// caller waits for the session to end before exercising that cleanup authority.
type StopAction struct {
	How    string
	record launchRecord
}

func (a StopAction) RemoveWorktree(ctx context.Context, e *Env, force bool) (string, error) {
	return removeCheckout(ctx, e, a.record.RepoRoot, a.record.Worktree, force)
}

type StopOptions struct{ RemoveWorktree, Force bool }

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
	if r, ok, err := env.takeLaunch(ctx, s, opts.RemoveWorktree && !opts.Force); err != nil {
		return action, err
	} else if ok {
		at := Location{Mux: r.Mux, Pane: r.Pane, scope: r.Scope}
		m, err := muxFor(at.Mux)
		if err != nil {
			return action, errors.Join(err, env.saveLaunch(r))
		}
		if err := m.close(ctx, env, at); err != nil {
			return action, errors.Join(err, env.saveLaunch(r))
		}
		return StopAction{How: "closed " + at.describe(), record: r}, nil
	}
	proc, ok := env.Alive(ctx, s.PID)
	if !ok {
		return action, fmt.Errorf("%s has no running process to stop", s.ID)
	}
	if s.daemonPID == 0 && sharedServer(proc.Command) {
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

func sharedServer(command string) bool {
	f := strings.Fields(command)
	for i, w := range f {
		if i > 0 && (w == "app-server" || w == "serve") {
			return true
		}
	}
	return false
}
