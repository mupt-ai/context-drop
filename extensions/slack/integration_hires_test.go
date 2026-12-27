package slack_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/require"

	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
)

func (o *staffed) people(t *testing.T) pool.Client {
	t.Helper()
	desk := &fakeMachine{Name: "desk", AgentList: []pool.Agent{agent("desk", "cc-00000002", "/work/site", "main", "", "2026-11-17T10:00:00Z")}}
	c := o.Join(desk)
	db, ts := o.Server.Store().DB(), time.Now().UTC().Format(time.RFC3339)
	exec := func(q string, args ...any) {
		_, err := db.Exec(q, args...)
		require.NoError(t, err)
	}
	for _, p := range [][3]string{{"u_ada", "Ada", "laptop"}, {"u_bob", "Bob", "desk"}} {
		exec(`INSERT INTO users (id, email, name, created_at) VALUES (?, ?, ?, ?)`, p[0], p[0]+"@example.com", p[1], ts)
		exec(`INSERT INTO machine_owners (org, machine, user_id) VALUES ('acme', ?, ?)`, p[2], p[0])
		exec(`INSERT INTO org_members (org, user_id, role, added_at) VALUES ('acme', ?, 'member', ?)`, p[0], ts)
	}
	o.post(t, "slack/members", map[string]string{"op": "add", "user": "@alex"}, nil)
	require.NoError(t, c.Post(t.Context(), "slack/members", map[string]string{"op": "add", "user": "@bob"}, nil))
	waitFor(t, "desk's agents", func() bool { return len(o.Server.Agents("acme")) == 2 })
	return c
}

