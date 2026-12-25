package hires

import (
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/pool"
)

// A follower goes on from the last event it has, so what comes later must come after it.
func TestAHiresEventsOnlyGrowAtTheEnd(t *testing.T) {
	at := func(s int) time.Time { return time.Date(2026, 1, 1, 0, 0, s, 0, time.UTC) }
	tool := func(s int, result string) agents.Message {
		return agents.Message{Role: "tool", Time: at(s), Tool: &agents.Tool{Name: "bash", Input: "ls", Result: result}}
	}
	asked := agents.Message{Role: "user", Time: at(1), Text: "[2026-01-01 00:00 UTC] From Ada Lovelace.\n\nlist it"}
	log := []agents.Message{asked, tool(2, ""), {Role: "assistant", Time: at(3), Text: "Loo"}}

	running := eventsOf(log[:2], true)
	if len(running) != 2 || running[1].State != "started" {
		t.Fatalf("a running tool: %+v", running)
	}
	if running[0].Text != "list it" || running[0].From != "user" {
		t.Errorf("a person's message: %+v", running[0])
	}
	// The reply being written is held back, and the tool is over once words follow it.
	writing := eventsOf(log, true)
	log[2].Text = "Looked."
	done := eventsOf(log, false)
	if len(writing) != 3 || len(done) != 4 || done[3].Text != "Looked." {
		t.Fatalf("writing %+v, done %+v", writing, done)
	}
	for _, earlier := range [][]pool.Event{running, writing} {
		for i, e := range earlier {
			if done[i].Seq != e.Seq || done[i].Type != e.Type {
				t.Errorf("event %d changed: %+v, then %+v", i, e, done[i])
			}
		}
	}
	next := pageEvents(done, pool.LocalEvents{After: running[1].Seq})
	if len(next.Events) != 2 || next.Next != done[3].Seq {
		t.Errorf("after the tool started: %+v", next)
	}
	latest := pageEvents(done, pool.LocalEvents{Limit: 2})
	if len(latest.Events) != 2 || !latest.More || pageEvents(done, pool.LocalEvents{Before: latest.Events[0].Seq}).Events[0].Text != "list it" {
		t.Errorf("latest: %+v", latest)
	}
}
