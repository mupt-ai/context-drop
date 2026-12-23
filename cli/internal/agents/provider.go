package agents

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// SendOptions control message delivery.
type SendOptions struct {
	// From names a sender that is not an agent, such as a person or a machine.
	From string
	// ReplyTo is the ID of the agent that sent the message, where the
	// recipient sends its answer.
	ReplyTo string
	// Began is when the send reached this machine, if not now: a message that waits for an input box to
	// clear (holdForBox) waits until a set time after it.
	Began time.Time
}

func (opts SendOptions) withSender(text string) string {
	if line := senderLine(opts); line != "" {
		return line + "\n\n" + text
	}
	return text
}

// senderLine opens a message with who sent it, so an agent of any kind knows
// the message is not from its user and where to answer. It says a reply is only
// for something to say: agents told how to reply answered every message, even
// an acknowledgement, and each answer can cost the other agent a turn.
func senderLine(opts SendOptions) string {
	switch {
	case strings.TrimSpace(opts.ReplyTo) != "":
		return fmt.Sprintf("[context-drop] Agent %s, not your user. Reply only if you have something it needs (an answer, a result, a question), "+
			"not to acknowledge: cdrop send %s \"...\"", opts.ReplyTo, opts.ReplyTo)
	case strings.TrimSpace(opts.From) != "":
		return fmt.Sprintf("[context-drop] From %s.", strings.TrimSpace(opts.From))
	}
	return ""
}

// Provider adapts one agent kind.
type Provider interface {
	Kind() string
	Discover(ctx context.Context, env *Env) ([]Session, error)
	Transcript(ctx context.Context, env *Env, s Session) ([]Message, error)
	Send(ctx context.Context, env *Env, s Session, text string, opts SendOptions) error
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
