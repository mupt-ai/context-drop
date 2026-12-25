package pool

import (
	"context"
	"errors"

	"contextdrop.dev/context-drop/internal/agents"
)

// The calls that ask a machine what its agents wait to be allowed to do, and answer one. A daemon from
// before them answers unsupported.
const (
	CallApprovals = "approvals"
	CallDecide    = "decide"
)

// CodeNotAsking is the error of a decision on something the agent no longer asks.
const CodeNotAsking = "not_asking"

// AgentApproval is a permission prompt one of a machine's agents waits at for its owner.
type AgentApproval struct {
	Session string `json:"session"`
	Prompt  string `json:"prompt"`
	// Asking names what is asked (agents.Approval.ID).
	Asking string `json:"asking"`
}

type LocalApprovals struct {
	Origin *Origin `json:"origin,omitempty"`
}

type ApprovalsResult struct {
	Approvals []AgentApproval `json:"approvals"`
}

// LocalDecide answers one approval. A reason goes to the agent after a denial.
type LocalDecide struct {
	ID     string  `json:"id"`
	Asking string  `json:"asking"`
	Allow  bool    `json:"allow"`
	Reason string  `json:"reason,omitempty"`
	Origin *Origin `json:"origin,omitempty"`
}

// Approver is optional. Older machines and server-hosted agents have none.
type Approver interface {
	Approvals(context.Context, LocalApprovals) (ApprovalsResult, error)
	Decide(context.Context, LocalDecide) error
}

// decides refuses anyone but the machine's owner: saying yes to an agent runs things there.
func (s Shared) decides(o *Origin) (Approver, error) {
	if o == nil || !o.SameOwner {
		return nil, Errorf("forbidden", "only %s's owner can answer its agents' prompts", s.Machine)
	}
	a, ok := s.Local.(Approver)
	if !ok {
		return nil, Errorf("unsupported", "%s cannot answer agents' prompts", s.Machine)
	}
	return a, nil
}

func (s Shared) Approvals(ctx context.Context, in LocalApprovals) (ApprovalsResult, error) {
	a, err := s.decides(in.Origin)
	if err != nil {
		return ApprovalsResult{}, err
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

func (s Shared) Decide(ctx context.Context, in LocalDecide) error {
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
func (m Machine) Approvals(ctx context.Context, _ LocalApprovals) (ApprovalsResult, error) {
	env, _, idx, err := m.discover(ctx)
	if err != nil {
		return ApprovalsResult{}, err
	}
	out := ApprovalsResult{Approvals: []AgentApproval{}}
	for _, s := range idx.Sessions {
		if s.Status != agents.StatusBlocked && (s.Agent != agents.Codex || s.Status != agents.StatusWorking) {
			continue
		}
		// One agent that cannot be read leaves the others to be answered.
		if a, err := agents.PendingApproval(ctx, env, s); err == nil && a != nil {
			out.Approvals = append(out.Approvals, AgentApproval{Session: s.ID, Asking: a.ID, Prompt: a.Prompt})
		}
	}
	return out, nil
}

func (m Machine) Decide(ctx context.Context, in LocalDecide) error {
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
		return Errorf(CodeNotAsking, "it was already answered, or the agent moved on")
	case errors.Is(err, agents.ErrReasonNotSent):
		// It could not be typed, so it goes as any message does.
		if _, err := m.Send(ctx, LocalSend{ID: in.ID, Text: in.Reason, AsPerson: true}); err != nil {
			return Errorf("reason_not_sent", "%v: %v", agents.ErrReasonNotSent, err)
		}
		return nil
	default:
		return err
	}
}
