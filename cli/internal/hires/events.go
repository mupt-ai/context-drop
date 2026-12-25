package hires

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/pool"
)

// A hire's events are its conversation as the API tells any agent's (pool.EventReader).

// eventsLook is how often a caller waiting for a hire's next event looks again. The log is read again only
// once it has grown.
var eventsLook = 500 * time.Millisecond

// Events implements pool.EventReader.
func (r *runner) Events(ctx context.Context, in pool.LocalEvents) (pool.EventsResult, error) {
	if err := r.mine(in.ID); err != nil {
		return pool.EventsResult{}, err
	}
	if err := r.reads(in.Origin); err != nil {
		return pool.EventsResult{}, err
	}
	deadline := time.Now().Add(time.Duration(in.WaitMS) * time.Millisecond)
	for {
		r.mu.Lock()
		hosting, token, busy := r.hosting, r.token, r.busy || len(r.queue) > 0
		r.active = time.Now()
		r.mu.Unlock()
		if !hosting {
			return pool.EventsResult{}, pool.Errorf("offline", "the hire is starting; try again in a moment")
		}
		msgs, err := r.transcript(ctx, token)
		if err != nil {
			return pool.EventsResult{}, err
		}
		all := eventsOf(msgs, busy)
		if !in.Full {
			for i := range all {
				shorten(&all[i])
			}
		}
		out := pageEvents(all, in)
		following := in.After > 0 || in.FromStart
		if !following || len(out.Events) > 0 || !time.Now().Before(deadline) {
			return out, nil
		}
		select {
		case <-ctx.Done():
			return out, nil
		case <-time.After(eventsLook):
		}
	}
}

// shorten cuts a tool's long input or output, as any agent's event is.
func shorten(e *pool.Event) {
	var in, out bool
	e.Input, in = pool.Shorten(e.Input)
	e.Output, out = pool.Shorten(e.Output)
	e.Cut = in || out
}

// pageEvents is the part of all a call asks for: what comes after an event, or else the latest, before one
// if it names one.
func pageEvents(all []pool.Event, in pool.LocalEvents) pool.EventsResult {
	limit := in.Limit
	if limit <= 0 || limit > pool.MaxEvents {
		limit = pool.MaxEvents
	}
	out := pool.EventsResult{Events: []pool.Event{}, Next: in.After}
	if in.After > 0 || in.FromStart {
		from := slices.IndexFunc(all, func(e pool.Event) bool { return e.Seq > in.After })
		if from >= 0 {
			out.Events = all[from:min(from+limit, len(all))]
		}
	} else {
		if in.Before > 0 {
			if at := slices.IndexFunc(all, func(e pool.Event) bool { return e.Seq >= in.Before }); at >= 0 {
				all = all[:at]
			}
		}
		out.Events, out.More = all[max(0, len(all)-limit):], len(all) > limit
	}
	if n := len(out.Events); n > 0 {
		out.Next = out.Events[n-1].Seq
	}
	return out
}

// eventsOf is a transcript as events, in an order that only grows at its end. An event is numbered by when it
// happened, since the transcript a hire reads back is only its latest entries. While the hire is busy,
// what may still change is held back: a reply being written, and everything after a tool still running.
func eventsOf(msgs []agents.Message, busy bool) []pool.Event {
	// A full read starts wherever the window does. Entries of its first moment may be only the end of those
	// that share it, which would be numbered differently once more fell out, so they are left out.
	if len(msgs) >= transcriptEntries {
		first := msgs[0].Time.UnixMilli()
		msgs = msgs[max(0, slices.IndexFunc(msgs, func(m agents.Message) bool { return m.Time.UnixMilli() != first })):]
	}
	var out []pool.Event
	var last, same int64
	lastWords := -1 // the last entry that is not a tool call
	for i, m := range msgs {
		if m.Role != "tool" {
			lastWords = i
		}
	}
	for i, m := range msgs {
		at := m.Time.UnixMilli()
		if at == last {
			same++
		} else {
			last, same = at, 0
		}
		e := pool.Event{Seq: at*1000 + same*2, At: stamp(m.Time)}
		switch {
		case m.Tool != nil:
			call := e
			call.Type, call.Call, call.Name, call.State, call.Input = pool.EventTool, "t"+strconv.FormatInt(e.Seq, 10), m.Tool.Name, "started", m.Tool.Input
			out = append(out, call)
			// Words after a call mean it is over, whatever it answered.
			if busy && m.Tool.Result == "" && !m.Tool.Failed && lastWords < i {
				return out
			}
			done := call
			done.Seq, done.Input, done.State, done.Output = call.Seq+1, "", "done", m.Tool.Result
			if m.Tool.Failed {
				done.State = "failed"
			}
			out = append(out, done)
		case m.Role == "compacted":
			e.Type = pool.EventCompaction
			out = append(out, e)
		case m.Role == "assistant" && busy && i == len(msgs)-1:
			return out
		case m.Role == "error":
			e.Type, e.Text = pool.EventError, m.Text
			out = append(out, e)
		case m.Text != "":
			e.Type, e.Text, e.From = pool.EventMessage, m.Text, "self"
			if m.Role == "user" {
				e.From, e.Agent, e.Text = said(m.Text)
			}
			out = append(out, e)
		}
	}
	return out
}

// said takes off a message to a hire the line it opens with (heading), which says who sent it.
func said(text string) (from, agent, words string) {
	m := opening.FindStringSubmatch(text)
	if m == nil {
		return "user", "", text
	}
	if m[1] != "" {
		return "agent", m[1], text[len(m[0]):]
	}
	return "user", "", text[len(m[0]):]
}

var opening = regexp.MustCompile(`^\[\d{4}-\d\d-\d\d \d\d:\d\d [^\]]+\] From (?:agent (\S+?)\.|)[^\n]*\n\n`)
