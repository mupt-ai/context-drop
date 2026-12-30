package local

import (
	"context"
	"errors"

	"contextdrop.dev/context-drop/client/agents"
	"contextdrop.dev/context-drop/core/pool"
)

// decides refuses anyone but the machine's owner: saying yes to an agent runs things there.
func (s Shared) decides(o *pool.Origin) (pool.Approver, error) {
	if o == nil || !o.SameOwner {
		return nil, pool.Errorf("forbidden", "only %s's owner can answer its agents' prompts", s.Machine)
	}
	a, ok := s.Local.(pool.Approver)
	if !ok {
		return nil, pool.Errorf("unsupported", "%s cannot answer agents' prompts", s.Machine)
	}
	return a, nil
}

func (s Shared) Approvals(ctx context.Context, in pool.LocalApprovals) (pool.ApprovalsResult, error) {
	a, err := s.decides(in.Origin)
	if err != nil {
		return pool.ApprovalsResult{}, err
	}
	if in.Session != "" {
		if err := s.admit(ctx, in.Session); err != nil {
			return pool.ApprovalsResult{}, err
		}
	}
	out, err := a.Approvals(ctx, in)
	if err != nil {
		return out, err
	}
	shared := out.Approvals[:0]
	for _, x := range out.Approvals {
		if s.admit(ctx, x.Session) == nil {
			shared = append(shared, x)
		}
	}
	out.Approvals = shared
	return out, nil
}

func (s Shared) Decide(ctx context.Context, in pool.LocalDecide) error {
	a, err := s.decides(in.Origin)
	if err != nil {
		return err
	}
	if err := s.admit(ctx, in.ID); err != nil {
		return err
	}
	return a.Decide(ctx, in)
}

func mayBeAsking(s agents.Session) bool {
	return s.Status == pool.StatusBlocked || s.Agent == pool.Codex && s.Status == pool.StatusWorking
}

// Approvals looks at the screen of each agent that may be waiting. Codex says it is working while it asks.
func (m Machine) Approvals(ctx context.Context, in pool.LocalApprovals) (pool.ApprovalsResult, error) {
	env, _, idx, err := m.discover(ctx)
	if err != nil {
		return pool.ApprovalsResult{}, err
	}
	out := pool.ApprovalsResult{Approvals: []pool.AgentApproval{}}
	for _, s := range idx.Sessions {
		if in.Session != "" && s.ID != in.Session {
			continue
		}
		if !mayBeAsking(s) {
			continue
		}
		// One agent that cannot be read leaves the others to be answered.
		a, err := agents.PendingApproval(ctx, env, s)
		if err != nil && in.Session != "" {
			if errors.Is(err, agents.ErrNotAsking) {
				return out, pool.Errorf(pool.CodeNotAsking, "prompt unavailable")
			}
			return out, err
		}
		if err == nil && a != nil {
			out.Approvals = append(out.Approvals, pool.AgentApproval{Session: s.ID, Asking: a.ID, Prompt: a.Prompt})
		}
	}
	return out, nil
}

func (m Machine) Decide(ctx context.Context, in pool.LocalDecide) error {
	env, _, idx, err := m.discover(ctx)
	if err != nil {
		return err
	}
	s, err := resolve(idx, in.ID)
	if err != nil {
		return err
	}
	if s.ID != in.ID || !mayBeAsking(s) {
		return pool.Errorf(pool.CodeNotAsking, "the agent moved on")
	}
	switch err := agents.Decide(ctx, env, s, in.Asking, in.Allow, in.Reason); {
	case errors.Is(err, agents.ErrNotAsking):
		return pool.Errorf(pool.CodeNotAsking, "it was already answered, or the agent moved on")
	case errors.Is(err, agents.ErrReasonNotSent):
		return pool.Errorf("reason_not_sent", "%v", err)
	default:
		return err
	}
}
