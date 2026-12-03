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
