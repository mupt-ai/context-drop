package slack_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
)

func newFakeSlackServer(t *testing.T, fs *fakeSlack) string {
	t.Helper()
	srv := httptest.NewServer(fs)
	t.Cleanup(srv.Close)
	return srv.URL
}

func poolCode(err error) string {
	var pe *pool.Error
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

func (o *staffed) people(t *testing.T) (desk *fakeMachine, c pool.Client) {
	t.Helper()
	desk = &fakeMachine{Name: "desk", AgentList: []pool.Agent{agent("desk", "cc-00000002", "/work/site", "main", "", "2026-11-17T10:00:00Z")}}
	c = o.Join(desk)
	db := o.Server.Store().DB()
	ts := time.Now().UTC().Format(time.RFC3339)
	for _, p := range []struct{ id, name, machine string }{{"u_ada", "Ada", "laptop"}, {"u_bob", "Bob", "desk"}} {
		if _, err := db.Exec(`INSERT INTO users (id, email, name, created_at) VALUES (?, ?, ?, ?)`, p.id, p.id+"@example.com", p.name, ts); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO machine_owners (org, machine, user_id) VALUES ('acme', ?, ?)`, p.machine, p.id); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO org_members (org, user_id, role, added_at) VALUES ('acme', ?, 'member', ?)`, p.id, ts); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	if err := o.c.Post(ctx, "slack/members", map[string]string{"op": "add", "user": "@alex"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Post(ctx, "slack/members", map[string]string{"op": "add", "user": "@bob"}, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the desk's agents", func() bool { return len(o.Server.Agents("acme")) == 2 })
	return desk, c
}

func TestADMToTheAppIsAnsweredByTheHireAsTheApp(t *testing.T) {
	o := staffedOrg(t)
	o.ops(t)
	o.dm(t, "E1", "what is everyone doing?", "1700000020.000000")
	waitFor(t, "the hire's answer on Slack", func() bool { return len(o.posts()) == 1 })
	got := o.posts()[0]
	if got["channel"] != "D0000ALX" || got["text"] != "you said: what is everyone doing?" || got["thread_ts"] != nil {
		t.Fatalf("it posted %v, want its answer in the DM and nothing added to it", got)
	}
	if got["username"] != nil || got["icon_url"] != nil {
		t.Fatalf("it posted under %v, want the app's own name and picture", got["username"])
	}
	if o.laptop.SentCount() != 0 {
		t.Fatal("the DM also went to an agent on a machine")
	}
}

func TestAMentionIsAnsweredInAThreadThatStaysTheHires(t *testing.T) {
	o := staffedOrg(t)
	o.ops(t)
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "lunch?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000030.000000"})
	o.slackEvent(t, "E2", map[string]any{"type": "message", "user": "U0000ALX", "text": "<@U0000BOT> who has the login bug?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000031.000000"})
	waitFor(t, "the answer to the mention", func() bool { return len(o.posts()) == 1 })
	if got := o.posts()[0]; got["channel"] != "C0000DEP" || got["thread_ts"] != "1700000031.000000" {
		t.Fatalf("it posted %v, want a reply in a thread under the mention", got)
	}
	waitFor(t, "the thread to be routed to the hire", func() bool {
		var st struct{ Routes []struct{ TS string } }
		ok, _ := o.Server.Store().GetExtension("slack", "acme", &st)
		return ok && slices.ContainsFunc(st.Routes, func(r struct{ TS string }) bool { return r.TS == "1700000031.000000" })
	})
	o.slackEvent(t, "E3", map[string]any{"type": "message", "user": "U0000ALX", "text": "and the signup one?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000032.000000", "thread_ts": "1700000031.000000"})
	waitFor(t, "the answer in the thread", func() bool { return len(o.posts()) == 2 })
	if got := o.posts()[1]; got["text"] != "you said: and the signup one?" || got["thread_ts"] != "1700000031.000000" {
		t.Fatalf("it posted %v, want the thread's next answer", got)
	}
}

func TestAnAgentsThreadStaysItsOwnWhileTheDMGoesToTheHire(t *testing.T) {
	agents := newAgents(t, "")
	o := staffedOrg(t, agents)
	front := o.ops(t)
	ctx := context.Background()
	out, err := o.c.Send(ctx, pool.SendRequest{To: "@alex", Text: "Which region?", Agent: "cc-00000001"})
	if err != nil {
		t.Fatal(err)
	}
	ts := strings.TrimPrefix(out.Results[0].ID, "slack:D0000ALX/")
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "us-east", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000041.000000", "thread_ts": ts})
	waitFor(t, "the thread reply to reach the agent", func() bool { return o.laptop.SentCount() == 1 })
	o.dm(t, "E2", "actually eu-west", "1700000042.000000")
	got := turnOf(t, fakeWorkerOf(t, agents), "ts: 1700000042.000000")
	if pool.AgentPrefix+got.Agent != front || !strings.Contains(got.Text, "actually eu-west") || !strings.Contains(got.Text, "Agent laptop/cc-00000001 last messaged this person") {
		t.Fatalf("%s was told %q, want %s to get the message and the agent that may be waiting on the answer", got.Agent, got.Text, front)
	}
	if o.laptop.SentCount() != 1 {
		t.Fatal("the DM outside the agent's thread reached the agent as well")
	}
}

func TestWithNoHireAMentionNobodyWaitsOnIsToldSo(t *testing.T) {
	o := staffedOrg(t)
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "<@U0000BOT> status?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000050.000000"})
	waitFor(t, "a reply to the mention", func() bool { return len(o.posts()) == 1 })
	if got := o.posts()[0]; !strings.Contains(got["text"].(string), "No agent is waiting") {
		t.Fatalf("the mention got %v, want to be told nobody is waiting", got)
	}
}

