package slack_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/extensions/slack"
	"contextdrop.dev/context-drop/legacy/hireapi"
	"contextdrop.dev/context-drop/legacy/services/server/orgserver"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

func (o *staffed) people(t *testing.T) agentapi.Client {
	t.Helper()
	desk := &fakeMachine{Name: "desk", AgentList: []agentapi.Agent{agent("desk", "cc-00000002", "/work/site", "main", "", "2026-11-17T10:00:00Z")}}
	c := o.Join(desk)
	db := o.Server.Store().DB()
	exec := func(q string, args ...any) {
		_, err := db.Exec(q, args...)
		requiretest.NoError(t, err)
	}
	for _, p := range [][4]string{{"u_ada", "Ada", "laptop", "U0000ALX"}, {"u_bob", "Bob", "desk", "U0000BOB"}} {
		link(t, &org{o.Org}, p[3], p[0], p[1])
		exec(`INSERT INTO machine_owners (org, machine, user_id) VALUES ('acme', ?, ?)`, p[2], p[0])
	}
	waitFor(t, "desk's agents", func() bool { return len(o.Server.Agents("acme")) == 2 })
	return c
}

func TestHireOrgAppRoutingAndThreadLifecycle(t *testing.T) {
	agents := newAgents(t, "")
	o := staffedOrg(t, agents)
	ctx := t.Context()

	// A configured front hire and auto mode cannot claim unaddressed events.
	ops := o.ops(t)
	slackMode(t, o.c, slack.ModeAuto)
	o.dm(t, "E1", "what is everyone doing?", "1700000020.000000")
	o.slackEvent(t, "E2", msgEvent("U0000ALX", "C0000DEP", "lunch?", "1700000030.000000"))
	o.slackEvent(t, "E3", msgEvent("U0000ALX", "C0000DEP", "<@U0000BOT> who has the login bug?", "1700000031.000000"))
	time.Sleep(300 * time.Millisecond)
	requiretest.Equal(t, len(o.posts()), 0)
	requiretest.Equal(t, len(o.slack.called("reactions.add")), 0)
	requiretest.Equal(t, len(fakeWorkerOf(t, agents).Given()), 0)
	requiretest.Equal(t, o.laptop.SentCount(), 0)

	// An explicit send opens a DM. Replies belong to the sender even with a front hire.
	slackMode(t, o.c, slack.ModeSend)
	out, err := o.c.Send(ctx, agentapi.SendRequest{To: "@alex", Text: "Which region?", Agent: "cc-00000001"})
	requiretest.NoError(t, err)
	ts := strings.TrimPrefix(out.Results[0].ID, "slack:D0000ALX/")
	o.slackEvent(t, "E5", threadEvent("U0000ALX", "D0000ALX", ts, "us-east", "1700000041.000000"))
	waitFor(t, "thread reply to laptop agent", func() bool { return o.laptop.SentCount() == 1 })
	o.dm(t, "E6", "actually eu-west", "1700000042.000000")
	waitFor(t, "DM reply to laptop agent", func() bool { return o.laptop.SentCount() == 2 })

	// A hire can also start a conversation explicitly.
	o.post(t, "agents/edit", hireapi.Settings{Name: "ops", Channels: []string{"C0000DEP"}}, nil)
	o.sendTo(t, ops, "post in C0000DEP: ready?")
	waitFor(t, "hire sent", func() bool { return len(o.posts()) == 2 })
	var thread string
	waitFor(t, "thread routed to hire", func() bool {
		var st struct{ Routes []slack.Route }
		_, _ = o.Server.Store().GetExtension("slack", "acme", &st)
		for _, r := range st.Routes {
			if r.Channel == "C0000DEP" && slices.Contains(r.Agents, ops) {
				thread = r.TS
				return true
			}
		}
		return false
	})
	o.slackEvent(t, "E4", threadEvent("U0000ALX", "C0000DEP", thread, "yes", "1700000032.000000"))
	waitFor(t, "thread follow-up", func() bool { return len(o.posts()) == 3 })
	requiretest.Equal(t, o.posts()[2]["thread_ts"], any(thread))

	// Recreating the hire under the same name does not inherit old Slack threads.
	o.post(t, "agents/remove", map[string]string{"name": "ops"}, nil)
	fresh := o.ops(t)
	o.slackEvent(t, "E7", threadEvent("U0000ALX", "C0000DEP", thread, "still on the old thread?", "1700000033.000000"))
	time.Sleep(300 * time.Millisecond)
	res, err := o.c.Read(ctx, fresh, agentapi.ReadOptions{})
	requiretest.NoError(t, err)
	requiretest.That(t, !slices.ContainsFunc(res.Entries, func(e agentapi.Entry) bool { return strings.Contains(e.Text, "still on the old thread?") }), "recreated hire inherited old thread")
}

