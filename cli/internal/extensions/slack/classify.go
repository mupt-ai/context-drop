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

// promptShown is how much of an agent's prompt the model weighs a message against: enough to say what
// the agent is for, at a small model's price.
const promptShown = 4000

// A message nobody tagged, in a channel an agent is in, may still be for it: people ask whoever is there
// ("can you see this", "is the deploy done?") as they would a teammate, without its name. One question to
// the model, whether the message was the agent's business, missed those, and could not tell a message
// for the agent from one for someone else. So the model answers six small questions about the message in
// one call, and what it says decides: the agent hears a question or request it could take, or a report in
// its area, unless the message is for someone else, retells someone, or is only social.

// The questions the model answers, by name.
const (
	qAsk    = "ask"
	qOther  = "other"
	qQuote  = "quote"
	qSocial = "social"
	qDomain = "domain"
	qHelp   = "help"
)

// relevanceQuestions are what the model is asked about a message for an agent that may hear it.
func relevanceQuestions(l extensions.Listener) []llm.Question {
	prompt := []rune(l.Prompt)
	if len(prompt) > promptShown {
		prompt = prompt[:promptShown]
	}
	name := fmt.Sprintf("%q", l.Name)
	if l.Handle != "" {
		name += fmt.Sprintf(" (also called %q)", l.Handle)
	}
	return []llm.Question{
		{Name: qAsk, Instructions: "The message asks a question or makes a request of whoever reads it."},
		{Name: qOther, Instructions: "The message is addressed to a specific named person or bot other than " + name + "."},
		{Name: qQuote, Instructions: "The message quotes or retells what someone else said, instead of saying something itself."},
		{Name: qSocial, Instructions: "The message is purely social or personal, with no question or request about work: small talk, food, plans, feelings, thanks, greetings, or someone's own whereabouts. Asking whether someone is there, or can see or hear the message, is not social."},
		{Name: qDomain, Instructions: "The message is about this area of work:\n\n" + string(prompt)},
		{Name: qHelp, Instructions: "A software agent in a team's Slack, with this job, could reasonably answer or help with what the message asks:\n\n" + string(prompt) + "\n\nAny agent can answer whether it is there or can see the message."},
	}
}

// heardFrom decides from the model's answers whether an agent hears a message, and if not, why not: for
// someone else, retelling someone, only social, asking nothing in the agent's area, or asking what an
// agent with its job could not help with.
func heardFrom(p map[string]float64) (bool, string) {
	switch {
	case p[qOther] >= 0.5:
		return false, notElsewhere
	case p[qQuote] >= 0.5:
		return false, notRetold
	case p[qSocial] >= 0.5:
		return false, notSocial
	case p[qDomain] >= 0.5:
		return true, ""
	case p[qAsk] < 0.5:
		return false, notAsked
	case p[qHelp] >= 0.3:
		return true, ""
	}
	return false, notItsJob
}

// NewRelevance returns a function that reports whether a message nobody tagged is for an agent that may
// hear it, and if not, why not, using OpenAI's Decisions API. With no model it returns nil: agents then
// hear a channel only when someone addresses them.
func NewRelevance(m *llm.Client) func(ctx context.Context, l extensions.Listener, text string) (bool, string, error) {
	if m == nil {
		return nil
	}
	return func(ctx context.Context, l extensions.Listener, text string) (bool, string, error) {
		p, err := m.DecideAll(ctx, text, relevanceQuestions(l))
		if err != nil {
			return false, "", err
		}
		hear, why := heardFrom(p)
		return hear, why, nil
	}
}