func TestATakenAwayToolIsNotTheHiresToUse(t *testing.T) {
	o := staffedOrg(t)
	front := o.create(t, o.c, hires.Settings{Name: "ops", Deny: []string{"message_agent"}})
	ctx := context.Background()
	if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: front}, Text: "ping", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	o.dm(t, "E1", "still there?", "1700000060.000000")
	waitFor(t, "the hire's answer on Slack", func() bool { return len(o.posts()) == 1 })
	if o.laptop.SentCount() != 0 {
		t.Fatal("it messaged an agent without the tool for it")
	}
}

func TestAHirePostsOnlyInTheChannelsItWasGiven(t *testing.T) {
	o := staffedOrg(t)
	front := o.ops(t)
	ctx := context.Background()
	send := func(text string) {
		t.Helper()
		if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: front}, Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	send("post in C0000DEP: the deploy is out")
	if got := said(t, o.c, front, "tool message_slack:"); !strings.Contains(got, "refused") || !strings.Contains(got, "was not given channel C0000DEP") {
		t.Fatalf("posting in a channel it was not given said %q, want it refused", got)
	}
	if len(o.posts()) != 0 {
		t.Fatalf("it posted %v in a channel it was not given", o.posts())
	}
	if err := o.c.Post(ctx, "agents/edit", hires.Settings{Name: "ops", Channels: []string{"C0000DEP"}}, nil); err != nil {
		t.Fatal(err)
	}
	send("post in C0000DEP: now it is out")
	waitFor(t, "the post in the channel it was given", func() bool { return len(o.posts()) == 1 })
	if got := o.posts()[0]; got["channel"] != "C0000DEP" || got["text"] != "now it is out" {
		t.Fatalf("it posted %v", got)
	}
}

func TestTrafficInAChannelDoesNotGiveAHireThatChannel(t *testing.T) {
	o := staffedOrg(t)
	front := o.ops(t)
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "lunch?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000030.000000"})
	time.Sleep(300 * time.Millisecond)
	if _, err := o.c.Send(context.Background(), pool.SendRequest{Target: pool.Selector{ID: front}, Text: "post in C0000DEP: hello"}); err != nil {
		t.Fatal(err)
	}
	if got := said(t, o.c, front, "tool message_slack:"); !strings.Contains(got, "refused") {
		t.Fatalf("posting in a channel that only had traffic said %q, want it refused", got)
	}
	if len(o.posts()) != 0 {
		t.Fatalf("it posted %v", o.posts())
	}
}

