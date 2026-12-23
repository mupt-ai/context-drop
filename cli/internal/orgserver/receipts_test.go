package orgserver

import (
	"context"
	"net/http"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/pool"
)

func init() {
	// Agents here are slow after a moment, not minutes, and receipts are checked often.
	readSlow = 300 * time.Millisecond
	receiptEvery = 20 * time.Millisecond
}

func TestTheConsoleShowsWhenAnAgentReadAMessage(t *testing.T) {
	o := newOrg(t)
	ctx := context.Background()
	laptop := o.join(&fakeMachine{name: "laptop", agents: []pool.Agent{agent("laptop", "cc-00000001", "/work/app", "main", "", "")}})
	worker := &fakeMachine{name: "devbox", confirms: true, agents: []pool.Agent{agent("devbox", "cx-00000003", "/work/api", "main", "", "")}}
	o.join(worker)
	waitFor(t, "both machines to report", func() bool { return len(o.server.agents("acme")) == 2 })
	b := o.console(laptop)
	if _, err := laptop.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: "devbox/cx-00000003"}, Text: "rebase on main", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	message := func() ChatMessage {
		var page chatPageOf
		if code := b.call("GET", "chat/messages", true, nil, &page); code != http.StatusOK || len(page.Messages) != 1 {
			t.Fatalf("messages: %d %+v", code, page)
		}
		return page.Messages[0]
	}
	if m := message(); m.Receipt != "waiting" || m.ReadAt != 0 {
		t.Fatalf("message %+v, want delivered and not yet read", m)
	}
	worker.takeIn("cx-00000003", "rebase on main")
	waitFor(t, "the message to show it was read", func() bool { return message().Receipt == "read" })
	if m := message(); m.ReadAt < m.At {
		t.Fatalf("read at %d, before it was sent at %d", m.ReadAt, m.At)
	}
}
