package agents

import (
	"context"
	"fmt"
	"strings"
)

// SendOptions control message delivery.
type SendOptions struct {
	// AsPerson is set when the text is its receiver's own person's words, to arrive as if they typed them.
	AsPerson bool
	// From names a sender that is not an agent, such as a person or a machine.
	From string
	// ReplyTo is the ID of the agent that sent the message, where the
	// recipient sends its answer.
	ReplyTo string
}

func (opts SendOptions) withSender(text string) string {
	if line := SenderLine(opts); line != "" {
		return line + "\n\n" + text
	}
	return text
}

// SenderLine opens a message with who sent it, so an agent of any kind knows
// the message is not from its user and where to answer. It says a reply is only
// for something to say: agents told how to reply answered every message, even
// an acknowledgement, and each answer can cost the other agent a turn.
func SenderLine(opts SendOptions) string {
	switch {
	case strings.TrimSpace(opts.ReplyTo) != "":
		return fmt.Sprintf("[context-drop] Agent %s, not your user. Reply only if you have something it needs (an answer, a result, a question), "+
			"not to acknowledge: cdrop send %s \"...\"", opts.ReplyTo, opts.ReplyTo)
	case strings.TrimSpace(opts.From) != "":
		return fmt.Sprintf("[context-drop] From %s.", strings.TrimSpace(opts.From))
	}
	return ""
}

// Delivery describes a successful send, not the session's advertised delivery options.
type Delivery struct {
	Method         string
	FallbackReason string
}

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

// delivery reports a method only if the send succeeded.
func delivery(method, fallback string, err error) (Delivery, error) {
	if err != nil {
		return Delivery{}, err
	}
	return Delivery{Method: method, FallbackReason: fallback}, nil
}

// Provider adapts one agent kind.
type Provider interface {
	Kind() string
	Discover(ctx context.Context, env *Env) ([]Session, error)
	Transcript(ctx context.Context, env *Env, s Session) ([]Message, error)
	Send(ctx context.Context, env *Env, s Session, text string, opts SendOptions) (Delivery, error)
}

// ProviderFor returns the provider for an agent kind.
func ProviderFor(providers []Provider, kind string) (Provider, error) {
	for _, p := range providers {
		if p.Kind() == kind {
			return p, nil
		}
	}
	return nil, fmt.Errorf("unsupported agent %q", kind)
}
