package agentapi

import (
	"context"
	"strings"
)

// The calls that ask a machine what its agents wait to be allowed to do, and answer one.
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
	// Asking names what is asked, so that a decision answers that question and no later one.
	Asking string `json:"asking"`
}

type LocalApprovals struct {
	Session string  `json:"session,omitempty"` // limit screen reads to this session when set
	Origin  *Origin `json:"origin,omitempty"`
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

// Approver is optional: server-hosted agents have none.
type Approver interface {
	Approvals(context.Context, LocalApprovals) (ApprovalsResult, error)
	Decide(context.Context, LocalDecide) error
}

// RunsCommand reports whether text typed into an agent would run a command rather than say something:
// the agent programs take a line that starts with /, ! or # as one. The reason for a denial is typed to
// the agent, so it may not be such a line.
func RunsCommand(text string) bool {
	text = strings.TrimSpace(text)
	return text != "" && strings.ContainsRune("/!#", rune(text[0]))
}
