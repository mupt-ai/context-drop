package agentapi

import (
	"context"
	"time"
	"unicode/utf8"
)

// CallEvents asks a machine for what one of its agents has said and done.
const CallEvents = "events"

const (
	// MaxEvents is the most events one call returns, and MaxEventsWait the longest it waits for one.
	MaxEvents     = 100
	MaxEventsWait = 25 * time.Second
	// EventTextShown is how many bytes of a tool's input or output an event has unless all of it is asked for.
	EventTextShown = 2000
)

// The kinds of Event.
const (
	EventMessage    = "message"
	EventTool       = "tool"
	EventCompaction = "compaction"
	EventError      = "error"
)

// Event is one thing an agent said or did, in the same shape for every harness.
type Event struct {
	Seq  int64  `json:"seq"`
	Type string `json:"type"`
	At   string `json:"at,omitempty"`
	// From is who a message is from: user, self, or agent, which Agent names where that is known.
	From  string `json:"from,omitempty"`
	Agent string `json:"agent,omitempty"`
	Text  string `json:"text,omitempty"`
	// Call joins a tool's start to its end, which come as two events. State is started, done, or failed.
	Call   string `json:"call,omitempty"`
	Name   string `json:"name,omitempty"`
	State  string `json:"state,omitempty"`
	Input  string `json:"input,omitempty"`
	Output string `json:"output,omitempty"`
	// Cut is set when the input, output or text is longer than what is here.
	Cut bool `json:"cut,omitempty"`
}

// LocalEvents is the input of an "events" call: the events after one, before one, or else the latest.
type LocalEvents struct {
	ID string `json:"id"`
	// After and Before are places in the transcript, an Event's Seq or a result's Next. FromStart reads from
	// the first event.
	After     int64 `json:"after,omitempty"`
	Before    int64 `json:"before,omitempty"`
	FromStart bool  `json:"from_start,omitempty"`
	Limit     int   `json:"limit"`
	// WaitMS waits up to this long for an event when there is none after After yet.
	WaitMS int `json:"wait_ms,omitempty"`
	// Full leaves long tool output whole.
	Full   bool    `json:"full,omitempty"`
	Origin *Origin `json:"origin,omitempty"`
}

// EventsResult is a page of events, oldest first.
type EventsResult struct {
	Events []Event `json:"events"`
	// Next is the place to go on from for what comes later. It moves past what is not an Event too.
	Next int64 `json:"next"`
	// More is set when there are events before the page, for a page read backward.
	More bool `json:"more,omitempty"`
}

// EventReader is the optional part of a Local that reads an agent's events.
type EventReader interface {
	Events(ctx context.Context, in LocalEvents) (EventsResult, error)
}

// Shorten is the start of a tool's input or output, as an event has it unless all of it is asked for, and
// whether there is more.
func Shorten(s string) (string, bool) {
	if len(s) <= EventTextShown {
		return s, false
	}
	n := EventTextShown
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n], true
}
