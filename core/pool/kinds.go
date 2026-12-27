package pool

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// Agent kinds.
const (
	Claude   = "claude"
	Codex    = "codex"
	Pi       = "pi"
	OpenCode = "opencode"
	// Antigravity is Antigravity CLI, named for the `agy` command it runs as.
	Antigravity = "agy"
)

// Kinds lists every supported agent kind in display order.
var Kinds = []string{Claude, Codex, Pi, OpenCode, Antigravity}

var idPrefix = map[string]string{Claude: "cc", Codex: "cx", Pi: "pi", OpenCode: "oc", Antigravity: "ag"}

// KindOf returns the kind of agent a session ID belongs to, from its prefix ("cc-…" is claude), or
// "" when the prefix is not one of them.
func KindOf(session string) string {
	prefix, _, _ := strings.Cut(session, "-")
	for kind, p := range idPrefix {
		if p == prefix {
			return kind
		}
	}
	return ""
}

// MakeID derives the stable short ID for an agent session.
func MakeID(agent, nativeID string) string {
	sum := sha256.Sum256([]byte(agent + ":" + nativeID))
	prefix := idPrefix[agent]
	if prefix == "" {
		prefix = "xx"
	}
	return prefix + "-" + hex.EncodeToString(sum[:])[:8]
}

// Status values. Unknown means the agent's state could not be determined, and offline that its machine
// is not connected: the server says that, never a machine.
const (
	StatusIdle    = "idle"
	StatusWorking = "working"
	StatusBlocked = "blocked"
	StatusUnknown = "unknown"
	StatusOffline = "offline"
)

// How a message reached an agent (SendResult.Method), and why a first choice was passed over
// (SendResult.FallbackReason).
const (
	DeliveryClaudeTerminal      = "claude_terminal"
	DeliveryClaudePeerSocket    = "claude_peer_socket"
	DeliveryCodexSteer          = "codex_steer"
	DeliveryCodexQueue          = "codex_queue"
	DeliveryPiSocket            = "pi_extension_socket"
	DeliveryPiTerminal          = "pi_terminal"
	DeliveryOpenCodeAPI         = "opencode_api"
	DeliveryAntigravityTerminal = "antigravity_terminal"
	DeliveryT3Prompt            = "t3_prompt"

	FallbackClaudeNotIdle          = "claude_not_idle"
	FallbackClaudeTextNotTypable   = "claude_text_not_typable"
	FallbackClaudeInputUnavailable = "claude_input_unavailable"
	FallbackCodexSteerUnavailable  = "codex_steer_unavailable"
	FallbackPiExtensionUnavailable = "pi_extension_unavailable"
)
