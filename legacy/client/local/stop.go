package local

import (
	"context"
	"errors"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/agents"
)

// FinishWorktree records in r what became of a stopped agent's worktree, a separate outcome: cleanup failure does not undo a stop.
func FinishWorktree(ctx context.Context, r *agentapi.StopResult, e *agents.Env, action agents.StopAction, remove, force bool) {
	path, err := action.FinishWorktree(ctx, e, remove, force)
	r.WorktreeRemoved = path
	if err != nil {
		r.WorktreeError = err.Error()
	}
}

// Stop stops a shared agent here, if the machine that asks is one this machine lets start agents: whoever
// may start an agent may end one, and nobody else.
func (s Shared) Stop(ctx context.Context, in agentapi.LocalStop) (agentapi.StopResult, error) {
	if err := s.authorizeStart(in.Origin, "stop"); err != nil {
		return agentapi.StopResult{}, err
	}
	in.HireScope = nil
	return s.stop(ctx, in)
}

func (s Shared) StopHire(ctx context.Context, in agentapi.LocalStop) (agentapi.StopResult, error) {
	if err := validateHireStart(in.Origin, in.HireScope); err != nil {
		return agentapi.StopResult{}, err
	}
	if !in.HireScope.StopOwn || in.Force || in.RemoveWorktree {
		return agentapi.StopResult{}, agentapi.Errorf("forbidden", "invalid scoped stop")
	}
	return s.stop(ctx, in)
}

func (s Shared) stop(ctx context.Context, in agentapi.LocalStop) (agentapi.StopResult, error) {
	if err := s.admit(ctx, in.ID); err != nil {
		return agentapi.StopResult{}, err
	}
	stopper, ok := s.Local.(agentapi.Stopper)
	if !ok {
		return agentapi.StopResult{}, agentapi.Errorf("unsupported", "%s cannot stop agents", s.Machine)
	}
	return stopper.Stop(ctx, in)
}

// stopPoll is how often Stop looks for a stopped agent to be gone.
var stopPoll = 250 * time.Millisecond

// Stop stops a session on this machine as `cdrop stop` does there, and waits for it to end. A session
// that is working or blocked is refused without Force, and a subagent always.
func (m Machine) Stop(ctx context.Context, in agentapi.LocalStop) (agentapi.StopResult, error) {
	env, _, idx, err := m.discover(ctx)
	if err != nil {
		return agentapi.StopResult{}, err
	}
	s, err := resolve(idx, in.ID)
	if err != nil {
		return agentapi.StopResult{}, err
	}
	out := agentapi.StopResult{ID: m.Name + "/" + s.ID}
	if in.HireScope != nil && s.Status != agentapi.StatusIdle {
		return out, agentapi.Errorf("busy", "only idle launches can be stopped with scoped access")
	}
	if !in.Force && (s.Status == agentapi.StatusWorking || s.Status == agentapi.StatusBlocked) {
		return out, agentapi.Errorf("busy", "is %s; pass --force to stop it anyway", s.Status)
	}
	opts := agents.StopOptions{RemoveWorktree: in.RemoveWorktree, Force: in.Force}
	if in.HireScope != nil {
		if s.ID != in.ID || in.Origin == nil || !agentapi.IsHireID(in.Origin.Agent) {
			return out, agentapi.Errorf("forbidden", "expected an exact hire launch")
		}
		opts.StartedBy = in.Origin.Agent
	}
	action, err := agents.Stop(ctx, env, s, opts)
	out.How = action.How
	if errors.Is(err, agents.ErrUncommitted) {
		return out, agentapi.Errorf(agentapi.CodeUncommitted, "%v", err)
	}
	if errors.Is(err, agents.ErrLeftUncommitted) {
		// It ended by itself. Only its checkout is left.
		out.How, out.Stopped, out.WorktreeError = "process already exited", true, err.Error()
		return out, nil
	}
	if err != nil {
		return out, agentapi.Errorf("stop_failed", "%v", err)
	}
	if action.Exited {
		out.Stopped = true
		FinishWorktree(ctx, &out, env, action, in.RemoveWorktree, in.Force)
		return out, nil
	}
	deadline := time.Now().Add(agentapi.StopTimeout(in.Timeout))
	for {
		scan, _, idx, err := m.discover(ctx)
		if err != nil {
			return out, err
		}
		ended, err := action.Ended(ctx, scan, idx, s.ID)
		if err != nil {
			return out, err
		}
		if ended {
			out.Stopped = true
			FinishWorktree(ctx, &out, env, action, in.RemoveWorktree, in.Force)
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
