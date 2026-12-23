package pool

import (
	"context"
	"encoding/json"
	"fmt"

	"contextdrop.dev/context-drop/internal/agents"
)

const (
	CallPeek = "peek"
	CallKeys = "keys"
)

// PeekLines is zero when omitted. An explicitly supplied count must be in range.
type PeekLines int

func (n PeekLines) count() int {
	if n == 0 {
		return agents.DefaultPeekLines
	}
	return int(n)
}

func (n *PeekLines) UnmarshalJSON(raw []byte) error {
	var lines int
	if err := json.Unmarshal(raw, &lines); err != nil || lines < 1 || lines > agents.MaxPeekLines {
		return fmt.Errorf("lines must be an integer between 1 and %d", agents.MaxPeekLines)
	}
	*n = PeekLines(lines)
	return nil
}

type PeekRequest struct {
	ID    string    `json:"id"`
	Lines PeekLines `json:"lines,omitempty"`
}

type PeekResult struct {
	Screen string `json:"screen"`
}

type KeysRequest struct {
	ID  string `json:"id"`
	Key string `json:"key"`
}

type LocalKeys struct {
	KeysRequest
	Origin *Origin `json:"origin,omitempty"`
}

// PaneControl is optional. Older machines and server-hosted agents may have no terminal tools.
type PaneControl interface {
	Peek(context.Context, PeekRequest) (PeekResult, error)
	Keys(context.Context, LocalKeys) error
}

func (s Shared) Peek(ctx context.Context, in PeekRequest) (PeekResult, error) {
	if err := s.admit(ctx, in.ID); err != nil {
		return PeekResult{}, err
	}
	p, ok := s.Local.(PaneControl)
	if !ok {
		return PeekResult{}, Errorf("unsupported", "%s cannot read agent screens", s.Machine)
	}
	return p.Peek(ctx, in)
}

func (s Shared) Keys(ctx context.Context, in LocalKeys) error {
	if err := agents.ValidatePaneKey(in.Key); err != nil {
		return Errorf("bad_request", "%v", err)
	}
	if err := s.starts(in.Origin, "send keys to"); err != nil {
		return err
	}
	if err := s.admit(ctx, in.ID); err != nil {
		return err
	}
	p, ok := s.Local.(PaneControl)
	if !ok {
		return Errorf("unsupported", "%s cannot send keys to agents", s.Machine)
	}
	return p.Keys(ctx, in)
}

// paneSession takes a new snapshot: a previous report may still list an agent whose pane has since
// gone to a different process. Match only the exact registered ID, never a pane or a prefix.
func (m Machine) paneSession(ctx context.Context, id string) (*agents.Env, agents.Session, error) {
	if !ValidSessionID(id) {
		return nil, agents.Session{}, Errorf("bad_request", "expected an exact local coding agent ID")
	}
	env, _, idx, err := m.discover(ctx)
	if err != nil {
		return nil, agents.Session{}, err
	}
	s, err := resolve(idx, id)
	if err != nil {
		return nil, agents.Session{}, err
	}
	if !Task(ctx).Allows(s.Group) {
		return nil, agents.Session{}, Errorf("not_found", "no live agent %s", id)
	}
	for _, other := range idx.Sessions {
		if other.ID == id || other.Subagent {
			continue
		}
		if (s.PID > 0 && other.PID == s.PID) || (s.TTY != "" && other.TTY == s.TTY) {
			return nil, agents.Session{}, Errorf("no_pane", "%s shares its terminal with another session", id)
		}
	}
	return env, s, nil
}

func (m Machine) Peek(ctx context.Context, in PeekRequest) (PeekResult, error) {
	env, s, err := m.paneSession(ctx, in.ID)
	if err != nil {
		return PeekResult{}, err
	}
	screen, err := agents.Peek(ctx, env, s, in.Lines.count())
	return PeekResult{Screen: screen}, err
}

func (m Machine) Keys(ctx context.Context, in LocalKeys) error {
	if err := agents.ValidatePaneKey(in.Key); err != nil {
		return Errorf("bad_request", "%v", err)
	}
	env, s, err := m.paneSession(ctx, in.ID)
	if err != nil {
		return err
	}
	return agents.Press(ctx, env, s, in.Key)
}