func TestHireOrgAppRoutingAndThreadLifecycle(t *testing.T) {
	agents := newAgents(t, "")
	o := staffedOrg(t, agents)
	ctx := t.Context()

	// Without a hire, a mention gets a nobody-waiting reply.
	o.slackEvent(t, "E0", msgEvent("U0000ALX", "C0000DEP", "<@U0000BOT> status?", "1700000010.000000"))
	waitFor(t, "no-hire mention reply", func() bool { return len(o.posts()) == 1 })
	if got := o.posts()[0]; !strings.Contains(got["text"].(string), "No agent is waiting") {
		t.Fatalf("mention without hire got %v", got)
	}

	// With a front hire, top-level DM is answered as the org app without reaching laptop agents.
	front := o.ops(t)
	o.slackEvent(t, "E1", msgEvent("U0000ALX", "D0000ALX", "what is everyone doing?", "1700000020.000000"))
	waitFor(t, "hire DM answer", func() bool { return len(o.posts()) == 2 })
	if got := o.posts()[1]; got["channel"] != "D0000ALX" || got["text"] != "you said: what is everyone doing?" || got["thread_ts"] != nil || got["username"] != nil || got["icon_url"] != nil || o.laptop.SentCount() != 0 {
		t.Fatalf("DM posted %v (laptop sent=%d)", got, o.laptop.SentCount())
	}

	// Unmentioned chatter is ignored; a mention is answered in a thread that stays routed to the hire.
	o.slackEvent(t, "E2", msgEvent("U0000ALX", "C0000DEP", "lunch?", "1700000030.000000"))
	o.slackEvent(t, "E3", msgEvent("U0000ALX", "C0000DEP", "<@U0000BOT> who has the login bug?", "1700000031.000000"))
	waitFor(t, "mention answer", func() bool { return len(o.posts()) == 3 })
	if got := o.posts()[2]; got["channel"] != "C0000DEP" || got["thread_ts"] != "1700000031.000000" {
		t.Fatalf("mention posted %v", got)
	}
	waitFor(t, "thread routed to hire", func() bool {
		var st struct{ Routes []struct{ TS string } }
		ok, _ := o.Server.Store().GetExtension("slack", "acme", &st)
		return ok && slices.ContainsFunc(st.Routes, func(r struct{ TS string }) bool { return r.TS == "1700000031.000000" })
	})
	o.slackEvent(t, "E4", threadEvent("U0000ALX", "C0000DEP", "1700000031.000000", "and the signup one?", "1700000032.000000"))
	waitFor(t, "thread follow-up answer", func() bool { return len(o.posts()) == 4 })
	if got := o.posts()[3]; got["text"] != "you said: and the signup one?" || got["thread_ts"] != "1700000031.000000" {
		t.Fatalf("thread follow-up posted %v", got)
	}

	// An agent's DM thread stays its own while a top-level DM goes to the front hire with the waiting-agent hint.
	out, err := o.c.Send(ctx, pool.SendRequest{To: "@alex", Text: "Which region?", Agent: "cc-00000001"})
	require.NoError(t, err)
	ts := strings.TrimPrefix(out.Results[0].ID, "slack:D0000ALX/")
	o.slackEvent(t, "E5", threadEvent("U0000ALX", "D0000ALX", ts, "us-east", "1700000041.000000"))
	waitFor(t, "thread reply to laptop agent", func() bool { return o.laptop.SentCount() == 1 })
	o.slackEvent(t, "E6", msgEvent("U0000ALX", "D0000ALX", "actually eu-west", "1700000042.000000"))
	got := turnOf(t, fakeWorkerOf(t, agents), "ts: 1700000042.000000")
	if pool.AgentPrefix+got.Agent != front || !strings.Contains(got.Text, "actually eu-west") || !strings.Contains(got.Text, "Agent laptop/cc-00000001 last messaged this person") || o.laptop.SentCount() != 1 {
		t.Fatalf("DM handoff: agent=%s text=%q laptopSent=%d", got.Agent, got.Text, o.laptop.SentCount())
	}

	// Recreating the hire under the same name does not inherit old Slack threads.
	o.post(t, "agents/remove", map[string]string{"name": "ops"}, nil)
	fresh := o.ops(t)
	o.slackEvent(t, "E7", threadEvent("U0000ALX", "C0000DEP", "1700000031.000000", "still on the old thread?", "1700000033.000000"))
	time.Sleep(300 * time.Millisecond)
	res, err := o.c.Read(ctx, fresh, pool.ReadOptions{})
	require.NoError(t, err)
	require.That(t, !slices.ContainsFunc(res.Entries, func(e pool.Entry) bool { return strings.Contains(e.Text, "still on the old thread?") }), "recreated hire inherited old thread")
}

