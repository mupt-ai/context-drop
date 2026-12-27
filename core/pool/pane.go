package pool

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

const (
	CallPeek = "peek"
	CallKeys = "keys"
)

// How many lines of an agent's screen a peek returns, with no count given and at most.
const (
	DefaultPeekLines = 50
	MaxPeekLines     = 200
)

// PeekLines is zero when omitted. An explicitly supplied count must be in range.
type PeekLines int

// Count is the lines asked for, or DefaultPeekLines when none were.
func (n PeekLines) Count() int {
	if n == 0 {
		return DefaultPeekLines
	}
	return int(n)
}

func (n *PeekLines) UnmarshalJSON(raw []byte) error {
	var lines int
	if err := json.Unmarshal(raw, &lines); err != nil || lines < 1 || lines > MaxPeekLines {
		return fmt.Errorf("lines must be an integer between 1 and %d", MaxPeekLines)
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

// PaneControl is optional: server-hosted agents have no terminal.
type PaneControl interface {
	Peek(context.Context, PeekRequest) (PeekResult, error)
	Keys(context.Context, LocalKeys) error
}

// The public keys are exact names. Internal delivery also uses alt+m.
var paneKeys = []string{"enter", "escape", "up", "down", "tab", "ctrl+c", "shift+left", "shift+right", "ctrl+]"}

// PaneKeys are the keys that can be pressed in an agent's pane.
func PaneKeys() []string { return slices.Clone(paneKeys) }

// ValidatePaneKey says why key is not one of them; nil when it is.
func ValidatePaneKey(key string) error {
	if !slices.Contains(paneKeys, key) {
		return fmt.Errorf("key must be one of %s", strings.Join(paneKeys, ", "))
	}
	return nil
}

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

// Approver is optional: server-hosted agents have none.
type Approver interface {
	Approvals(context.Context, LocalApprovals) (ApprovalsResult, error)
	Decide(context.Context, LocalDecide) error
}

// RunsCommand reports whether text typed into an agent would run a command rather than say something.
func RunsCommand(text string) bool {
	text = strings.TrimSpace(text)
	return text != "" && strings.ContainsRune("/!#", rune(text[0]))
}
