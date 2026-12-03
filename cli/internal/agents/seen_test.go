package agents

import (
	"testing"
	"time"
)

func TestTakenInIsTheFirstPromptHoldingTheMessageAfterItWasDelivered(t *testing.T) {
	at := func(s string) time.Time { tm, _ := time.Parse(time.RFC3339, s); return tm }
	sent := at("2026-12-02T10:00:00Z")
	msgs := []Message{
		{Role: "user", Text: "ok", Time: at("2026-12-02T09:00:00Z")}, // the same words, said an hour before
		{Role: "assistant", Text: "I'll tell them ok", Time: at("2026-12-02T10:01:00Z")},
		{Role: "user", Text: "[from cc-1] [context-drop] From Ada on Slack.\n\n  ok", Time: at("2026-12-02T10:05:00Z")},
	}
	if got := TakenIn(msgs, "ok", sent); !got.Equal(at("2026-12-02T10:05:00Z")) {
		t.Fatalf("taken in at %v, want when the prompt holding it was recorded", got)
	}
	if got := TakenIn(msgs[:2], "ok", sent); !got.IsZero() {
		t.Fatalf("taken in at %v before any prompt after delivery held it", got)
	}
}

func TestTakenInDoesNotMistakeAShortMessageForTheWordsAroundIt(t *testing.T) {
	sent := time.Now()
	header := "[context-drop] Agent cc-1, not your user. Reply only if you have something it needs (an answer, a result, a question), not to acknowledge: context-drop send cc-1 \"...\"\n\n"
	msgs := []Message{
		{Role: "user", Text: header + "build is green", Time: sent},
		{Role: "user", Text: "this is something else", Time: sent},
	}
	for _, short := range []string{"hi", "a result", "something"} {
		if got := TakenIn(msgs, short, sent); !got.IsZero() {
			t.Errorf("%q taken in at %v, though no prompt was that message", short, got)
		}
	}
	if got := TakenIn(msgs, "build is green", sent); got.IsZero() {
		t.Error("a short message that was the whole prompt, after its sender line, was not taken in")
	}
}