func TestAPersonsDMGoesToTheirOwnHireAndEveryoneElsesToTheOrgs(t *testing.T) {
	agents := newAgents(t, "")
	o := staffedOrg(t, agents)
	w := fakeWorkerOf(t, agents)
	o.people(t)
	orgAgent := o.ops(t)
	mine := o.create(t, o.c, hires.Settings{Name: "ada", Machines: []string{"laptop"}})
	// An upgrade preserves an existing creator DM route without implicitly assigning one to new hires.
	var saved map[string]any
	if err := o.Server.Store().UpdateExtension(t.Context(), "agents", "acme", &saved, func() error {
		a := saved["agents"].(map[string]any)["ada"].(map[string]any)
		delete(a, "permissions")
		a["personal"] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	o.dm(t, "E1", "what am I on today?", "1700000070.000000")
	if got := turnOf(t, w, "ts: 1700000070.000000"); pool.AgentPrefix+got.Agent != mine || !strings.Contains(got.Text, "what am I on today?") {
		t.Fatalf("%s was told %q, want Ada's hire %s to take her DM", got.Agent, got.Text, mine)
	}
	o.slackEvent(t, "E2", map[string]any{"type": "message", "user": "U0000BOB", "text": "who is on call?", "channel": "D0000BOB", "channel_type": "im", "ts": "1700000071.000000"})
	if got := turnOf(t, w, "ts: 1700000071.000000"); pool.AgentPrefix+got.Agent != orgAgent || !strings.Contains(got.Text, "who is on call?") {
		t.Fatalf("%s was told %q, want the org's hire %s to take Bob's DM", got.Agent, got.Text, orgAgent)
	}
	if slices.ContainsFunc(w.Given(), func(got workerTurn) bool {
		return pool.AgentPrefix+got.Agent == orgAgent && strings.Contains(got.Text, "ts: 1700000070.000000")
	}) {
		t.Fatal("Ada's DM reached the org's hire too")
	}
}

func TestHireReachesOnlyGrantedPeopleAndMachines(t *testing.T) {
	o := staffedOrg(t)
	_, desk := o.people(t)
	mine := o.create(t, o.c, hires.Settings{Name: "ada", Machines: []string{"laptop"}})
	ctx := context.Background()
	send := func(c pool.Client, text string) error {
		_, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: mine}, Text: text})
		return err
	}
	if err := send(o.c, "list agents"); err != nil {
		t.Fatal(err)
	}
	if got := said(t, o.c, mine, "tool list_agents:"); !strings.Contains(got, "laptop/cc-00000001") || strings.Contains(got, "desk/") {
		t.Fatalf("Ada's hire listed %q, want her laptop's agent and none of Bob's", got)
	}
	if err := send(o.c, "post in @bob: hello"); err != nil {
		t.Fatal(err)
	}
	if got := said(t, o.c, mine, "tool message_slack:"); !strings.Contains(got, "messages only Ada directly") {
		t.Fatalf("DMing Bob said %q, want it refused", got)
	}
	if err := send(o.c, "post in @alex: hello"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the DM to Ada", func() bool { return len(o.posts()) == 1 })
	if err := send(desk, "do this for me"); poolCode(err) != "forbidden" {
		t.Fatalf("a message from Bob's machine: %v, want it refused", err)
	}
}

func TestRecreatedHireDoesNotInheritOldSlackThreads(t *testing.T) {
	o := staffedOrg(t)
	ctx := context.Background()
	o.ops(t)
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "<@U0000BOT> who has the login bug?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000031.000000"})
	waitFor(t, "the thread to be routed to the hire", func() bool {
		var st struct{ Routes []struct{ TS string } }
		ok, _ := o.Server.Store().GetExtension("slack", "acme", &st)
		return ok && slices.ContainsFunc(st.Routes, func(r struct{ TS string }) bool { return r.TS == "1700000031.000000" })
	})
	if err := o.c.Post(ctx, "agents/remove", map[string]string{"name": "ops"}, nil); err != nil {
		t.Fatal(err)
	}
	fresh := o.ops(t)
	o.slackEvent(t, "E2", map[string]any{"type": "message", "user": "U0000ALX", "text": "and the signup one?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000032.000000", "thread_ts": "1700000031.000000"})
	time.Sleep(300 * time.Millisecond)
	res, err := o.c.Read(ctx, fresh, pool.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(res.Entries, func(e pool.Entry) bool { return strings.Contains(e.Text, "and the signup one?") }) {
		t.Fatal("the new hire took a reply in the old one's thread")
	}
}

// A Slack message is from the person whose machine linked that Slack account, and the hire's
// turn is theirs: list_machines tells Alex, linked from Ada's laptop, that the laptop is whose he works for,
// and Bob that the desk is.
func TestASlackMessageIsFromThePersonWhoLinkedTheAccount(t *testing.T) {
	o := staffedOrg(t)
	o.people(t)
	ops := o.ops(t)
	o.slackEvent(t, "EVREQ1", map[string]any{"type": "message", "user": "U0000ALX", "text": "call list_machines {}", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000950.000000"})
	adaScope, got := o.slackTool(t, ops, "1700000950.000000", "list_machines")
	if !strings.Contains(got, "laptop: owned by Ada, who you are working for now") || strings.Contains(got, "desk: owned by Bob, who you are working for now") {
		t.Fatalf("for Alex, linked from Ada's laptop, list_machines said %q", got)
	}
	o.slackEvent(t, "EVREQ2", map[string]any{"type": "message", "user": "U0000BOB", "text": "call list_machines {}", "channel": "D0000BOB", "channel_type": "im", "ts": "1700000951.000000"})
	bobScope, got := o.slackTool(t, ops, "1700000951.000000", "list_machines")
	if !strings.Contains(got, "desk: owned by Bob, who you are working for now") || strings.Contains(got, "laptop: owned by Ada, who you are working for now") {
		t.Fatalf("for Bob, list_machines said %q", got)
	}
	if adaScope == bobScope {
		t.Fatal("Ada and Bob unexpectedly shared a private journal")
	}
}
