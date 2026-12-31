package local

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/agents"
	"github.com/mupt-ai/dari/transcripts"
)

// Events reads a shared agent's.
func (s Shared) Events(ctx context.Context, in agentapi.LocalEvents) (agentapi.EventsResult, error) {
	if err := s.admit(ctx, in.ID); err != nil {
		return agentapi.EventsResult{}, err
	}
	r, ok := s.Local.(agentapi.EventReader)
	if !ok {
		return agentapi.EventsResult{}, agentapi.Errorf("unsupported", "%s cannot read agents' events", s.Machine)
	}
	return r.Events(ctx, in)
}

// Events reads a local session's transcript as events.
func (m Machine) Events(ctx context.Context, in agentapi.LocalEvents) (agentapi.EventsResult, error) {
	_, s, err := m.find(ctx, in.ID)
	if err != nil {
		return agentapi.EventsResult{}, err
	}
	if in.Limit <= 0 || in.Limit > agentapi.MaxEvents {
		in.Limit = agentapi.MaxEvents
	}
	deadline := time.Now().Add(min(time.Duration(in.WaitMS)*time.Millisecond, agentapi.MaxEventsWait))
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

func readEvents(s agents.Session, in agentapi.LocalEvents) (agentapi.EventsResult, error) {
	out := agentapi.EventsResult{Events: []agentapi.Event{}, Next: in.After}
	r, err := agents.OpenTranscript(s, true)
	if err != nil {
		return out, agentapi.Errorf("unreadable", "its transcript cannot be read: %v", err)
	}
	if r == nil {
		return out, nil
	}
	if in.After > 0 || in.FromStart {
		return eventsAfter(r, in)
	}
	return eventsBefore(r, in)
}

func eventsAfter(r *transcripts.Reader, in agentapi.LocalEvents) (agentapi.EventsResult, error) {
	out := agentapi.EventsResult{Events: []agentapi.Event{}, Next: in.After}
	if in.After > 0 {
		if err := r.Resume(transcripts.Position(strconv.FormatInt(in.After, 10))); err != nil {
			return out, agentapi.Errorf("unreadable", "its transcript cannot be read from there: %v", err)
		}
	}
	for size := 0; len(out.Events) < in.Limit && size < eventsBytes; {
		e, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return out, agentapi.Errorf("unreadable", "its transcript cannot be read: %v", err)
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
func eventsBefore(r *transcripts.Reader, in agentapi.LocalEvents) (agentapi.EventsResult, error) {
	out := agentapi.EventsResult{Events: []agentapi.Event{}}
	page, err := []transcripts.Event(nil), error(nil)
	if in.Before > 0 {
		page, err = r.Before(in.Before, in.Limit)
	} else {
		page, err = r.Tail(in.Limit)
		if len(page) > 0 {
			out.Next = page[len(page)-1].Seq
		}
	}
	var back []agentapi.Event // latest first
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
		return out, agentapi.Errorf("unreadable", "its transcript cannot be read: %v", err)
	}
	for i := len(back) - 1; i >= 0; i-- {
		out.Events = append(out.Events, back[i])
	}
	return out, nil
}

// toEvent is a transcript's event as the org sees it; ok is false for what is not told: reasoning, usage,
// and the context a harness adds.
func toEvent(e transcripts.Event, full bool) (ev agentapi.Event, ok bool) {
	ev = agentapi.Event{Seq: e.Seq, At: stamp(e.Time)}
	cut := func(s string) string {
		if full {
			return s
		}
		s, long := agentapi.Shorten(s)
		ev.Cut = ev.Cut || long
		return s
	}
	switch e.Kind {
	case transcripts.KindMessage:
		if e.From == transcripts.FromHarness || e.Text == "" {
			return ev, false
		}
		ev.Type, ev.From, ev.Agent, ev.Text = agentapi.EventMessage, string(e.From), e.Agent, e.Text
		if e.From != transcripts.FromSelf {
			unwrap(&ev)
		}
	case transcripts.KindToolCall:
		ev.Type, ev.Call, ev.Name, ev.State, ev.Input = agentapi.EventTool, e.Call, e.Tool, "started", cut(toolInput(e.Input))
	case transcripts.KindToolResult:
		ev.Type, ev.Call, ev.Name, ev.State, ev.Output = agentapi.EventTool, e.Call, e.Tool, "done", cut(cmp.Or(e.Text, e.Error))
		if e.Failed {
			ev.State = "failed"
		}
	case transcripts.KindCompaction:
		ev.Type = agentapi.EventCompaction
	case transcripts.KindError:
		ev.Type, ev.Text = agentapi.EventError, cmp.Or(e.Text, e.Error)
	default:
		return ev, false
	}
	return ev, true
}

// joinedSender is a sender line (agents.SenderLine) on a message typed into a terminal, which joins its
// lines: the two line breaks before the message are two spaces.
var joinedSender = regexp.MustCompile(`^(\[context-drop\] (?:(?:Agent|From a person) [^\[\n"]*"\.\.\."|(?:From|Not from) a person [^\[\n]*?\.))  `)

// unwrap takes off a message what was put around it on its way: Claude Code's note on one that was not typed
// into it, and Context Drop's line that says who sent it. A message Context Drop delivered with no such line is
// its own person's.
func unwrap(e *agentapi.Event) {
	if e.From == string(transcripts.FromAgent) {
		e.Text = agents.ClaudePeerText(e.Text, "")
	}
	line, text, ok := strings.Cut(e.Text, "\n\n")
	if m := joinedSender.FindStringSubmatch(e.Text); m != nil {
		line, text, ok = m[1], e.Text[len(m[0]):], true
	}
	if ok && strings.HasPrefix(line, "[context-drop] ") {
		e.Text = text
		if who, ok := strings.CutPrefix(line, "[context-drop] Agent "); ok {
			who, _, _ = strings.Cut(who, ",")
			e.From, e.Agent = string(transcripts.FromAgent), who
		} else if strings.HasPrefix(line, "[context-drop] From a person ") {
			e.From, e.Agent = string(transcripts.FromUser), ""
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

// eventsPoll is how often a call that waits looks again.
const eventsPoll = 150 * time.Millisecond

// eventsBytes is about how much one call returns: a page of long events is a shorter page.
const eventsBytes = 4 << 20
