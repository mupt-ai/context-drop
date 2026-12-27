package local

import (
	"context"
	"errors"

	"contextdrop.dev/context-drop/client/agents"
	"contextdrop.dev/context-drop/core/pool"
)

func (s Shared) Peek(ctx context.Context, in pool.PeekRequest) (pool.PeekResult, error) {
	if err := s.admit(ctx, in.ID); err != nil {
		return pool.PeekResult{}, err
	}
	p, ok := s.Local.(pool.PaneControl)
	if !ok {
		return pool.PeekResult{}, pool.Errorf("unsupported", "%s cannot read agent screens", s.Machine)
	}
	return p.Peek(ctx, in)
}

func (s Shared) Keys(ctx context.Context, in pool.LocalKeys) error {
	if err := pool.ValidatePaneKey(in.Key); err != nil {
		return pool.Errorf("bad_request", "%v", err)
	}
	if err := s.authorizeStart(in.Origin, "send keys to"); err != nil {
		return err
	}
	if err := s.admit(ctx, in.ID); err != nil {
		return err
	}
	p, ok := s.Local.(pool.PaneControl)
	if !ok {
		return pool.Errorf("unsupported", "%s cannot send keys to agents", s.Machine)
	}
	return p.Keys(ctx, in)
}

// paneSession takes a new snapshot: a previous report may still list an agent whose pane has since
// gone to a different process. Match only the exact registered ID, never a pane or a prefix.
func (m Machine) paneSession(ctx context.Context, id string) (*agents.Env, agents.Session, error) {
	if !pool.ValidSessionID(id) {
		return nil, agents.Session{}, pool.Errorf("bad_request", "expected an exact local coding agent ID")
	}
	env, _, idx, err := m.discover(ctx)
	if err != nil {
		return nil, agents.Session{}, err
	}
	s, err := resolve(idx, id)
	if err != nil {
		return nil, agents.Session{}, err
	}
	for _, other := range idx.Sessions {
		if other.ID == id || other.Subagent {
			continue
		}
		if (s.PID > 0 && other.PID == s.PID) || (s.TTY != "" && other.TTY == s.TTY) {
			return nil, agents.Session{}, pool.Errorf("no_pane", "%s shares its terminal with another session", id)
		}
	}
	return env, s, nil
}

func (m Machine) Peek(ctx context.Context, in pool.PeekRequest) (pool.PeekResult, error) {
	env, s, err := m.paneSession(ctx, in.ID)
	if err != nil {
		return pool.PeekResult{}, err
	}
	screen, err := agents.Peek(ctx, env, s, in.Lines.Count())
	return pool.PeekResult{Screen: screen}, err
}

func (m Machine) Keys(ctx context.Context, in pool.LocalKeys) error {
	if err := pool.ValidatePaneKey(in.Key); err != nil {
		return pool.Errorf("bad_request", "%v", err)
	}
	env, s, err := m.paneSession(ctx, in.ID)
	if err != nil {
		return err
	}
	return agents.Press(ctx, env, s, in.Key)
}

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

// Approvals looks at the screen of each agent that may be waiting. Codex says it is working while it asks.
func (m Machine) Approvals(ctx context.Context, _ pool.LocalApprovals) (pool.ApprovalsResult, error) {
	env, _, idx, err := m.discover(ctx)
	if err != nil {
		return pool.ApprovalsResult{}, err
	}
	out := pool.ApprovalsResult{Approvals: []pool.AgentApproval{}}
	for _, s := range idx.Sessions {
		if s.Status != pool.StatusBlocked && (s.Agent != pool.Codex || s.Status != pool.StatusWorking) {
			continue
		}
		// One agent that cannot be read leaves the others to be answered.
		if a, err := agents.PendingApproval(ctx, env, s); err == nil && a != nil {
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
	switch err := agents.Decide(ctx, env, s, in.Asking, in.Allow, in.Reason); {
	case errors.Is(err, agents.ErrNotAsking):
		return pool.Errorf(pool.CodeNotAsking, "it was already answered, or the agent moved on")
	case errors.Is(err, agents.ErrReasonNotSent):
		return pool.Errorf("reason_not_sent", "%v", err)
	default:
		return err
	}
}
