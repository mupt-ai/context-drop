package orgserver

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

func init() {
	// Agents here are slow after a moment, not minutes, and receipts are checked often.
	readSlow = 300 * time.Millisecond
	receiptEvery = 20 * time.Millisecond
}

// reactions lists the reactions added to (or, with remove, taken off) one Slack message, in order.
func (f *fakeSlack) reactions(method, ts string) []string {
	var out []string
	for _, a := range f.called("reactions." + method) {
		if a["timestamp"] == ts {
			out = append(out, a["name"].(string))
		}
	}
	return out
}

// posted lists what was posted to Slack that holds text.
func (f *fakeSlack) posted(text string) []string {
	var out []string
	for _, m := range f.called("chat.postMessage") {
		if s, _ := m["text"].(string); strings.Contains(s, text) {
			out = append(out, s)
		}
	}
	return out
}

// twoAgentThread is a thread both of the laptop's agents posted in, on a machine that tells when its
// agents take messages in.
func twoAgentThread(t *testing.T) (*org, *fakeSlack, *fakeMachine, string) {
	t.Helper()
	o, fs, laptop, c := slackOrg(t)
	ctx := context.Background()
	laptop.mu.Lock()
	laptop.confirms = true
	laptop.agents = append(laptop.agents, agent("laptop", "cc-00000002", "/work/app", "main", "", "2026-11-17T10:00:00Z"))
	laptop.mu.Unlock()
	out, err := c.Send(ctx, pool.SendRequest{Slack: "#deploys", Text: "May I ship v2?", Agent: "cc-00000001"})
	if err != nil {
		t.Fatal(err)
	}
	thread := out.Results[0].ID
	if _, err := c.Send(ctx, pool.SendRequest{Slack: thread, Text: "I'm on it too", Agent: "cc-00000002"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the second agent to show", func() bool { return len(o.server.agents("acme")) == 2 })
	return o, fs, laptop, strings.TrimPrefix(thread, "slack:C0000DEP/")
}

func TestASlackMessageIsMarkedSeenOnlyOnceAnAgentTakesItIn(t *testing.T) {
	o, fs, laptop, thread := twoAgentThread(t)
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000AVY", "text": "ship it", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000011.000000", "thread_ts": thread})
	waitFor(t, "the message to reach both agents", func() bool { return laptop.sentCount() == 2 })
	waitFor(t, "the message to show it was delivered", func() bool { return len(fs.reactions("add", "1700000011.000000")) == 1 })
	time.Sleep(100 * time.Millisecond)
	if got := fs.reactions("add", "1700000011.000000"); len(got) != 1 || got[0] != "incoming_envelope" {
		t.Fatalf("reactions %v before any agent took it in, want only delivered", got)
	}

	// One agent takes it in: seen, and still delivered to the other.
	laptop.takeIn("cc-00000001", "ship it")
	waitFor(t, "the message to show it was seen", func() bool { return len(fs.reactions("add", "1700000011.000000")) == 2 })
	if got := fs.reactions("add", "1700000011.000000"); got[1] != "eyes" {
		t.Fatalf("reactions %v, want delivered then seen", got)
	}
	time.Sleep(100 * time.Millisecond)
	if got := fs.reactions("remove", "1700000011.000000"); len(got) != 0 {
		t.Fatalf("took off %v while an agent had yet to take it in", got)
	}
	// Then the other: only seen is left.
	laptop.takeIn("cc-00000002", "ship it")
	waitFor(t, "delivered to come off once both took it in", func() bool { return len(fs.reactions("remove", "1700000011.000000")) == 1 })
	if got := fs.reactions("remove", "1700000011.000000"); got[0] != "incoming_envelope" {
		t.Fatalf("took off %v, want delivered", got)
	}
}

