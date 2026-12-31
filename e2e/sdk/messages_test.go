package sdk_test

import (
	"contextdrop.dev/context-drop/e2e/internal/harness"
	"testing"

	messages "contextdrop.dev/context-drop/mods/messages/api"
)

func TestAppsWithMessages(t *testing.T) {
	bot := apps(t, harness.FreshDatabase(t))
	history, err := messages.List(bot.Invoker(t.Context()), messages.ListInput{})
	if err != nil || len(history) != 8 {
		t.Fatalf("expected four asks and four replies, got %d messages: %v", len(history), err)
	}
	parents := map[string]string{}
	for _, m := range history {
		if m.ReadAt == nil || m.DeliveredAt == nil {
			t.Fatalf("missing receipts for %s", m.ID)
		}
		if m.Kind == "ask" && m.From == "agent:bot" && m.ReplyCount == 1 {
			parents[m.ID] = m.To
		}
	}
	if len(parents) != 4 {
		t.Fatalf("expected four answered requests, got %v", parents)
	}
	for _, m := range history {
		if m.Kind == "reply" && m.To == "agent:bot" && parents[m.ParentID] == m.From {
			delete(parents, m.ParentID)
		}
	}
	if len(parents) != 0 {
		t.Fatalf("missing matching replies for %v", parents)
	}
}
