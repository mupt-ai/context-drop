package pool

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mupt-ai/dari/transcripts"

	"contextdrop.dev/context-drop/internal/agents"
)

// CallEvents asks a machine for what one of its agents has said and done. A daemon from before it answers
// unsupported.
const CallEvents = "events"

const (
	// MaxEvents is the most events one call returns, and MaxEventsWait the longest it waits for one.
	MaxEvents     = 100
	MaxEventsWait = 25 * time.Second
	// eventsPoll is how often a call that waits looks again.
	eventsPoll = 150 * time.Millisecond
	// eventsShown is how much of a tool's input or output an event has unless all of it is asked for.
	eventsShown = 2000
	// eventsBytes is about how much one call returns: a page of long events is a shorter page.
	eventsBytes = 4 << 20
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

// Events reads a shared agent's.
func (s Shared) Events(ctx context.Context, in LocalEvents) (EventsResult, error) {
	if err := s.admit(ctx, in.ID); err != nil {
		return EventsResult{}, err
	}
	r, ok := s.Local.(EventReader)
	if !ok {
		return EventsResult{}, Errorf("unsupported", "%s cannot read agents' events", s.Machine)
	}
	return r.Events(ctx, in)
}

// Events reads a local session's transcript as events.
func (m Machine) Events(ctx context.Context, in LocalEvents) (EventsResult, error) {
	_, s, err := m.find(ctx, in.ID)
	if err != nil {
		return EventsResult{}, err
	}
	if in.Limit <= 0 || in.Limit > MaxEvents {
		in.Limit = MaxEvents
	}
	deadline := time.Now().Add(min(time.Duration(in.WaitMS)*time.Millisecond, MaxEventsWait))
	for {
		out, err := readEvents(s, in)
		if err != nil || len(out.Events) > 0 || !time.Now().Before(deadline) {
			return out, err
		}
		// What was read and is no Event is not read again.
		if in.Before == 0 && out.Next > 0 {
			in.After, in.FromStart = out.Next, false
		}
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-time.After(eventsPoll):
		}
	}
}

func readEvents(s agents.Session, in LocalEvents) (EventsResult, error) {
	out := EventsResult{Events: []Event{}, Next: in.After}
	r, err := agents.OpenTranscript(s, true)
	if err != nil {
		return out, Errorf("unreadable", "its transcript cannot be read: %v", err)
	}
	if r == nil {
		return out, nil
	}
	if in.After > 0 || in.FromStart {
		return eventsAfter(r, in)
	}
	return eventsBefore(r, in)
}

func eventsAfter(r *transcripts.Reader, in LocalEvents) (EventsResult, error) {
	out := EventsResult{Events: []Event{}, Next: in.After}
	if in.After > 0 {
		if err := r.Resume(transcripts.Position(strconv.FormatInt(in.After, 10))); err != nil {
			return out, Errorf("unreadable", "its transcript cannot be read from there: %v", err)
		}
	}
	for size := 0; len(out.Events) < in.Limit && size < eventsBytes; {
		e, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return out, Errorf("unreadable", "its transcript cannot be read: %v", err)
		}
		out.Next = e.Seq
		if ev, ok := toEvent(e, in.Full); ok {
			out.Events = append(out.Events, ev)
			size += len(ev.Text) + len(ev.Input) + len(ev.Output)
		}
	}
	return out, nil
}