func TestASlowAgentIsReportedOnceInAThreadThenSeesTheMessages(t *testing.T) {
	o, fs, laptop, thread := twoAgentThread(t)
	laptop.mu.Lock()
	laptop.agents[0].Status = "working" // in a long tool call, or a Codex turn
	laptop.agents[1].Status = "blocked" // on a permission prompt
	laptop.mu.Unlock()
	waitFor(t, "the agents' status", func() bool { return o.server.agentStatus("acme", "laptop/cc-00000002") == "blocked" })
	for i, text := range []string{"ship it", "actually, wait", "ok now ship it"} {
		ts := "170000002" + string(rune('0'+i)) + ".000000"
		o.slackEvent(t, "E"+ts, map[string]any{"type": "message", "user": "U0000AVY", "text": text, "channel": "C0000DEP", "channel_type": "channel", "ts": ts, "thread_ts": thread})
	}
	waitFor(t, "the agents to be reported slow", func() bool { return len(fs.posted("will see your message")) > 0 })
	time.Sleep(2 * readSlow)
	notices := fs.posted("will see your message")
	if len(notices) != 1 {
		t.Fatalf("%d slow notices for three messages, want one:\n%s", len(notices), strings.Join(notices, "\n---\n"))
	}
	if !strings.Contains(notices[0], "`laptop/cc-00000001` is busy with a long task") || !strings.Contains(notices[0], "`laptop/cc-00000002` is waiting on someone at its terminal") {
		t.Fatalf("notice %q, want each agent and what it is doing", notices[0])
	}

	// They take the messages in: each is marked seen, and the thread hears nothing more.
	for _, agent := range []string{"cc-00000001", "cc-00000002"} {
		laptop.takeIn(agent, "ship it")
		laptop.takeIn(agent, "wait")
	}
	waitFor(t, "every message to be seen", func() bool {
		return len(fs.reactions("remove", "1700000020.000000")) > 0 && len(fs.reactions("remove", "1700000021.000000")) > 0 && len(fs.reactions("remove", "1700000022.000000")) > 0
	})
	if n := len(fs.posted("will see your message")); n != 1 {
		t.Fatalf("%d slow notices after the agents caught up, want one", n)
	}
}

func TestReceiptsSentTogetherComeDueTogether(t *testing.T) {
	sent := time.UnixMilli(1_700_000_000_000)
	grid := checkAfter(0)
	// Two receipts sent at the same moment and checked a moment apart are next due at the same time,
	// before readSlow and after it, where checks grow further apart.
	for _, waited := range []time.Duration{0, receiptEvery, readSlow - receiptEvery, readSlow + receiptEvery, 40 * time.Minute} {
		a, b := nextCheck(sent, sent.Add(waited)), nextCheck(sent, sent.Add(waited+time.Millisecond))
		if !a.Equal(b) {
			t.Errorf("after %v: next checks %v and %v after sending, want the same", waited, a.Sub(sent), b.Sub(sent))
		}
		if !a.After(sent.Add(waited)) || a.Sub(sent)%grid != 0 {
			t.Errorf("after %v: next check %v after sending, want a later multiple of %v", waited, a.Sub(sent), grid)
		}
	}
}

func TestServersSharingADatabaseClaimAMessagesReceiptsWhole(t *testing.T) {
	store := testStore(t)
	a, b := New(store, "admin-secret", nil), New(store, "admin-secret", nil)
	agents := []string{"laptop/cc-00000001", "laptop/cc-00000002", "devbox/cx-00000003", "devbox/cx-00000004"}
	due := func(message string) []dueReceipt {
		rows, err := store.db.Query(`SELECT id, org, agent, sent, check_at, ext, message FROM receipts WHERE message = ?`, message)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []dueReceipt
		for rows.Next() {
			var d dueReceipt
			if err := rows.Scan(&d.id, &d.org, &d.agent, &d.sent, &d.next, &d.ext, &d.message); err != nil {
				t.Fatal(err)
			}
			out = append(out, d)
		}
		return out
	}
	for i := range 50 {
		message := fmt.Sprintf("C0000DEP/17000001%02d.000000", i)
		for _, id := range agents {
			a.watch("acme", id, "ship it", pool.SendResult{At: 1}, "slack", extensions.Watch{Message: message, Conversation: "C0000DEP/1700000000.000000"}, "")
		}
		found := due(message)
		if len(found) != len(agents) || found[0].sent != found[len(found)-1].sent {
			t.Fatalf("receipts %+v, want one for each agent, sent together", found)
		}
		// Both servers find the receipts due, the database handing each the ones due at the same time in
		// its own order, and claim them at the same moment.
		reversed := slices.Clone(found)
		slices.Reverse(reversed)
		now := time.Now().Add(time.Minute)
		var byA, byB []receipt
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); byA = a.claimReceipts(context.Background(), found, now) }()
		go func() { defer wg.Done(); byB = b.claimReceipts(context.Background(), reversed, now) }()
		wg.Wait()
		if len(byA)+len(byB) != len(agents) || (len(byA) > 0 && len(byB) > 0) {
			t.Fatalf("message %d: one server claimed %d receipts and the other %d, want one server to claim all %d", i, len(byA), len(byB), len(agents))
		}
	}
}

