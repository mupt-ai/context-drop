package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/pool"
)

// eventsOf reads one agent's events, wherever it runs.
type eventsOf func(context.Context, pool.LocalEvents) (pool.EventsResult, error)

// agentEvents finds how to read the events of the agent target names: a session here, by ID, prefix, or
// name, or any agent of the org by its org ID.
func agentEvents(ctx context.Context, target string) (string, eventsOf, error) {
	m, machine, session, isOrg, err := orgID(target)
	if err != nil {
		return "", nil, err
	}
	if isOrg && machine != m.Machine {
		client := pool.Client{Membership: m}
		return target, func(ctx context.Context, in pool.LocalEvents) (pool.EventsResult, error) {
			var out pool.EventsResult
			err := client.Post(ctx, "events", in, &out)
			if errors.Is(err, pool.ErrUnsupported) {
				err = errors.New("the org's server is too old for --full and --follow on another machine: update it")
			}
			return out, err
		}, nil
	}
	if isOrg {
		target = session
	}
	_, _, idx, err := discover(ctx)
	if err != nil {
		return "", nil, err
	}
	s, err := idx.Resolve(target)
	if err != nil {
		return "", nil, err
	}
	return s.ID, pool.Machine{NewEnv: newEnv, Providers: allProviders}.Events, nil
}

// eventsWait is how long one call of --follow waits for something new.
const eventsWait = 25 * time.Second

// printEvents prints an agent's last count events (0: all of them), with each tool call's input and output,
// and with follow goes on printing what comes until ctx ends.
func printEvents(ctx context.Context, w io.Writer, id string, read eventsOf, count int, full, follow, asJSON bool) error {
	var events []pool.Event
	var next int64
	if count == 0 {
		for {
			page, err := read(ctx, pool.LocalEvents{ID: id, After: next, FromStart: next == 0, Limit: pool.MaxEvents, Full: full})
			if err != nil {
				return err
			}
			events = append(events, page.Events...)
			if len(page.Events) == 0 || page.Next <= next {
				break
			}
			next = page.Next
		}
	} else {
		in := pool.LocalEvents{ID: id, Limit: min(count, pool.MaxEvents), Full: full}
		for {
			page, err := read(ctx, in)
			if err != nil {
				return err
			}
			if in.Before == 0 {
				next = page.Next
			}
			events = slices.Concat(page.Events, events)
			if len(events) >= count || !page.More || len(page.Events) == 0 {
				break
			}
			in.Before, in.Limit = page.Events[0].Seq, min(count-len(events), pool.MaxEvents)
		}
	}
	if asJSON && !follow {
		if events == nil {
			events = []pool.Event{}
		}
		return writeJSON(w, events)
	}
	// A tool's end does not always name it; its start, joined by Call, does.
	names := map[string]string{}
	write := func(events []pool.Event) error {
		for _, e := range events {
			// A stream is one JSON object a line.
			if asJSON {
				if err := json.NewEncoder(w).Encode(e); err != nil {
					return err
				}
				continue
			}
			if e.Type == pool.EventTool {
				if e.Name == "" {
					e.Name = names[e.Call]
				}
				names[e.Call] = e.Name
			}
			writeEvent(w, e)
		}
		return nil
	}
	if err := write(events); err != nil {
		return err
	}
	if !follow {
		if len(events) == 0 {
			fmt.Fprintln(w, "(no messages)")
		}
		return nil
	}
	for ctx.Err() == nil {
		asked := time.Now()
		page, err := read(ctx, pool.LocalEvents{ID: id, After: next, FromStart: next == 0, Limit: pool.MaxEvents, Full: full, WaitMS: int(eventsWait.Milliseconds())})
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			return err
		}
		if err := write(page.Events); err != nil {
			return err
		}
		if page.Next > next {
			next = page.Next
		}
		// A machine that does not wait is not asked again at once.
		if len(page.Events) == 0 && time.Since(asked) < time.Second {
			select {
			case <-ctx.Done():
			case <-time.After(followPause):
			}
		}
	}
	return nil
}

// followPause is a seam for tests.
var followPause = 2 * time.Second

func writeEvent(w io.Writer, e pool.Event) {
	head, body := e.Type, e.Text
	switch e.Type {
	case pool.EventMessage:
		head = map[string]string{"self": "assistant", "agent": "agent " + e.Agent}[e.From]
		if head == "" {
			head = firstNonEmptyString(e.From, e.Type)
		}
	case pool.EventTool:
		head, body = strings.Join(strings.Fields("tool "+e.Name+" "+e.State), " "), e.Input+e.Output
	case pool.EventCompaction:
		head = "compacted"
	}
	when := ""
	if at, err := time.Parse(time.RFC3339Nano, e.At); err == nil {
		when = " · " + at.Local().Format("Jan 2 15:04")
	}
	p := paintFor(w)
	line := p.entryHead(strings.TrimSpace(head), when)
	if p && e.State == "failed" {
		line = p.dim("── ") + p.red(head) + p.dim(when)
	}
	fmt.Fprintln(w, line)
	if body != "" {
		fmt.Fprintln(w, body)
	}
	if e.Cut {
		fmt.Fprintln(w, p.dim("… (cut short; --full shows all of it)"))
	}
	fmt.Fprintln(w)
}
