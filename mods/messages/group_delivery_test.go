package messages_test

import (
	"context"
	"slices"
	"testing"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/messages"
	"contextdrop.dev/context-drop/mods/messages/api"
)

func TestGroupSendDelivery(t *testing.T) {
	const sender, first, second = "person:ada", "agent:ada", "person:bob"
	var notices []messages.Notification
	r, _ := messageRelay(t, retryDatabase(t, false), "primary", messages.Config{
		Resolve: func(_ modkit.Context, _ string) ([]string, error) {
			return []string{first, sender, second, sender, second}, nil
		},
		Notify: func(_ context.Context, n messages.Notification) error {
			notices = append(notices, n)
			return nil
		},
	})
	from := retryClient{r, sender}
	sent, err := api.Send(from, api.SendInput{To: "group:team", Body: "team update"})
	if err != nil || len(sent) != 2 || sent[0].To != first || sent[1].To != second {
		t.Fatalf("expected one copy per other identity, got %+v (%v)", sent, err)
	}
	wantNotices := []messages.Notification{
		{Namespace: "primary", To: first, ID: sent[0].ID},
		{Namespace: "primary", To: second, ID: sent[1].ID},
	}
	if !slices.Equal(notices, wantNotices) {
		t.Fatalf("expected wakeups only for addressed copies, got %+v", notices)
	}
	history, err := api.List(from, api.ListInput{})
	if err != nil || len(history) != 2 || history[0].ID != sent[0].ID || history[1].ID != sent[1].ID {
		t.Fatalf("sender history lost sent copies: %+v (%v)", history, err)
	}
	inbox, err := api.Inbox(from, api.ListInput{})
	if err != nil || len(inbox) != 0 {
		t.Fatalf("expected no sender inbox copy, got %+v (%v)", inbox, err)
	}
}