func TestAnAgentThatEndsBeforeSeeingAMessageIsReportedOnce(t *testing.T) {
	o, fs, laptop, thread := twoAgentThread(t)
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000AVY", "text": "ship it", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000030.000000", "thread_ts": thread})
	o.slackEvent(t, "E2", map[string]any{"type": "message", "user": "U0000AVY", "text": "hello?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000031.000000", "thread_ts": thread})
	waitFor(t, "both messages to reach both agents", func() bool { return laptop.sentCount() == 4 })
	laptop.mu.Lock()
	laptop.agents = laptop.agents[1:]
	laptop.mu.Unlock()
	waitFor(t, "the thread to hear the agent ended", func() bool { return len(fs.posted("ended before it saw your message")) > 0 })
	time.Sleep(2 * readSlow)
	notices := fs.posted("ended")
	if len(notices) != 1 || !strings.Contains(notices[0], "laptop/cc-00000001") || !strings.Contains(notices[0], "other agents still will") {
		t.Fatalf("notices %q, want one naming the ended agent", notices)
	}
	// Replies go only to the agent still there.
	o.slackEvent(t, "E3", map[string]any{"type": "message", "user": "U0000AVY", "text": "still there?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000032.000000", "thread_ts": thread})
	waitFor(t, "the reply to reach the live agent", func() bool { return laptop.sentCount() == 5 })
	time.Sleep(100 * time.Millisecond)
	if n := len(fs.posted("ended")); n != 1 {
		t.Fatalf("%d ended notices, want one", n)
	}
}

func TestAMachineThatCannotTellLeavesAMessageDelivered(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	laptop.mu.Lock()
	laptop.agents[0].Status = "working"
	laptop.mu.Unlock()
	if _, err := c.Send(context.Background(), pool.SendRequest{Slack: "@avyay", Text: "Which region?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	o.slackEvent(t, "E2", map[string]any{"type": "message", "user": "U0000AVY", "text": "us-east", "channel": "D0000AVY", "channel_type": "im", "ts": "1700000041.000000"})
	waitFor(t, "the reply to reach the agent", func() bool { return laptop.sentCount() == 1 })
	time.Sleep(3 * readSlow)
	if got := fs.reactions("add", "1700000041.000000"); len(got) != 1 || got[0] != "incoming_envelope" {
		t.Fatalf("reactions %v from a machine that can't tell, want delivered and nothing more", got)
	}
	if n := len(fs.posted("your message")); n != 0 {
		t.Fatalf("%d notices about a machine that can't tell", n)
	}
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

// A full batch can end partway through one message's receipts; those are left for the next pass, so the
// message's agents are judged, and reported slow, together. A batch that is all one message is kept.
func TestAFullBatchLeavesAMessageItCutForTheNextPass(t *testing.T) {
	due := func(message string, n int) []dueReceipt {
		var out []dueReceipt
		for i := range n {
			out = append(out, dueReceipt{receipt: receipt{id: fmt.Sprintf("%s-%03d", message, i), org: "acme", ext: "slack", message: message, sent: 1}, next: 2})
		}
		return out
	}
	full := append(due("m1", receiptBatch-3), due("m2", 3)...)
	if got := wholeGroups(full); len(got) != receiptBatch-3 || got[len(got)-1].message != "m1" {
		t.Errorf("kept %d receipts, ending with %s; want m1's %d", len(got), got[len(got)-1].message, receiptBatch-3)
	}
	if got := wholeGroups(due("m1", receiptBatch)); len(got) != receiptBatch {
		t.Errorf("one message's batch kept %d receipts, want all %d", len(got), receiptBatch)
	}
	if got := wholeGroups(due("m2", 3)); len(got) != 3 {
		t.Errorf("a batch that is not full kept %d receipts, want 3", len(got))
	}
}
