package agentapi

import (
	"context"
	"time"
)

// CodeUncommitted is the code of an Error for an agent not stopped, since its worktree has work that is not
// committed.
const CodeUncommitted = "uncommitted"

// CallStop stops an agent on a daemon.
const CallStop = "stop"

// CallHireStop keeps scoped stops off the general stop path, including on older daemons.
const CallHireStop = "hire_stop"

type HireStopper interface {
	StopHire(context.Context, LocalStop) (StopResult, error)
}

// StopWait is how long a machine waits for an agent it stopped to end when the caller names no time, and
// MaxStopTimeout the longest a caller may name.
const (
	StopWait       = 10 * time.Second
	MaxStopTimeout = 2 * time.Minute
)

// StopWaitFor is how long the server waits for a machine to stop an agent that gets timeout to end.
func StopWaitFor(timeout *time.Duration) time.Duration {
	return StopTimeout(timeout) + 30*time.Second
}

// StopTimeout is how long an agent gets to end: the time named, within MaxStopTimeout, or StopWait.
func StopTimeout(timeout *time.Duration) time.Duration {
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

// CleanupText says what became of the agent's worktree, to follow what was said of the stop; "" for none.
func (r StopResult) CleanupText() string {
	if r.WorktreeRemoved != "" {
		text := " Removed worktree " + r.WorktreeRemoved + "."
		if r.WorktreeError != "" {
			text += " Could not clear launch journal: " + r.WorktreeError
		}
		return text
	}
	if r.WorktreeError != "" {
		return " Worktree kept: " + r.WorktreeError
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
	HireScope *AuthorizedHireStart `json:"hire_scope,omitempty"`
	Origin    *Origin              `json:"origin,omitempty"`
}

// Stopper is the optional part of a Local that stops agents.
type Stopper interface {
	Stop(ctx context.Context, in LocalStop) (StopResult, error)
}
