package pool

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
