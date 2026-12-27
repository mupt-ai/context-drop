package slack_test

import (
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/require"

	"contextdrop.dev/context-drop/api/orgserver"
	"contextdrop.dev/context-drop/internal/pool"
)

func (f *fakeSlack) reactions(method, ts string) []string {
	var out []string
	for _, a := range f.called("reactions." + method) {
		if a["timestamp"] == ts {
			out = append(out, a["name"].(string))
		}
	}
	return out
}

func (f *fakeSlack) posted(text string) []string {
	var out []string
	for _, m := range f.called("chat.postMessage") {
		if s, _ := m["text"].(string); strings.Contains(s, text) {
			out = append(out, s)
		}
	}
	return out
}

func TestThreadReceiptsTrackDeliverySlowAndEndedAgents(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	ctx := t.Context()
	laptop.Mu.Lock()
	laptop.Confirms = true
	laptop.AgentList = append(laptop.AgentList, agent("laptop", "cc-00000002", "/work/app", "main", "", "2026-11-17T10:00:00Z"))
	laptop.Mu.Unlock()
	out, err := c.Send(ctx, pool.SendRequest{To: "#deploys", Text: "May I ship v2?", Agent: "cc-00000001"})
	require.NoError(t, err)
	threadID := out.Results[0].ID
	if _, err := c.Send(ctx, pool.SendRequest{To: threadID, Text: "I'm on it too", Agent: "cc-00000002"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "both agents and initial relay", func() bool { return len(o.Server.Agents("acme")) == 2 && laptop.SentCount() == 1 })
	laptop.Mu.Lock()
	laptop.Sent = nil
	laptop.Mu.Unlock()
	thread := strings.TrimPrefix(threadID, "slack:C0000DEP/")

	// Delivered stays incoming_envelope until first TakeIn (adds eyes) and comes off once both take it in.
	const ts1 = "1700000011.000000"
	o.slackEvent(t, "E1", threadEvent("U0000ALX", "C0000DEP", thread, "ship it", ts1))
	waitFor(t, "delivered to both", func() bool { return laptop.SentCount() == 2 && len(fs.reactions("add", ts1)) == 1 })
	time.Sleep(100 * time.Millisecond)
	if got := fs.reactions("add", ts1); len(got) != 1 || got[0] != "incoming_envelope" {
		t.Fatalf("reactions before TakeIn: %v", got)
	}
	laptop.TakeIn("cc-00000001", "ship it")
	waitFor(t, "eyes added", func() bool { return len(fs.reactions("add", ts1)) == 2 })
	time.Sleep(100 * time.Millisecond)
	if add, rem := fs.reactions("add", ts1), fs.reactions("remove", ts1); add[1] != "eyes" || len(rem) != 0 {
		t.Fatalf("after first TakeIn: add=%v remove=%v", add, rem)
	}
	laptop.TakeIn("cc-00000002", "ship it")
	waitFor(t, "incoming_envelope removed", func() bool { return len(fs.reactions("remove", ts1)) == 1 })
	if got := fs.reactions("remove", ts1); got[0] != "incoming_envelope" {
		t.Fatalf("removed %v, want incoming_envelope", got)
	}

	// Slow agents (working/blocked) are reported once across multiple messages, then catch up cleanly.
	laptop.Mu.Lock()
	laptop.AgentList[0].Status, laptop.AgentList[1].Status = "working", "blocked"
	laptop.Mu.Unlock()
	waitFor(t, "agents' status", func() bool { return o.Server.AgentStatus("acme", "laptop/cc-00000002") == "blocked" })
	for i, text := range []string{"ship it", "actually, wait", "ok now ship it"} {
		ts := "170000002" + string(rune('0'+i)) + ".000000"
		o.slackEvent(t, "E"+ts, threadEvent("U0000ALX", "C0000DEP", thread, text, ts))
	}
	waitFor(t, "slow notice", func() bool { return len(fs.posted("will see your message")) > 0 })
	time.Sleep(2 * orgserver.ReadSlow())
	if n := fs.posted("will see your message"); len(n) != 1 ||
		!strings.Contains(n[0], "`laptop/cc-00000001` is busy with a long task") ||
		!strings.Contains(n[0], "`laptop/cc-00000002` is waiting on someone at its terminal") {
		t.Fatalf("slow notices: %q", n)
	}
	for _, id := range []string{"cc-00000001", "cc-00000002"} {
		laptop.TakeIn(id, "ship it")
		laptop.TakeIn(id, "wait")
	}
	waitFor(t, "slow messages seen", func() bool {
		return len(fs.reactions("remove", "1700000020.000000")) > 0 && len(fs.reactions("remove", "1700000021.000000")) > 0 && len(fs.reactions("remove", "1700000022.000000")) > 0
	})
	require.Equal(t, len(fs.posted("will see your message")), 1)

	// Ended agent is reported once; replies keep reaching the remaining live agent.
	before := laptop.SentCount()
	o.slackEvent(t, "E30", threadEvent("U0000ALX", "C0000DEP", thread, "ping one", "1700000030.000000"))
	o.slackEvent(t, "E31", threadEvent("U0000ALX", "C0000DEP", thread, "ping two", "1700000031.000000"))
	waitFor(t, "both delivered to both", func() bool { return laptop.SentCount() == before+4 })
	laptop.Mu.Lock()
	laptop.AgentList = laptop.AgentList[1:]
	laptop.Mu.Unlock()
	waitFor(t, "ended notice", func() bool { return len(fs.posted("ended before it saw your message")) > 0 })
	time.Sleep(2 * orgserver.ReadSlow())
	if n := fs.posted("ended"); len(n) != 1 || !strings.Contains(n[0], "laptop/cc-00000001") || !strings.Contains(n[0], "other agents still will") {
		t.Fatalf("ended notices: %q", n)
	}
	o.slackEvent(t, "E32", threadEvent("U0000ALX", "C0000DEP", thread, "still there?", "1700000032.000000"))
	waitFor(t, "reply reaches live agent", func() bool { return laptop.SentCount() == before+5 })
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, len(fs.posted("ended")), 1)
}

func TestAMachineThatCannotTellLeavesAMessageDelivered(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	laptop.Mu.Lock()
	laptop.AgentList[0].Status = "working"
	laptop.Mu.Unlock()
	_, err := c.Send(t.Context(), pool.SendRequest{To: "@alex", Text: "Which region?", Agent: "cc-00000001"})
	require.NoError(t, err)
	const ts = "1700000041.000000"
	o.slackEvent(t, "E2", msgEvent("U0000ALX", "D0000ALX", "us-east", ts))
	waitFor(t, "reply reaches agent", func() bool { return laptop.SentCount() == 1 })
	time.Sleep(3 * orgserver.ReadSlow())
	if got := fs.reactions("add", ts); len(got) != 1 || got[0] != "incoming_envelope" || len(fs.posted("your message")) != 0 {
		t.Fatalf("non-confirming machine: reactions=%v notices=%v", got, fs.posted("your message"))
	}
}
