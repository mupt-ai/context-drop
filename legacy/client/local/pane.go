package local

import (
	"context"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/agents"
)

func (s Shared) Peek(ctx context.Context, in agentapi.PeekRequest) (agentapi.PeekResult, error) {
	if err := s.admit(ctx, in.ID); err != nil {
		return agentapi.PeekResult{}, err
	}
	p, ok := s.Local.(agentapi.PaneControl)
	if !ok {
		return agentapi.PeekResult{}, agentapi.Errorf("unsupported", "%s cannot read agent screens", s.Machine)
	}
	return p.Peek(ctx, in)
}

func (s Shared) Keys(ctx context.Context, in agentapi.LocalKeys) error {
	if err := agentapi.ValidatePaneKey(in.Key); err != nil {
		return agentapi.Errorf("bad_request", "%v", err)
	}
	if err := s.authorizeStart(in.Origin, "send keys to"); err != nil {
		return err
	}
	if err := s.admit(ctx, in.ID); err != nil {
		return err
	}
	p, ok := s.Local.(agentapi.PaneControl)
	if !ok {
		return agentapi.Errorf("unsupported", "%s cannot send keys to agents", s.Machine)
	}
	return p.Keys(ctx, in)
}

// paneSession takes a new snapshot: a previous report may still list an agent whose pane has since
// gone to a different process. Match only the exact registered ID, never a pane or a prefix.
func (m Machine) paneSession(ctx context.Context, id string) (*agents.Env, agents.Session, error) {
	if !agentapi.ValidSessionID(id) {
		return nil, agents.Session{}, agentapi.Errorf("bad_request", "expected an exact local coding agent ID")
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
			return nil, agents.Session{}, agentapi.Errorf("no_pane", "%s shares its terminal with another session", id)
		}
	}
	return env, s, nil
}

func (m Machine) Peek(ctx context.Context, in agentapi.PeekRequest) (agentapi.PeekResult, error) {
	env, s, err := m.paneSession(ctx, in.ID)
	if err != nil {
		return agentapi.PeekResult{}, err
	}
	screen, err := agents.Peek(ctx, env, s, in.Lines.Count())
	return agentapi.PeekResult{Screen: screen}, err
}

func (m Machine) Keys(ctx context.Context, in agentapi.LocalKeys) error {
	if err := agentapi.ValidatePaneKey(in.Key); err != nil {
		return agentapi.Errorf("bad_request", "%v", err)
	}
	env, s, err := m.paneSession(ctx, in.ID)
	if err != nil {
		return err
	}
	return agents.Press(ctx, env, s, in.Key)
}