func TestHirePermissionsScopingAndCallerIdentity(t *testing.T) {
	agents := newAgents(t, "")
	o := staffedOrg(t, agents)
	w := fakeWorkerOf(t, agents)
	desk := o.people(t)
	ops := o.ops(t)
	mine := o.create(t, o.c, hires.Settings{Name: "ada", Machines: []string{"laptop"}})
	ctx := t.Context()

	// Channel traffic does not grant posting; only an explicit channel grant does.
	o.slackEvent(t, "E1", msgEvent("U0000ALX", "C0000DEP", "lunch?", "1700000030.000000"))
	o.sendTo(t, ops, "post in C0000DEP: the deploy is out")
	if got := said(t, o.c, ops, "tool message_slack:"); !strings.Contains(got, "refused") || !strings.Contains(got, "was not given channel C0000DEP") || len(o.posts()) != 0 {
		t.Fatalf("ungranted channel post: %q posts=%v", got, o.posts())
	}
	o.post(t, "agents/edit", hires.Settings{Name: "ops", Channels: []string{"C0000DEP"}}, nil)
	o.sendTo(t, ops, "post in C0000DEP: now it is out")
	waitFor(t, "granted channel post", func() bool { return len(o.posts()) == 1 })
	if got := o.posts()[0]; got["channel"] != "C0000DEP" || got["text"] != "now it is out" {
		t.Fatalf("posted %v", got)
	}

	// Denying message_agent keeps the hire from messaging machine agents while still answering Slack.
	o.post(t, "agents/edit", hires.Settings{Name: "ops", Deny: []string{"message_agent"}}, nil)
	if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: ops}, Text: "ping", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	o.slackEvent(t, "E2", msgEvent("U0000ALX", "D0000ALX", "still there?", "1700000060.000000"))
	waitFor(t, "DM answer without message_agent", func() bool { return len(o.posts()) == 2 })
	require.Equal(t, o.laptop.SentCount(), 0)

	// Linked Slack accounts attribute turns to their machine owner in separate private journals.
	o.slackEvent(t, "E3", msgEvent("U0000ALX", "D0000ALX", "call list_machines {}", "1700000950.000000"))
	adaScope, got := o.slackTool(t, ops, "1700000950.000000", "list_machines")
	if !strings.Contains(got, "laptop: owned by Ada, who you are working for now") || strings.Contains(got, "desk: owned by Bob, who you are working for now") {
		t.Fatalf("Ada list_machines: %q", got)
	}
	o.slackEvent(t, "E4", msgEvent("U0000BOB", "D0000BOB", "call list_machines {}", "1700000951.000000"))
	bobScope, got := o.slackTool(t, ops, "1700000951.000000", "list_machines")
	if !strings.Contains(got, "desk: owned by Bob, who you are working for now") || strings.Contains(got, "laptop: owned by Ada, who you are working for now") || adaScope == bobScope {
		t.Fatalf("Bob list_machines: %q (shared scope=%v)", got, adaScope == bobScope)
	}

	// Personal hire reaches only granted machines/people and rejects other members' machines.
	o.sendTo(t, mine, "list agents")
	if got := said(t, o.c, mine, "tool list_agents:"); !strings.Contains(got, "laptop/cc-00000001") || strings.Contains(got, "desk/") {
		t.Fatalf("Ada hire list_agents: %q", got)
	}
	o.sendTo(t, mine, "post in @bob: hello")
	require.Contains(t, said(t, o.c, mine, "tool message_slack:"), "messages only Ada directly")
	before := len(o.posts())
	o.sendTo(t, mine, "post in @alex: hello")
	waitFor(t, "DM to Ada", func() bool { return len(o.posts()) == before+1 })
	if _, err := desk.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: mine}, Text: "do this for me"}); poolCode(err) != "forbidden" {
		t.Fatalf("Bob sending to Ada's hire: %v", err)
	}

	// Upgrade preserves legacy personal creator DM route while others go to the org's hire.
	var saved map[string]any
	if err := o.Server.Store().UpdateExtension(ctx, "agents", "acme", &saved, func() error {
		a := saved["agents"].(map[string]any)["ada"].(map[string]any)
		delete(a, "permissions")
		a["personal"] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	o.slackEvent(t, "E5", msgEvent("U0000ALX", "D0000ALX", "what am I on today?", "1700000070.000000"))
	if got := turnOf(t, w, "ts: 1700000070.000000"); pool.AgentPrefix+got.Agent != mine || !strings.Contains(got.Text, "what am I on today?") {
		t.Fatalf("Ada DM went to %s (%q)", got.Agent, got.Text)
	}
	o.slackEvent(t, "E6", msgEvent("U0000BOB", "D0000BOB", "who is on call?", "1700000071.000000"))
	if got := turnOf(t, w, "ts: 1700000071.000000"); pool.AgentPrefix+got.Agent != ops || !strings.Contains(got.Text, "who is on call?") {
		t.Fatalf("Bob DM went to %s (%q)", got.Agent, got.Text)
	}
	if slices.ContainsFunc(w.Given(), func(got workerTurn) bool {
		return pool.AgentPrefix+got.Agent == ops && strings.Contains(got.Text, "ts: 1700000070.000000")
	}) {
		t.Fatal("Ada's DM reached org hire too")
	}
}
