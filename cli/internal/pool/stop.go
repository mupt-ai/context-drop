package pool

import (
	"context"
	"errors"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
)

// CallStop is the call that stops an agent on a daemon. A daemon from before it answers unsupported.
const CallStop = "stop"
const CallStopWorktree = "stop_worktree"

func StopCall(remove bool) string {
	if remove {
		return CallStopWorktree
	}
	return CallStop
}

// StopWait is how long a machine waits for an agent it stopped to end when the caller names no time, and
// MaxStopTimeout the longest a caller may name.
const (
	StopWait       = 10 * time.Second
	MaxStopTimeout = 2 * time.Minute
)

// StopWaitFor is how long the server waits for a machine to stop an agent that gets timeout to end.
func StopWaitFor(timeout *time.Duration) time.Duration {
	return stopTimeout(timeout) + 30*time.Second
}

// stopTimeout is how long an agent gets to end: the time named, within MaxStopTimeout, or StopWait.
func stopTimeout(timeout *time.Duration) time.Duration {
	if timeout == nil {
		return StopWait
	}
	return min(max(*timeout, 0), MaxStopTimeout)
}

// StopRequest is the input of `stop`: agents to stop on other machines.
type StopRequest struct {
	// Target is one agent by its org ID, or the top-level agents of one Machine, narrowed by Kind and
	// Cwd. A group never reaches past one machine.
	Target Selector `json:"target"`
	// Force also stops an agent that is working or blocked.
	Force          bool `json:"force,omitempty"`
	RemoveWorktree bool `json:"remove_worktree,omitempty"`
	// Timeout is how long each machine waits for its agent to end, up to MaxStopTimeout; nil is StopWait.
	// Zero, as a local `stop --timeout 0`, looks once and does not wait.
	Timeout *time.Duration `json:"timeout,omitempty"`
	// Agent is the stopping agent's session on the calling machine, if an agent stops them. It is never
	// one of a group it stops.
	Agent string `json:"agent,omitempty"`
}

// StopResult is one agent's outcome.
type StopResult struct {
	ID string `json:"id"`
	// How is what the machine did: closed the pane it started the agent in, or sent SIGTERM.
	How string `json:"how,omitempty"`
	// Stopped says the agent ended within the timeout. False with How set means it was stopped as How
	// says, but was still running when the wait ended.
	Stopped         bool   `json:"stopped"`
	Error           *Error `json:"error,omitempty"`
	WorktreeRemoved string `json:"worktree_removed,omitempty"`
	WorktreeError   string `json:"worktree_error,omitempty"`
}

// Cleanup records a separate outcome: failure to remove a checkout does not undo a stop.
func (r *StopResult) Cleanup(ctx context.Context, e *agents.Env, action agents.StopAction, force bool) {
	path, err := action.RemoveWorktree(ctx, e, force)
	if err != nil {
		r.WorktreeError = err.Error()
	} else {
		r.WorktreeRemoved = path
	}
}
func (r StopResult) CleanupText() string {
	if r.WorktreeError != "" {
		return " Worktree kept: " + r.WorktreeError
	}
	if r.WorktreeRemoved != "" {
		return " Removed worktree " + r.WorktreeRemoved + "."
	}
	return ""
}

// StopResponse is what `stop` returns.
type StopResponse struct {
	Results []StopResult `json:"results"`
}

// LocalStop is the input of a "stop" call to a daemon.
type LocalStop struct {
	ID             string         `json:"id"`
	RemoveWorktree bool           `json:"remove_worktree,omitempty"`
	Force          bool           `json:"force,omitempty"`
	Timeout        *time.Duration `json:"timeout,omitempty"`
	// Origin is who asked for it, which the daemon accepts or refuses as it does a start.
	Origin *Origin `json:"origin,omitempty"`
}

// Stopper is the optional part of a Local that stops agents.
type Stopper interface {
	Stop(ctx context.Context, in LocalStop) (StopResult, error)
}

// Stop stops a shared agent here, if the machine that asks is one this machine lets start agents: whoever
// may start an agent may end one, and nobody else.
func (s Shared) Stop(ctx context.Context, in LocalStop) (StopResult, error) {
	if err := s.starts(in.Origin, "stop"); err != nil {
		return StopResult{}, err
	}
	if err := s.admit(ctx, in.ID); err != nil {
		return StopResult{}, err
	}
	stopper, ok := s.Local.(Stopper)
	if !ok {
		return StopResult{}, Errorf("unsupported", "%s cannot stop agents", s.Machine)
	}
	return stopper.Stop(ctx, in)
}

// stopPoll is how often Stop looks for a stopped agent to be gone.
var stopPoll = 250 * time.Millisecond

// Stop stops a session on this machine as `cdrop stop` does there, and waits for it to end. A session
// that is working or blocked is refused without Force, and a subagent always.
func (m Machine) Stop(ctx context.Context, in LocalStop) (StopResult, error) {
	env, _, idx, err := m.discover(ctx)
	if err != nil {
		return StopResult{}, err
	}
	s, err := resolve(idx, in.ID)
	if err != nil {
		return StopResult{}, err
	}
	out := StopResult{ID: m.Name + "/" + s.ID}
	if !in.Force && (s.Status == agents.StatusWorking || s.Status == agents.StatusBlocked) {
		return out, Errorf("busy", "is %s; pass --force to stop it anyway", s.Status)
	}
	action, err := agents.Stop(ctx, env, s, agents.StopOptions{RemoveWorktree: in.RemoveWorktree, Force: in.Force})
	out.How = action.How
	if err != nil {
		return out, Errorf("stop_failed", "%v", err)
	}
	deadline := time.Now().Add(stopTimeout(in.Timeout))
	for {
		_, _, idx, err := m.discover(ctx)
		if err != nil {
			return out, err
		}
		if _, err := idx.Resolve(s.ID); errors.Is(err, agents.ErrNotFound) {
			out.Stopped = true
			if in.RemoveWorktree {
				out.Cleanup(ctx, env, action, in.Force)
			}
			return out, nil
		}
		if time.Now().After(deadline) {
			return out, nil
		}
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-time.After(stopPoll):
		}
	}
}