// eventsBefore reads a page backward: the latest events, or the ones before in.Before.
func eventsBefore(r *transcripts.Reader, in LocalEvents) (EventsResult, error) {
	out := EventsResult{Events: []Event{}}
	page, err := []transcripts.Event(nil), error(nil)
	if in.Before > 0 {
		page, err = r.Before(in.Before, in.Limit)
	} else {
		page, err = r.Tail(in.Limit)
		if len(page) > 0 {
			out.Next = page[len(page)-1].Seq
		}
	}
	var back []Event // latest first
	size := 0
	for ; err == nil && len(page) > 0; page, err = r.Before(page[0].Seq, in.Limit) {
		for i := len(page) - 1; i >= 0; i-- {
			ev, ok := toEvent(page[i], in.Full)
			if !ok {
				continue
			}
			if len(back) == in.Limit || size > eventsBytes {
				out.More = true
				break
			}
			back = append(back, ev)
			size += len(ev.Text) + len(ev.Input) + len(ev.Output)
		}
		if out.More {
			break
		}
	}
	if err != nil {
		return out, Errorf("unreadable", "its transcript cannot be read: %v", err)
	}
	for i := len(back) - 1; i >= 0; i-- {
		out.Events = append(out.Events, back[i])
	}
	return out, nil
}

// Shorten is the start of a tool's input or output, as an event has it unless all of it is asked for, and
// whether there is more.
func Shorten(s string) (string, bool) {
	if len(s) <= eventsShown {
		return s, false
	}
	n := eventsShown
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n], true
}

// toEvent is a transcript's event as the org sees it; ok is false for what is not told: reasoning, usage,
// and the context a harness adds.
func toEvent(e transcripts.Event, full bool) (ev Event, ok bool) {
	ev = Event{Seq: e.Seq, At: stamp(e.Time)}
	cut := func(s string) string {
		if full {
			return s
		}
		s, long := Shorten(s)
		ev.Cut = ev.Cut || long
		return s
	}
	switch e.Kind {
	case transcripts.KindMessage:
		if e.From == transcripts.FromHarness || e.Text == "" {
			return ev, false
		}
		ev.Type, ev.From, ev.Agent, ev.Text = EventMessage, string(e.From), e.Agent, e.Text
		if e.From != transcripts.FromSelf {
			ev.unwrap()
		}
	case transcripts.KindToolCall:
		ev.Type, ev.Call, ev.Name, ev.State, ev.Input = EventTool, e.Call, e.Tool, "started", cut(toolInput(e.Input))
	case transcripts.KindToolResult:
		ev.Type, ev.Call, ev.Name, ev.State, ev.Output = EventTool, e.Call, e.Tool, "done", cut(firstNonEmpty(e.Text, e.Error))
		if e.Failed {
			ev.State = "failed"
		}
	case transcripts.KindCompaction:
		ev.Type = EventCompaction
	case transcripts.KindError:
		ev.Type, ev.Text = EventError, firstNonEmpty(e.Text, e.Error)
	default:
		return ev, false
	}
	return ev, true
}

// joinedSender is a sender line (agents.SenderLine) on a message typed into a terminal, which joins its
// lines: the two line breaks before the message are two spaces.
var joinedSender = regexp.MustCompile(`^(\[context-drop\] (?:Agent [^\[\n]*?"\.\.\."|From [^\[\n]*?\.))  `)

// unwrap takes off a message what was put around it on its way: Claude Code's note on one that was not typed
// into it, and Context Drop's line that says which agent sent it. A message Context Drop delivered with no such
// line is a person's.
func (e *Event) unwrap() {
	if e.From == string(transcripts.FromAgent) {
		e.Text = agents.ClaudePeerText(e.Text, "")
	}
	line, text, ok := strings.Cut(e.Text, "\n\n")
	if m := joinedSender.FindStringSubmatch(e.Text); m != nil {
		line, text, ok = m[1], e.Text[len(m[0]):], true
	}
	if ok && strings.HasPrefix(line, "[context-drop] ") {
		e.Text = text
		if who, _, ok := strings.Cut(strings.TrimPrefix(line, "[context-drop] Agent "), ","); ok && who != line {
			e.From, e.Agent = string(transcripts.FromAgent), who
		}
	} else if e.Agent == "context-drop" {
		e.From, e.Agent = string(transcripts.FromUser), ""
	}
}

// toolInput is what a tool was given: free text as it is, and anything else as JSON.
func toolInput(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	return string(raw)
}
