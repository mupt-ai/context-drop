package slack

import (
	"context"
	"fmt"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/llm"
)

// Modes say what a person's Slack message to an agent becomes.
const (
	// ModeSend queues the message as the agent's next prompt (the default).
	ModeSend = "send"
	// ModeAuto lets a small model decide, per message, whether it is only a question; a question is
	// answered right away by a copy of the agent, which the agent itself never sees. Through the org's app,
	// persistent agents also hear what is their business in the channels they were given; an agent's own
	// bot hears that wherever it was invited, in either mode.
	ModeAuto = "auto"
)

// ValidMode reports whether m names a mode.
func ValidMode(m string) bool { return m == ModeSend || m == ModeAuto }

// isQuestion is the condition the decision model weighs for each message.
const isQuestion = `The input is a message a person on Slack sent to a coding agent that is busy with its own work. True when it only wants information the agent already has: a question about what the agent is doing, has done, found, or thinks, or a status check, so answering needs no new work and changes nothing. False when it asks the agent to do, change, stop, start, fix, try or decide something, gives it new instructions or information to act on, approves or rejects something, or answers a question the agent asked.`

// askAbove is how sure the model must be that a message is only a question before a copy answers
// it; anything less is queued for the agent, so a task is never mistaken for a question.
const askAbove = 0.7

// NewClassifier returns a function that reports whether a message is only a question, using OpenAI's
// Decisions API. With no model it returns nil: auto mode then queues every message.
func NewClassifier(m *llm.Client) func(ctx context.Context, text string) (bool, error) {
	if m == nil {
		return nil
	}
	return func(ctx context.Context, text string) (bool, error) {
		p, err := m.Decide(ctx, text, isQuestion)
		if err != nil {
			return false, err
		}
		return p >= askAbove, nil
	}
}

// hearAbove is how sure the model must be that a message nobody addressed to an agent is its business
// before the agent hears it: it interrupts an agent nobody asked, so the bar is higher than an ask's.
const hearAbove = 0.8

// promptShown is how much of an agent's prompt the model weighs a message against: enough to say what
// the agent is for, at a small model's price.
const promptShown = 4000

// isRelevant is the condition the decision model weighs for a message and one agent that may hear it.
func isRelevant(l extensions.Listener) string {
	prompt := []rune(l.Prompt)
	if len(prompt) > promptShown {
		prompt = prompt[:promptShown]
	}
	return fmt.Sprintf(`The input is a message a person posted in a Slack channel without addressing anyone. %q is an agent that reads the channel, and this is what it was told to do:

<prompt>
%s
</prompt>

True when the message is that agent's business by what it was told: a request, question, report, or problem it is there to handle, or one it would clearly want to know about at once. False for chatter, greetings, and thanks, for messages meant for particular people, and for anything outside what it was told to do.`, l.Name, string(prompt))
}

// NewRelevance returns a function that reports whether a message nobody addressed to an agent is
// relevant enough for the agent to hear it, using OpenAI's Decisions API. With no model it returns nil:
// agents then hear a channel only when someone addresses them.
func NewRelevance(m *llm.Client) func(ctx context.Context, l extensions.Listener, text string) (bool, error) {
	if m == nil {
		return nil
	}
	return func(ctx context.Context, l extensions.Listener, text string) (bool, error) {
		p, err := m.Decide(ctx, text, isRelevant(l))
		if err != nil {
			return false, err
		}
		return p >= hearAbove, nil
	}
}
