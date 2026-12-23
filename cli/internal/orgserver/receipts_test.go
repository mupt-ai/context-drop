package orgserver

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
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

// slowExt keeps how many slow agents each batch of receipts it hears names, by message. A batch is one
// notice in the conversation.
type slowExt struct {
	*fakeExt
	mu    sync.Mutex
	heard map[string][]int
}

func (e *slowExt) Receipts(_ context.Context, _ string, rs []extensionapi.Receipt) {
	named := map[string]int{}
	for _, r := range rs {
		if r.State == extensionapi.ReceiptSlow {
			named[r.Message]++
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for m, n := range named {
		e.heard[m] = append(e.heard[m], n)
	}
}

// notices is how many agents each notice about a message named, and how many they named in all.
func (e *slowExt) notices(message string) (each []int, named int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, n := range e.heard[message] {
		each, named = append(each, n), named+n
	}
	return each, named
}

// slowMessage has the server watch one message to each agent, all of them long slow to take it in.
func slowMessage(t *testing.T, s *Server, message string, agents ...string) {
	t.Helper()
	for _, id := range agents {
		if !s.watch("acme", id, "ship it", pool.SendResult{At: 1}, "demo", extensionapi.Watch{Message: message, Conversation: message}, "") {
			t.Fatal("not watching the message")
		}
	}
	ago := 2 * readSlow.Milliseconds()
	if _, err := s.store.db.Exec(`UPDATE receipts SET sent = sent - ?, check_at = check_at - ? WHERE message = ?`, ago, ago, message); err != nil {
		t.Fatal(err)
	}
}

// Servers sharing a database check receipts at the same moment; one of them names every slow agent.
// Only on Postgres do their queries truly overlap (see testStore).
func TestServersSharingADatabaseNameAMessagesSlowAgentsInOneNotice(t *testing.T) {
	store := testStore(t)
	ext := &slowExt{fakeExt: newFakeExt("demo", "Demo"), heard: map[string][]int{}}
	servers := []*Server{New(store, "admin-secret", nil), New(store, "admin-secret", nil)}
	for _, s := range servers {
		s.Extensions = []extensionapi.Extension{ext}
	}
	agents := []string{"laptop/cc-00000001", "laptop/cc-00000002", "devbox/cx-00000003", "devbox/cx-00000004"}
	for i := range 100 {
		message := fmt.Sprintf("C0000DEP/%d", i)
		slowMessage(t, servers[0], message, agents...)
		waitFor(t, "every slow agent to be named", func() bool {
			var wg sync.WaitGroup
			for _, s := range servers {
				wg.Add(1)
				go func() { defer wg.Done(); s.checkReceipts(context.Background()) }()
			}
			wg.Wait()
			_, named := ext.notices(message)
			return named == len(agents)
		})
		if each, _ := ext.notices(message); len(each) != 1 {
			t.Errorf("message %d: notices naming %v agents, want one naming all %d", i, each, len(agents))
		}
	}
}

func TestAMessagesSlowReceiptsAreClaimedTogetherOrNotAtAll(t *testing.T) {
	store := testStore(t)
	s := New(store, "admin-secret", nil)
	slowMessage(t, s, "C0000DEP/1", "laptop/cc-00000001", "laptop/cc-00000002", "devbox/cx-00000003")
	now := time.Now()
	look := func() []due {
		t.Helper()
		rows, err := store.db.Query(`SELECT id, org, agent, sent, check_at, ext, message, conv FROM receipts WHERE state = '' AND check_at <= ? ORDER BY id`, now.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []due
		for rows.Next() {
			var d due
			if err := rows.Scan(&d.id, &d.org, &d.agent, &d.sent, &d.next, &d.ext, &d.message, &d.conv); err != nil {
				t.Fatal(err)
			}
			out = append(out, d)
		}
		return out
	}
	found := look()
	if len(found) != 3 {
		t.Fatalf("%d receipts due, want 3", len(found))
	}
	// Another server claims the last of them after this one looked.
	if got := s.claimReceipts(context.Background(), now, found[2:]); len(got) != 1 {
		t.Fatalf("claimed %d receipts, want the one", len(got))
	}
	if got := s.claimReceipts(context.Background(), now, s.withSlow(context.Background(), now, found)); len(got) != 0 {
		t.Fatalf("claimed %d of a message's receipts when another server had one, want none", len(got))
	}
	// The rest are still due, and the next pass claims all three.
	if found = look(); len(found) != 2 {
		t.Fatalf("%d receipts still due, want 2", len(found))
	}
	if got := s.claimReceipts(context.Background(), now, s.withSlow(context.Background(), now, found)); len(got) != 3 {
		t.Fatalf("the next pass claimed %d receipts, want all 3", len(got))
	}
}