func TestHirePermissionsScopingAndCallerIdentity(t *testing.T) {
	agents := newAgents(t, "")
	o := staffedOrg(t, agents)
	w, desk, ops := fakeWorkerOf(t, agents), o.people(t), o.ops(t)
	mine := o.create(t, o.c, hireapi.Settings{Name: "scout", Machines: []string{"laptop"}})
	ctx := t.Context()

	// Channel traffic does not grant posting; only an explicit channel grant does.
	o.slackEvent(t, "E1", msgEvent("U0000ALX", "C0000DEP", "lunch?", "1700000030.000000"))
	o.sendTo(t, ops, "post in C0000DEP: the deploy is out")
	if got := said(t, o.c, ops, "tool send:"); !strings.Contains(got, "refused") || !strings.Contains(got, "was not given channel C0000DEP") || len(o.posts()) != 0 {
		t.Fatalf("ungranted channel post: %q posts=%v", got, o.posts())
	}
	o.post(t, "agents/edit", hireapi.Settings{Name: "ops", Channels: []string{"C0000DEP"}}, nil)
	o.sendTo(t, ops, "post in C0000DEP: now it is out")
	waitFor(t, "granted channel post", func() bool { return len(o.posts()) == 1 })
	if got := o.posts()[0]; got["channel"] != "C0000DEP" || got["text"] != "now it is out" {
		t.Fatalf("posted %v", got)
	}

	// Denying send_to_agents prevents messaging machine agents while still answering Slack.
	o.post(t, "agents/edit", hireapi.Settings{Name: "ops", Deny: []string{"send_to_agents"}}, nil)
	if _, err := o.c.Send(ctx, agentapi.SendRequest{Target: agentapi.Selector{ID: ops}, Text: "ping", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	priorRoute(t, o.Server.Store(), "acme", ops, "D0000ALX", "")
	priorRoute(t, o.Server.Store(), "acme", ops, "D0000BOB", "")
	o.dm(t, "E2", "still there?", "1700000060.000000")
	waitFor(t, "DM answer without send_to_agents", func() bool { return len(o.posts()) == 2 })
	requiretest.Equal(t, o.laptop.SentCount(), 0)

	// Linked Slack accounts attribute turns to their machine owner in separate private journals.
	o.slackEvent(t, "E3", msgEvent("U0000ALX", "D0000ALX", "call list_machines {}", "1700000950.000000"))
	adaScope, got := o.slackTool(t, ops, "1700000950.000000", "list_machines")
	if !strings.Contains(got, "laptop: owned by Ada, who you are working for now") || strings.Contains(got, "desk: owned by Bob, who you are working for now") {
		t.Fatalf("Ada list_machines: %q", got)
	}
	o.slackEvent(t, "E4", msgEvent("U0000BOB", "D0000BOB", "call list_machines {}", "1700000951.000000"))
	bobScope, got := o.slackTool(t, ops, "1700000951.000000", "list_machines")
	if !strings.Contains(got, "desk: owned by Bob, who you are working for now") || strings.Contains(got, "laptop: owned by Ada, who you are working for now") || adaScope == bobScope {
		t.Fatalf("Bob list_machines: %q (shared=%v)", got, adaScope == bobScope)
	}

	// A hire reaches only the machines it was given, messages anyone, and hears from anyone.
	o.sendTo(t, mine, "list agents")
	if got := said(t, o.c, mine, "tool members:"); !strings.Contains(got, "laptop/cc-00000001") || strings.Contains(got, "desk/") {
		t.Fatalf("scout members: %q", got)
	}
	before := len(o.posts())
	o.slack.mu.Lock()
	o.slack.isolatedDMs = true
	o.slack.mu.Unlock()
	o.sendTo(t, mine, "post in @bob: hello")
	waitFor(t, "DM to Bob", func() bool { return len(o.posts()) == before+1 })
	_, err := desk.Send(ctx, agentapi.SendRequest{Target: agentapi.Selector{ID: mine}, Text: "do this for me"})
	requiretest.NoError(t, err)

	// DMs follow the most recent sender.
	o.dm(t, "E5", "what am I on today?", "1700000070.000000")
	if got := turnOf(t, w, "ts: 1700000070.000000"); agentapi.AgentPrefix+got.Agent != ops || !strings.Contains(got.Text, "what am I on today?") {
		t.Fatalf("Ada DM went to %s (%q)", got.Agent, got.Text)
	}
	o.slackEvent(t, "E6", msgEvent("U0000BOB", "D0000BOB", "who is on call?", "1700000071.000000"))
	if got := turnOf(t, w, "ts: 1700000071.000000"); agentapi.AgentPrefix+got.Agent != mine || !strings.Contains(got.Text, "who is on call?") {
		t.Fatalf("Bob DM went to %s (%q)", got.Agent, got.Text)
	}
}

// A hire that everyone messages reads a DM, here one with its own bot, only for the person it is with.
func TestAHireReadsADMOnlyForWhoItIsWith(t *testing.T) {
	t.Run("bot-only", func(t *testing.T) {
		o := newStaffed(t, false)
		o.people(t)
		ops := o.create(t, o.c, hireapi.Settings{Name: "ops"})
		app := o.ownBot(t, "ops")
		for i, tc := range []struct {
			from string
			says string
		}{{"ALX", "ship it"}, {"BOB", "only on a message from the person it is with"}} {
			for j, target := range []string{"D0000ALX", "@alex"} {
				ts := slackTS(10*i + j)
				o.botEvent(t, app, "own-signing", "E"+ts, msgEvent("U0000"+tc.from, "D0000"+tc.from, "read "+target, ts))
				_, got := o.slackTool(t, ops, ts, "read_slack")
				requiretest.Contains(t, got, tc.says)
			}
		}
	})

	t.Run("org-app-and-own-bot", func(t *testing.T) {
		o := staffedOrg(t)
		o.slack.mu.Lock()
		o.slack.isolatedDMs = true
		o.slack.mu.Unlock()
		o.people(t)
		ops := o.ops(t) // front hire, with both org Slack app and its own Slack bot installed
		app := o.ownBot(t, "ops")

		// Inbound DM from linked org person Ada via own bot (D1000ALX): read_slack works for channel ID,
		// thread ref, @handle, and user ID using the bot's own DM (not the org app's), and send works too.
		for i, target := range []string{"D1000ALX", "slack:D1000ALX/1700000001.000000", "@alex", "U0000ALX"} {
			ts := slackTS(10 + i)
			o.botEvent(t, app, "own-signing", "OwnAda"+ts, msgEvent("U0000ALX", "D1000ALX", "read "+target, ts))
			_, got := o.slackTool(t, ops, ts, "read_slack")
			requiretest.Contains(t, got, "bot ship it")
		}
		sendTS := slackTS(19)
		o.botEvent(t, app, "own-signing", "OwnAdaSend", msgEvent("U0000ALX", "D1000ALX", "post in D1000ALX: ack", sendTS))
		_, sent := o.slackTool(t, ops, sendTS, "send")
		requiretest.Contains(t, sent, "slack:D1000ALX")
		auths := o.slack.auths("chat.postMessage")
		requiretest.Equal(t, auths[len(auths)-1], "Bearer xoxb-own")

		// Inbound DM from Ada via the org app (D0000ALX): read_slack still falls back to the org app for D0000ALX.
		priorRoute(t, o.Server.Store(), "acme", ops, "D0000ALX", "")
		orgTS := slackTS(20)
		o.slackEvent(t, "OrgAda", msgEvent("U0000ALX", "D0000ALX", "read D0000ALX", orgTS))
		_, gotOrg := o.slackTool(t, ops, orgTS, "read_slack")
		requiretest.Contains(t, gotOrg, "org ship it")

		// Negative controls: Bob on his own bot DM (D1000BOB) cannot read Ada's bot DM, Ada's org DM, or @alex/U0000ALX,
		// and a refused @alex read does not open a DM.
		opensBefore := len(o.slack.called("conversations.open"))
		for i, target := range []string{"D1000ALX", "D0000ALX", "@alex", "U0000ALX"} {
			ts := slackTS(30 + i)
			o.botEvent(t, app, "own-signing", "OwnBob"+ts, msgEvent("U0000BOB", "D1000BOB", "read "+target, ts))
			_, got := o.slackTool(t, ops, ts, "read_slack")
			requiretest.Contains(t, got, "only on a message from the person it is with")
		}
		requiretest.Equal(t, len(o.slack.called("conversations.open")), opensBefore)

		// Negative control: unlinked Slack user on own bot DM cannot read any DM.
		for i, target := range []string{"D1000STR", "@alex"} {
			ts := slackTS(40 + i)
			o.botEvent(t, app, "own-signing", "OwnStr"+ts, msgEvent("U0000STR", "D1000STR", "read "+target, ts))
			_, got := o.slackTool(t, ops, ts, "read_slack")
			requiretest.Contains(t, got, "only on a message from the person it is with")
		}
	})
}

func TestHireThreadParentWithoutSlackHistory(t *testing.T) {
	for _, own := range []bool{true, false} {
		name := "org"
		if own {
			name = "bot"
		}
		t.Run(name, func(t *testing.T) {
			agents := newAgents(t, "")
			o := newStaffed(t, !own, agents)
			o.people(t)
			hire := o.ops(t)
			app := ""
			if own {
				app = o.ownBot(t, "ops")
			} else {
				priorRoute(t, o.Server.Store(), "acme", hire, "D0000ALX", "")
			}
			o.slack.mu.Lock()
			o.slack.noReplies = true
			o.slack.mu.Unlock()
			w := fakeWorkerOf(t, agents)
			const dm = "D0000ALX"
			var ts string
			event := func(id, user, thread, text string) string {
				ts = slackTS(len(w.Given()) + 1)
				ev := threadEvent(user, dm, thread, text, ts)
				if own {
					o.botEvent(t, app, "own-signing", id, ev)
				} else {
					o.slackEvent(t, id, ev)
				}
				got := turnOf(t, w, "ts: "+ts).Text
				requiretest.That(t, !strings.Contains(got, "channel_reply_to="), "DM offered channel reply: %s", got)
				return got
			}
			post := func(id, text string) string {
				t.Helper()
				got := event(id, "U0000ALX", "", "post in "+dm+": "+text)
				requiretest.That(t, strings.HasPrefix(got, `<message source="slack"`) && strings.Contains(got, `reply_to="slack:D0000ALX" reply="false"`), "root: %s", got)
				var root string
				waitFor(t, "sealed parent", func() bool {
					var st struct {
						Parents []struct {
							Key    struct{ TS string }
							Sealed string
						}
					}
					_, err := o.Server.Store().GetExtension("slack", "acme", &st)
					requiretest.NoError(t, err)
					for _, p := range st.Parents {
						body, err := o.Server.Store().Unseal(p.Sealed)
						requiretest.NoError(t, err)
						if body == text {
							root = p.Key.TS
							return true
						}
					}
					return false
				})
				return root
			}
			first := post("P1", "Self Bench PR #638 green <images> & CI")
			second := post("P2", "unrelated release")
			requiretest.That(t, first != second, "fixture returned identical timestamps")
			event("P3", "U0000ALX", first, "read slack:"+dm+"/"+first)
			_, result := o.slackTool(t, hire, ts, "read_slack")
			requiretest.Contains(t, result, "thread_not_found")
			got := event("P4", "U0000ALX", first, "can i see a few images")
			requiretest.Contains(t, got, `thread="`+first+`" channel="D0000ALX" sender="U0000ALX"`)
			requiretest.Contains(t, got, `reply_to="slack:D0000ALX/`+first+`" reply="true"`)
			requiretest.Contains(t, got, "<parent>Self Bench PR #638 green &lt;images&gt; &amp; CI</parent>")
			requiretest.That(t, !strings.Contains(got, "unrelated release"), "mixed threads: %s", got)
			other := event("P5", "U0000ALX", second, "which one?")
			requiretest.Contains(t, other, "<parent>unrelated release</parent>")
			for _, got := range []string{other, event("P6", "U0000BOB", first, "wrong user"), event("P7", "U0000ALX", "", "top level")} {
				requiretest.That(t, !strings.Contains(got, "#638"), "parent leaked: %s", got)
			}
		})
	}
}

func TestHireLinkedDMVsChannelDirectContinuity(t *testing.T) {
	fs := &fakeSlack{}
	ext := &slack.Ext{API: newFakeSlackServer(t, fs)}
	agents := newAgents(t, "")
	l := newLab(t, ext, agents)
	laptop := l.Add(l.Invite(l.Ada), &fakeMachine{Name: "laptop"}, agentapi.AcceptOrg)
	approved(t, l.Ada, laptop.Client, "agents/create", hireapi.Settings{E2BKey: "e2b-test-key", Name: "ops", Front: new(true), Key: "sk-ant-right", Machines: []string{hireapi.All}})
	connect(t, l.Org, ext, "lab")
	adaID := l.Ada.Me().User.ID
	_, err := l.Server.Store().DB().Exec(
		`INSERT INTO links (id, org, user_id, channel, address, label, verified, created) VALUES ('link_ada', 'lab', ?, 'slack', '@U0000ALX', 'Ada', 1, 1)`,
		adaID,
	)
	requiretest.NoError(t, err)
	w := fakeWorkerOf(t, agents)
	o := &org{l.Org}
	sendSlack := func(id string, ev map[string]any) {
		requiretest.Equal(t, o.slackEventTo(t, "/v1/slack/events/lab", "signing", id, ev), http.StatusOK)
	}

	id := consoleAgents(t, l.Ada)["ops"].Agent
	priorRoute(t, l.Server.Store(), "lab", id, "D0000ALX", "")
	priorRoute(t, l.Server.Store(), "lab", id, "D0000NEW", "")
	priorRoute(t, l.Server.Store(), "lab", id, "C0000DEP", "1700000100.000001")
	// Linked Slack DM -> Console "hello from console" -> Slack DM recall shares one direct scope.
	sendSlack("C1", msgEvent("U0000ALX", "D0000ALX", "hello from slack dm", "1700000100.000000"))
	dmTurn := turnOf(t, w, "ts: 1700000100.000000")

	requiretest.Equal(t, l.Ada.Call("POST", "agents/ops/messages?org=lab", true, map[string]string{"text": "hello from console"}, nil), http.StatusAccepted)
	consoleTurn := turnOf(t, w, "hello from console")
	requiretest.Equal(t, consoleTurn.Scope, dmTurn.Scope)

	before := len(fs.called("chat.postMessage"))
	sendSlack("C2", msgEvent("U0000ALX", "D0000ALX", "recall", "1700000101.000000"))
	waitFor(t, "Slack DM recall post", func() bool { return len(fs.called("chat.postMessage")) > before })
	posts := fs.called("chat.postMessage")
	dmRecall := posts[len(posts)-1]
	requiretest.Equal(t, dmRecall["channel"], "D0000ALX")
	requiretest.Contains(t, dmRecall["text"].(string), "hello from slack dm")
	requiretest.Contains(t, dmRecall["text"].(string), "hello from console")

	// Public channel mention from the same linked user stays out of the private direct scope.
	before = len(fs.called("chat.postMessage"))
	sendSlack("C3", threadEvent("U0000ALX", "C0000DEP", "1700000100.000001", "<@U0000BOT> recall", "1700000102.000000"))
	waitFor(t, "Slack channel recall post", func() bool { return len(fs.called("chat.postMessage")) > before })
	chanTurn := turnOf(t, w, "ts: 1700000102.000000")
	posts = fs.called("chat.postMessage")
	chanReply := posts[len(posts)-1]["text"].(string)
	requiretest.That(t, chanTurn.Scope != dmTurn.Scope, "channel mention shared direct scope")
	requiretest.That(t, !strings.Contains(chanReply, "hello from console") && !strings.Contains(chanReply, "hello from slack dm"), "direct history leaked to channel: %s", chanReply)

	// Unlinked Slack user DM stays isolated from every linked member's direct scope.
	sendSlack("C4", msgEvent("U0000NEW", "D0000NEW", "recall", "1700000103.000000"))
	unlinkedTurn := turnOf(t, w, "ts: 1700000103.000000")
	requiretest.That(t, unlinkedTurn.Scope != dmTurn.Scope && !strings.Contains(unlinkedTurn.Said, "hello from"), "unlinked DM leaked direct history: %+v", unlinkedTurn)
}

func TestHireSendAppSlackVsConsole(t *testing.T) {
	fs := &fakeSlack{}
	ext := &slack.Ext{API: newFakeSlackServer(t, fs)}
	agents := newAgents(t, "")
	l := newLab(t, ext, agents)
	laptop := l.Add(l.Invite(l.Ada), &fakeMachine{Name: "laptop"}, agentapi.AcceptOrg)
	approved(t, l.Ada, laptop.Client, "agents/create", hireapi.Settings{E2BKey: "e2b-test-key",
		Name: "ops", Front: new(true), Key: "sk-ant-right",
		Machines: []string{hireapi.All}, Channels: []string{"C0000DEP"}, ChannelNames: []string{"#deploys"},
	})
	connect(t, l.Org, ext, "lab")
	adaID := l.Ada.Me().User.ID
	_, err := l.Server.Store().DB().Exec(
		`INSERT INTO links (id, org, user_id, channel, address, label, verified, preferred, created) VALUES ('link_ada', 'lab', ?, 'slack', '@U0000ALX', 'Ada', 1, TRUE, 1)`,
		adaID,
	)
	requiretest.NoError(t, err)
	opsID := l.Server.Agents("lab")[0].ID
	for _, a := range l.Server.Agents("lab") {
		if strings.HasPrefix(a.ID, "agent-ops/") {
			opsID = a.ID
		}
	}

	callSend := func(payload map[string]any) (string, error) {
		raw, err := json.Marshal(payload)
		requiretest.NoError(t, err)
		return l.Server.CallTool(t.Context(), orgserver.Caller{
			Org: "lab",
			ToolCaller: sdk.ToolCaller{
				Name: "ops", ReplyTo: opsID,
				Sends:     []string{hireapi.SendAgents, hireapi.SendPeople, "slack"},
				Requester: adaID,
			},
		}, "send", raw)
	}

	// 1. app: "console" delivers to Ada's Console DM (with files) and NEVER posts to Slack.
	said, err := callSend(map[string]any{
		"to": "ada", "app": "console", "text": "console status update",
		"files": []map[string]string{{"name": "notes.txt", "text": "ready"}},
	})
	requiretest.NoError(t, err)
	requiretest.Contains(t, said, "Delivered to Ada Lovelace in console")
	requiretest.Equal(t, len(fs.called("chat.postMessage")), 0)

	var webMsgs struct {
		Messages []struct {
			Text  string `json:"text"`
			Files []struct {
				Name string `json:"name"`
			} `json:"files"`
		} `json:"messages"`
	}
	requiretest.Equal(t, l.Ada.Call("GET", "messages?org=lab&conv="+agentapi.ConversationID(opsID, adaID), true, nil, &webMsgs), http.StatusOK)
	requiretest.Equal(t, len(webMsgs.Messages), 1)
	requiretest.Equal(t, webMsgs.Messages[0].Text, "console status update")
	requiretest.That(t, len(webMsgs.Messages[0].Files) == 1 && webMsgs.Messages[0].Files[0].Name == "notes.txt", "files: %+v", webMsgs.Messages[0].Files)

	// 2. app: "slack" with person handle resolves verified Slack link @U0000ALX -> posts to Slack DM, NOT Console.
	said, err = callSend(map[string]any{"to": "ada", "app": "slack", "text": "ping on slack"})
	requiretest.NoError(t, err)
	posts := fs.called("chat.postMessage")
	requiretest.Equal(t, len(posts), 1)
	requiretest.Equal(t, posts[0]["channel"], "D0000ALX")
	requiretest.Equal(t, posts[0]["text"], "ping on slack")
	var webMsgsAfter struct {
		Messages []struct{ Text string } `json:"messages"`
	}
	requiretest.Equal(t, l.Ada.Call("GET", "messages?org=lab&conv="+agentapi.ConversationID(opsID, adaID), true, nil, &webMsgsAfter), http.StatusOK)
	requiretest.Equal(t, len(webMsgsAfter.Messages), 1)

	// 3. app: "slack" with bare channel name and #channel posts to granted #deploys, and refuses ungranted channel.
	_, err = callSend(map[string]any{"to": "deploys", "app": "slack", "text": "bare deploys"})
	requiretest.NoError(t, err)
	_, err = callSend(map[string]any{"to": "#deploys", "app": "slack", "text": "hash deploys"})
	requiretest.NoError(t, err)
	posts = fs.called("chat.postMessage")
	requiretest.Equal(t, len(posts), 3)
	requiretest.Equal(t, posts[1]["channel"], "C0000DEP")
	requiretest.Equal(t, posts[2]["channel"], "C0000DEP")

	_, err = callSend(map[string]any{"to": "C0000OTH", "app": "slack", "text": "not allowed"})
	requiretest.That(t, err != nil && strings.Contains(err.Error(), "was not given channel C0000OTH"), "ungranted channel: %v", err)

	// 4. app: "slack" preserves thread targeting for both slack:CHANNEL/TS and bare CHANNEL/TS.
	_, err = callSend(map[string]any{"to": "slack:C0000DEP/1700000000.000100", "app": "slack", "text": "prefixed thread"})
	requiretest.NoError(t, err)
	_, err = callSend(map[string]any{"to": "C0000DEP/1700000000.000200", "app": "slack", "text": "bare thread"})
	requiretest.NoError(t, err)
	posts = fs.called("chat.postMessage")
	requiretest.Equal(t, len(posts), 5)
	requiretest.Equal(t, posts[3]["thread_ts"], "1700000000.000100")
	requiretest.Equal(t, posts[4]["thread_ts"], "1700000000.000200")

	// 5. Hire short name with app: "slack" is refused instead of falling through to #ops.
	_, err = callSend(map[string]any{"to": "ops", "app": "slack", "text": "hire target"})
	requiretest.That(t, err != nil && strings.Contains(err.Error(), "omit app to message an agent"), "hire name with app: %v", err)

	// 6. Single-member group containing an unlinked member resolves to the member's handle (bob -> U0000BOB), not the group name (solo).
	_, err = l.Server.SetGroup("lab", "", "solo", []string{"bob"})
	requiretest.NoError(t, err)
	_, err = callSend(map[string]any{"to": "solo", "app": "slack", "text": "hi solo"})
	requiretest.NoError(t, err)
	opens := fs.called("conversations.open")
	requiretest.That(t, len(opens) > 0 && opens[len(opens)-1]["users"] == "U0000BOB", "single-member group opened wrong user: %+v", opens)

	// 7. Bare name colliding with both an org handle and a Slack channel (including mixed case) asks for explicit
	// disambiguation, while #deploys posts to the channel directly.
	requiretest.Equal(t, l.Bob.Call("PUT", "handle?org=lab", true, map[string]string{"name": "deploys"}, nil), http.StatusNoContent)
	for _, ambiguous := range []string{"deploys", "Deploys"} {
		_, err = callSend(map[string]any{"to": ambiguous, "app": "slack", "text": "ambiguous"})
		requiretest.That(t, err != nil && strings.Contains(err.Error(), "matches both an org member and a slack channel") && strings.Contains(err.Error(), "#deploys"),
			"ambiguous bare handle/channel %q: %v", ambiguous, err)
	}
	_, err = callSend(map[string]any{"to": "#deploys", "app": "slack", "text": "explicit channel"})
	requiretest.NoError(t, err)
	posts = fs.called("chat.postMessage")
	requiretest.Equal(t, len(posts), 7)
	requiretest.Equal(t, posts[6]["channel"], "C0000DEP")
}

func TestHireBotFirstContactWithLinkedTeammate(t *testing.T) {
	o := staffedOrg(t)
	o.people(t)
	db := o.Server.Store().DB()
	_, err := db.Exec("INSERT INTO names VALUES ('acme', 'ada', 'u_ada'), ('acme', 'bob', 'u_bob')")
	requiretest.NoError(t, err)
	ops := o.ops(t)
	o.ownBot(t, "ops")
	o.slack.mu.Lock()
	o.slack.isolatedDMs = true
	o.slack.mu.Unlock()
	send := func(to string) error {
		raw, err := json.Marshal(map[string]string{"app": "slack", "to": to, "text": "hello"})
		requiretest.NoError(t, err)
		_, err = o.Server.CallTool(t.Context(), orgserver.Caller{Org: "acme", ToolCaller: sdk.ToolCaller{
			Name: "ops", ReplyTo: ops, Sends: []string{hireapi.SendPeople, "slack"}, Requester: "u_bob",
		}}, "send", raw)
		return err
	}
	requiretest.NoError(t, send("ada"))
	requiretest.Equal(t, len(o.posts()), 1)
	requiretest.Equal(t, o.posts()[0]["channel"], "D1000ALX")
	requiretest.Equal(t, o.slack.auths("chat.postMessage")[0], "Bearer xoxb-own")
	for _, target := range []string{"slack:D1000ALX", "@U0000BOB", "@U0000STR", "#deploys"} {
		err := send(target)
		requiretest.That(t, err != nil && strings.Contains(err.Error(), "was not given channel"), "%s: %v", target, err)
	}
	// Simulate a link changing between name resolution and delivery, including a cached DM.
	caller := sdk.NewCaller("acme", "agent-ops", "", nil)
	deny := func(person, target string) {
		t.Helper()
		caller.Recipient = person
		_, perr := o.ext.Send(t.Context(), caller, target, "hello", "ops", ops)
		requiretest.That(t, perr != nil && perr.Code == "forbidden", "%s to %s: %v", person, target, perr)
	}
	deny("u_bob", "@U0000ALX")
	// The non-isolated fixture returns Alex's DM even when asked for a different user.
	o.slack.mu.Lock()
	o.slack.isolatedDMs = false
	o.slack.mu.Unlock()
	link(t, o.org, "U0000EVE", "u_eve", "Eve")
	deny("u_eve", "@U0000EVE")
	o.slack.mu.Lock()
	o.slack.isolatedDMs = true
	o.slack.mu.Unlock()

	_, err = db.Exec("UPDATE links SET verified = 0 WHERE id = 'link_u_bob'")
	requiretest.NoError(t, err)
	deny("u_bob", "@U0000BOB")
	requiretest.That(t, send("bob") != nil, "unverified handle fallback allowed")
	_, err = db.Exec("UPDATE links SET org = 'other', verified = 1 WHERE id = 'link_u_bob'")
	requiretest.NoError(t, err)
	_, err = db.Exec("INSERT INTO org_members (org, user_id, role, added_at) VALUES ('other', 'u_bob', 'member', '2026-01-01T00:00:00Z')")
	requiretest.NoError(t, err)
	deny("u_bob", "@U0000BOB")

	requiretest.Equal(t, len(o.posts()), 1)
	// An existing DM grant still permits the handle fallback without a verified link.
	o.post(t, "agents/edit", hireapi.Settings{Name: "ops", Channels: []string{"D1000BOB"}}, nil)
	requiretest.NoError(t, send("bob"))
	requiretest.Equal(t, len(o.posts()), 2)
	requiretest.Equal(t, o.posts()[1]["channel"], "D1000BOB")

	o.post(t, "agents/edit", hireapi.Settings{Name: "ops", Deny: []string{"send_to_slack"}}, nil)
	err = send("ada")
	requiretest.That(t, err != nil && strings.Contains(err.Error(), "was not given send_to_slack"), "missing send grant: %v", err)
	requiretest.Equal(t, len(o.posts()), 2)
}

// priorRoute models the route persisted by an earlier agent send.
func priorRoute(t *testing.T, store *orgserver.Store, org, agent, channel, thread string) {
	t.Helper()
	var state map[string]any
	requiretest.NoError(t, store.UpdateExtension(t.Context(), "slack", org, &state, func() error {
		routes, _ := state["routes"].([]any)
		state["routes"] = append(routes, slack.Route{Org: org, Agents: []string{agent}, Channel: channel, TS: thread, At: time.Now()})
		return nil
	}))
}

func TestMentionHistoryIsOnDemand(t *testing.T) {
	agents := newAgents(t, "")
	o := newStaffed(t, false, agents)
	ops := o.ops(t)
	app := o.ownBot(t, "ops")
	w := fakeWorkerOf(t, agents)
	const channel = "C0000DEP"
	const root = "1700000072.000000"
	mention := func(ts, thread, text string) string {
		ev := threadEvent("U0000ALX", channel, thread, text, ts)
		ev["type"] = "app_mention"
		o.botEvent(t, app, "own-signing", "E"+ts, ev)
		return turnOf(t, w, "ts: "+ts).Text
	}
	o.botEvent(t, app, "own-signing", "prior", msgEvent("U0000ALX", channel, "may I ship?", "1700000001.000000"))
	got := mention(root, "", "<@U0000BOT>")
	requiretest.Contains(t, got, "channel <#C0000DEP> at top level")
	requiretest.Contains(t, got, `reply_to="slack:C0000DEP/1700000072.000000"`)
	requiretest.Contains(t, got, `read_slack {"channel":"C0000DEP","before":"1700000072.000000","limit":5}`)
	requiretest.That(t, !strings.Contains(got, "\nthread: ") && !strings.Contains(got, "may I ship?"), "unexpected history or thread: %s", got)
	got = mention("1700000073.000000", "", "<@U0000BOT> fix this ^")
	requiretest.Contains(t, got, `read_slack {"channel":"C0000DEP","before":"1700000073.000000","limit":5}`)
	got = mention("1700000074.000000", root, "<@U0000BOT> status?")
	requiretest.Contains(t, got, `read_slack {"channel":"C0000DEP","thread":"1700000072.000000"}`)
	requiretest.Equal(t, len(o.slack.called("conversations.history")), 0)
	requiretest.Equal(t, len(o.slack.called("conversations.replies")), 0)

	read := func(args string, n int) string {
		ts := slackTS(n)
		o.botEvent(t, app, "own-signing", "R"+ts, msgEvent("U0000ALX", "D0000ALX", "call read_slack "+args, ts))
		_, result := o.slackTool(t, ops, ts, "read_slack")
		return result
	}
	got = read(`{"channel":"C0000DEP","before":"1700000072.000000","limit":5,"query":"SHIP IT"}`, 1)
	requiretest.Contains(t, got, "ship it")
	requiretest.That(t, !strings.Contains(got, "may I ship?"), "unfiltered: %s", got)
	history := o.slack.called("conversations.history")
	requiretest.Equal(t, len(history), 1)
	q := history[0]
	requiretest.That(t, q["channel"] == channel && q["limit"] == "5" && q["latest"] == root && q["inclusive"] == "false" && q["ts"] == nil && q["query"] == nil, "history request: %v", q)
	requiretest.Contains(t, read(`{"channel":"C0000DEP","limit":1,"query":"may I"}`, 2), "no matches")
	requiretest.Contains(t, read(`{"channel":"C0000OTH","query":"ship"}`, 3), "was not given channel")
	requiretest.Contains(t, read(`{"channel":"C0000DEP","before":"bad"}`, 4), "before must be")
	requiretest.Contains(t, read(`{"channel":"D0000BOB","query":"ship"}`, 5), "only on a message from the person")
	requiretest.Contains(t, read(`{"channel":"C0000DEP","thread":"1700000072.000000","query":"ship"}`, 6), "ship it")
	replies := o.slack.called("conversations.replies")
	requiretest.Equal(t, len(replies), 1)
	requiretest.That(t, replies[0]["ts"] == root, "thread request: %v", replies)
	requiretest.Equal(t, len(o.slack.called("conversations.history")), 2)
}
