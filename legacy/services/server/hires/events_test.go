package hires

import (
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

// A follower goes on from the last event it has, so what comes later must come after it.
func TestAHiresEventsOnlyGrowAtTheEnd(t *testing.T) {
	at := func(s int) time.Time { return time.Date(2026, 1, 1, 0, 0, s, 0, time.UTC) }
	tool := func(s int, result string) transcriptEntry {
		return transcriptEntry{Role: "tool", Time: at(s), Name: "bash", Input: "ls", Result: result}
	}
	asked := transcriptEntry{Role: "user", Time: at(1), Text: "[2026-01-01 00:00 UTC] From a person in the org: Ada Lovelace.\n\nlist it"}
	log := []transcriptEntry{asked, tool(2, ""), {Role: "assistant", Time: at(3), Text: "Loo"}}

	running := eventsOf(log[:2], true)
	requiretest.That(t, len(running) == 2 && running[1].State == "started", "a running tool: %+v", running)
	if running[0].Text != "list it" || running[0].From != "user" {
		t.Errorf("a person's message: %+v", running[0])
	}
	// The reply being written is held back, and the tool is over once words follow it.
	writing := eventsOf(log, true)
	log[2].Text = "Looked."
	done := eventsOf(log, false)
	requiretest.That(t, len(writing) == 3 && len(done) == 4 && done[3].Text == "Looked.", "writing %+v, done %+v", writing, done)
	for _, earlier := range [][]agentapi.Event{running, writing} {
		for i, e := range earlier {
			if done[i].Seq != e.Seq || done[i].Type != e.Type {
				t.Errorf("event %d changed: %+v, then %+v", i, e, done[i])
			}
		}
	}
	next := pageEvents(done, agentapi.LocalEvents{After: running[1].Seq})
	if len(next.Events) != 2 || next.Next != done[3].Seq {
		t.Errorf("after the tool started: %+v", next)
	}
	latest := pageEvents(done, agentapi.LocalEvents{Limit: 2})
	if len(latest.Events) != 2 || !latest.More || pageEvents(done, agentapi.LocalEvents{Before: latest.Events[0].Seq}).Events[0].Text != "list it" {
		t.Errorf("latest: %+v", latest)
	}
}

// A follower's place is an event's number, so it must not change as old entries leave what is read back.
func TestAHiresEventNumbersSurviveTheWindowMoving(t *testing.T) {
	at := func(ms int) time.Time { return time.UnixMilli(int64(1_700_000_000_000 + ms)) }
	var log []transcriptEntry
	for i := range transcriptEntries + 3 {
		// Pairs share a moment, as a reply and its tool call do.
		log = append(log, transcriptEntry{Role: "assistant", Time: at(i / 2), Text: "a"},
			transcriptEntry{Role: "tool", Time: at(i / 2), Name: "bash", Result: "ok"})
	}
	numbers := func(msgs []transcriptEntry) map[int64]string {
		out := map[int64]string{}
		for _, e := range eventsOf(msgs, false) {
			out[e.Seq] = e.Type + e.State + e.Call
		}
		return out
	}
	before := numbers(log[:transcriptEntries])
	after := numbers(log[1 : transcriptEntries+1]) // one more has been said, and the oldest has left
	calls := map[string]bool{}
	for seq, what := range after {
		if was, ok := before[seq]; ok && was != what {
			t.Errorf("event %d was %s, now %s", seq, was, what)
		}
		calls[what] = true
	}
	if len(calls) < len(after)/2 {
		t.Error("tool calls share IDs")
	}
}
