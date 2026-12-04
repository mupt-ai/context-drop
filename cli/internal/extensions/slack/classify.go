package slack

import (
	"context"

	"contextdrop.dev/context-drop/internal/llm"
)

// Modes say what a person's Slack message to an agent becomes.
const (
	// ModeSend queues the message as the agent's next prompt (the default).
	ModeSend = "send"
	// ModeAuto lets a small model decide, per message, whether it is only a question; a question is
	// answered right away by a copy of the agent, which the agent itself never sees.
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
