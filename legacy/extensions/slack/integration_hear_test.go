package slack_test

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/extensions/slack"
	"contextdrop.dev/context-drop/legacy/hireapi"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

func TestAgentsInAThreadHearEachOtherAndAutoCopies(t *testing.T) {
	o, _, laptop, c, ext := slackOrgExt(t)
	ctx := t.Context()
	laptop.Mu.Lock()
	laptop.AgentList = append(laptop.AgentList, agent("laptop", "cc-00000002", "/work/app", "main", "", "2026-11-17T10:00:00Z"))
	laptop.Mu.Unlock()
	waitFor(t, "second agent", func() bool { return len(o.Server.Agents("acme")) == 2 })
	out, err := c.Send(ctx, agentapi.SendRequest{To: "#deploys", Text: "May I ship v2?", Agent: "cc-00000001"})
	requiretest.NoError(t, err)
	thread, ts := out.Results[0].ID, strings.TrimPrefix(out.Results[0].ID, "slack:C0000DEP/")
	other := map[string]string{"cc-00000001": "cc-00000002", "cc-00000002": "cc-00000001"}
	post := func(a, text string) {
		_, err := c.Send(ctx, agentapi.SendRequest{To: thread, Text: text, Agent: a})
		requiretest.NoError(t, err)
	}

	// Three consecutive agent posts relay; the fourth stops until a person speaks.
	for i, a := range []string{"cc-00000002", "cc-00000001", "cc-00000002"} {
		text := "relay " + string(rune('1'+i))
		post(a, text)
		waitFor(t, text, func() bool { return len(laptop.Heard(other[a], text)) == 1 })
		if got := laptop.Heard(other[a], text)[0].Text; !strings.Contains(got, "from agent") || !strings.Contains(got, "cdrop send "+thread) {
			t.Fatalf("%s got %q", other[a], got)
		}
	}
	post("cc-00000001", "relay 4")
	time.Sleep(300 * time.Millisecond)
	requiretest.Equal(t, len(laptop.Heard("cc-00000002", "relay 4")), 0)

	// Person mentioning someone else reaches both agents marked "not to you" and resets the relay cap.
	o.slackEvent(t, "E1", threadEvent("U0000ALX", "C0000DEP", ts, "<@U0000BOB> can you approve?", "1700000050.000000"))
	for _, a := range []string{"cc-00000001", "cc-00000002"} {
		waitFor(t, a+" hears person", func() bool { return len(laptop.Heard(a, "can you approve?")) == 1 })
		requiretest.Contains(t, laptop.Heard(a, "can you approve?")[0].Text, "not to you")
	}
	post("cc-00000002", "relay 5")
	waitFor(t, "relay resumed", func() bool { return len(laptop.Heard("cc-00000001", "relay 5")) == 1 })

	// In auto mode, copies answer a question and each agent hears the other's copy without consuming relay turns.
	ext.Classify = func(context.Context, string) (bool, error) { return true, nil }
	slackMode(t, c, slack.ModeAuto)
	o.slackEvent(t, "E2", threadEvent("U0000ALX", "C0000DEP", ts, "which region?", "1700000060.000000"))
	for a, them := range other {
		waitFor(t, a+" hears copy", func() bool { return len(laptop.Heard(a, "a copy of "+them+" says: ")) == 1 })
		requiretest.Contains(t, laptop.Heard(a, "a copy of "+them+" says: ")[0].Text, `answered a person's question in the thread, "which region?"`)
	}
	for i, a := range []string{"cc-00000001", "cc-00000002", "cc-00000001"} {
		text := "after " + string(rune('1'+i))
		post(a, text)
		waitFor(t, text, func() bool { return len(laptop.Heard(other[a], text)) == 1 })
	}
}

// A copy of an agent answers a question in a thread a hire is in too, and the hire is handed the answer with the question.
// That is the org's only when the one who asked is: here the first is nobody the org linked, the second Ada.
func TestAnAnswerIsHandedOnWithWhoAsked(t *testing.T) {
	agents := newAgents(t, "")
	o := staffedOrg(t, agents)
	o.people(t)
	ops, w := o.ops(t), fakeWorkerOf(t, agents)
	out, err := o.c.Send(t.Context(), agentapi.SendRequest{To: "#deploys", Text: "May I ship v2?", Agent: "cc-00000001"})
	requiretest.NoError(t, err)
	thread := out.Results[0].ID
	ts := strings.TrimPrefix(thread, "slack:C0000DEP/")
	o.post(t, "agents/edit", hireapi.Settings{Name: "ops", Channels: []string{"C0000DEP"}}, nil)
	o.sendTo(t, ops, "post in "+thread+": I am here too")
	waitFor(t, "the hire in the thread", func() bool {
		var st struct{ Routes []slack.Route }
		_, _ = o.Server.Store().GetExtension("slack", "acme", &st)
		return slices.ContainsFunc(st.Routes, func(r slack.Route) bool { return r.TS == ts && len(r.Agents) == 2 })
	})
	o.ext.Classify = func(context.Context, string) (bool, error) { return true, nil }
	slackMode(t, o.c, slack.ModeAuto)
	for _, tc := range []struct {
		user, at string
		org      bool
	}{{"U0000XYZ", "1700000060.000000", false}, {"U0000ALX", "1700000061.000000", true}} {
		user, at, org := tc.user, tc.at, tc.org
		question := "what does " + user + " get to know?"
		o.slackEvent(t, "E"+user, threadEvent(user, "C0000DEP", ts, question, at))
		scope := ""
		waitFor(t, "the answer to "+user, func() bool {
			for _, turn := range w.Given() {
				if strings.Contains(turn.Text, "a copy of") && strings.Contains(turn.Text, question) {
					scope = turn.Scope
				}
			}
			return scope != ""
		})
		requiretest.That(t, (scope == "org") == org, "the answer to %s went to %q", user, scope)
	}
}

func TestOverheardChannelReplyChoices(t *testing.T) {
	agents := newAgents(t, "")
	o := newStaffed(t, false, agents)
	o.ext.Relevant = func(context.Context, sdk.Listener, string) (bool, string, error) {
		return true, "", nil
	}
	prompt := "You watch deploys."
	hire := o.create(t, o.c, hireapi.Settings{Name: "ops", Prompt: &prompt})
	app := o.ownBot(t, "ops")
	w := fakeWorkerOf(t, agents)
	const request = "yo kobe can you repsond in this channel without responding to a thread"
	ts := slackTS(1)
	o.botEvent(t, app, "own-signing", "E1", msgEvent("U0000ALX", "C0000DEP", request, ts))
	got := turnOf(t, w, request).Text
	header, _, _ := strings.Cut(got, "\n")
	requiretest.Contains(t, header, `reply_to="slack:C0000DEP/`+ts+`"`)
	requiretest.Contains(t, header, `channel_reply_to="slack:C0000DEP"`)
	requiretest.That(t, !strings.Contains(got, "Answer, in a thread"), "forced thread: %s", got)

	// The scripted worker follows the default. Exercise the alternative separately.
	waitFor(t, "default reply", func() bool { return len(o.posts()) == 1 })
	requiretest.Equal(t, o.posts()[0]["thread_ts"], any(ts))
	post := func(n int) string {
		at := slackTS(n)
		o.botEvent(t, app, "own-signing", fmt.Sprintf("E%d", n), msgEvent("U0000ALX", "C0000DEP", "post in slack:C0000DEP: update", at))
		return at
	}
	_, denied := o.slackTool(t, hire, post(2), "send")
	requiretest.Contains(t, denied, "was not given channel C0000DEP")
	o.setInvited("C0000DEP")
	post(3)
	waitFor(t, "channel post", func() bool { return len(o.posts()) == 2 })
	p := o.posts()[1]
	requiretest.That(t, p["channel"] == "C0000DEP" && p["thread_ts"] == nil, "channel post: %v", p)
}

func TestOrgAppAndOwnBotOverhearingAndChannelAccess(t *testing.T) {
	t.Run("org_app_own_bot_and_read_fallback", func(t *testing.T) {
		o := staffedOrg(t)
		var mu sync.Mutex
		weighed := map[string][]sdk.Listener{}
		o.ext.Relevant = func(_ context.Context, l sdk.Listener, text string) (bool, string, error) {
			mu.Lock()
			weighed[text] = append(weighed[text], l)
			mu.Unlock()
			return strings.Contains(text, "deploy"), "", nil
		}
		prompt := "You watch deploys."
		ops := o.create(t, o.c, hireapi.Settings{Name: "ops", Channels: []string{hireapi.All}, Prompt: &prompt})
		o.create(t, o.c, hireapi.Settings{Name: "watch", Channels: []string{"C0000DEP"}, Prompt: &prompt})
		bot := o.ownBotNamed(t, "Deploy Watcher", "agent-ops")

		for _, f := range o.ext.Summary(t.Context(), "acme").Facts {
			if f.Label == "Channel Messages Nobody Tagged" && f.Value != "Heard Only Where Agents' Bots Are Invited" {
				t.Fatalf("console fact = %q", f.Value)
			}
		}
		// Neither mode lets channel chatter start a hire through the org app.
		o.slackEvent(t, "E1", msgEvent("U0000ALX", "C0000DEP", "the deploy is failing", slackTS(1)))
		time.Sleep(300 * time.Millisecond)
		requiretest.Equal(t, len(o.posts()), 0)
		slackMode(t, o.c, slack.ModeAuto)
		o.slackEvent(t, "E2", msgEvent("U0000ALX", "C0000OTH", "the deploy is failing", slackTS(2)))
		ts := slackTS(3)
		o.slackEvent(t, "E3", msgEvent("U0000ALX", "C0000DEP", "the deploy is failing again", ts))
		time.Sleep(300 * time.Millisecond)
		requiretest.Equal(t, len(o.posts()), 0)
		o.botEvent(t, bot.AppID, "own-signing", "E4", msgEvent("U0000ALX", "C0000DEP", "deploy watcher, is the deploy done", slackTS(4)))
		waitFor(t, "own bot answer", func() bool { return len(o.posts()) == 1 })
		mu.Lock()
		orgL, botL := weighed["the deploy is failing again"], weighed["deploy watcher, is the deploy done"]
		mu.Unlock()
		requiretest.That(t, len(orgL) == 0, "org app weighed %+v", orgL)
		requiretest.That(t, len(botL) == 1 && botL[0].Name == "ops" && botL[0].Handle == "Deploy Watcher", "own bot weighed %+v", botL)

		// Invited channels (including private by name) read via own bot; uninvited falls back to org app.
		o.setInvited("C0000DEP", "G0000WAR")
		for i, target := range []string{"C0000DEP", "#war-room"} {
			o.sendTo(t, ops, "read "+target)
			waitFor(t, "reading "+target, func() bool { return len(o.slack.called("conversations.history")) == i+1 })
			if a := o.slack.auths("conversations.history"); a[i] != "Bearer xoxb-own" {
				t.Fatalf("read %s auth = %s", target, a[i])
			}
		}
		if c := o.slack.called("conversations.history"); c[1]["channel"] != "G0000WAR" {
			t.Fatalf("read %v, want G0000WAR", c[1])
		}
		o.setInvited()
		o.sendTo(t, ops, "read C0000DEP")
		waitFor(t, "fallback read", func() bool { return len(o.slack.called("conversations.history")) == 3 })
		if a := o.slack.auths("conversations.history"); a[2] != "Bearer xoxb-secret" {
			t.Fatalf("fallback read auth = %s", a[2])
		}
	})

	t.Run("own_bot_without_org_app_and_permissions", func(t *testing.T) {
		o := newStaffed(t, false)
		o.ext.Relevant = func(_ context.Context, _ sdk.Listener, text string) (bool, string, error) {
			return strings.Contains(text, "deploy"), "", nil
		}
		prompt := "You watch deploys."
		ops := o.create(t, o.c, hireapi.Settings{Name: "ops", Prompt: &prompt})
		app := o.ownBot(t, "ops")

		var st slack.Status
		o.post(t, "slack/status", struct{}{}, &st)
		requiretest.That(t, !st.Installed && st.Mode != slack.ModeAuto, "status %+v, want org app uninstalled and auto mode off", st)
		ts := slackTS(1)
		o.botEvent(t, app, "own-signing", "E1", msgEvent("U0000ALX", "C0000DEP", "the deploy is failing", ts))
		waitFor(t, "own bot overhear", func() bool { return len(o.posts()) == 1 })
		if p := o.posts()[0]; p["channel"] != "C0000DEP" || p["thread_ts"] != ts || p["text"] != "you said: the deploy is failing" || o.slack.auths("chat.postMessage")[0] != "Bearer xoxb-own" {
			t.Fatalf("posted %v", p)
		}

		ask := func(id, text string, n int) string {
			mts := slackTS(n)
			o.botEvent(t, app, "own-signing", id, threadEvent("U0000ALX", "C0000DEP", ts, text, mts))
			return mts
		}
		ask("E2", "is it the migration?", 2)
		waitFor(t, "thread answer", func() bool { return len(o.posts()) == 2 })
		if p := o.posts()[1]; p["thread_ts"] != ts || p["text"] != "you said: is it the migration?" {
			t.Fatalf("thread answer: %v", p)
		}
		o.setInvited("C0000DEP")
		ask("E3", "post in C0000DEP: all clear", 3)
		waitFor(t, "top-level post", func() bool { return len(o.posts()) == 3 })
		if p := o.posts()[2]; p["channel"] != "C0000DEP" || p["thread_ts"] != nil || p["text"] != "all clear" || o.slack.auths("chat.postMessage")[2] != "Bearer xoxb-own" {
			t.Fatalf("top-level post: %v", p)
		}
		if _, got := o.slackTool(t, ops, ask("E4", "read C0000DEP", 4), "read_slack"); !strings.Contains(got, "ship it") || !slices.Equal(o.slack.auths("conversations.history"), []string{"Bearer xoxb-own"}) {
			t.Fatalf("invited read: %q", got)
		}
		if _, got := o.slackTool(t, ops, ask("E5", "post in C0000OTH: hello", 5), "send"); !strings.Contains(got, "was not given channel C0000OTH") {
			t.Fatalf("uninvited post: %q", got)
		}
		if _, got := o.slackTool(t, ops, ask("E6", "read C0000OTH", 6), "read_slack"); !strings.Contains(got, "was not given channel C0000OTH") || len(o.posts()) != 3 || len(o.slack.called("conversations.history")) != 1 {
			t.Fatalf("uninvited read: %q", got)
		}
		o.post(t, "agents/edit", hireapi.Settings{Name: "ops", Deny: []string{"send_to_slack", "send_to_agents", "send_to_people"}}, nil)
		o.slackJournalEntry(t, ops, ask("E7", "still failing?", 7), "send denied", func(e slackJournalEntry) bool {
			return e.Role == "tool" && e.Name == "send" && strings.Contains(e.Result, "were not given send") ||
				e.Role == "assistant" && e.Text == "tool send: no such tool"
		})
		requiretest.Equal(t, len(o.posts()), 3)
	})

	t.Run("session_bot_does_not_overhear", func(t *testing.T) {
		o, _, _, c, ext := slackOrgExt(t)
		ext.Relevant = func(context.Context, sdk.Listener, string) (bool, string, error) { return true, "", nil }
		requiretest.NoError(t, c.Post(t.Context(), "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: "Acme Agents"}, nil))
		o.installOAuth(t, bots(t, c, slack.BotsRequest{Op: "create", Name: "Deployer", Agent: "cc-00000001"}).Bots[0].InstallURL)
		for _, f := range ext.Summary(t.Context(), "acme").Facts {
			requiretest.That(t, !(f.Label == "Channel Messages Nobody Tagged" && f.Value != "Not Heard"), "session bot console fact = %q", f.Value)
		}
	})
}

type heardLog struct {
	mu    sync.Mutex
	lines []string
	seen  []string
}

func (h *heardLog) Enabled(context.Context, slog.Level) bool { return true }
func (h *heardLog) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *heardLog) WithGroup(string) slog.Handler            { return h }
func (h *heardLog) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "slack channel messages heard and not" {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	line := r.Message
	r.Attrs(func(a slog.Attr) bool {
		line += " " + a.Key + "=" + a.Value.String()
		if a.Key != "org" && !slices.Contains(h.seen, a.Key) {
			h.seen = append(h.seen, a.Key)
		}
		return true
	})
	slices.Sort(h.seen)
	h.lines = append(h.lines, line)
	return nil
}

func TestOverhearDropReasonLoggingAndRateLimit(t *testing.T) {
	log, was := &heardLog{}, slog.Default()
	slog.SetDefault(slog.New(log))
	t.Cleanup(func() { slog.SetDefault(was) })

	o := staffedOrg(t)
	o.ext.Relevant = func(_ context.Context, _ sdk.Listener, text string) (bool, string, error) {
		switch {
		case text == "quiet":
			return false, "", nil
		case strings.Contains(text, "boom"):
			return false, "", fmt.Errorf("model down")
		case !strings.Contains(text, "deploy"):
			return false, "social", nil
		}
		return true, "", nil
	}
	prompt := "You watch deploys."
	o.create(t, o.c, hireapi.Settings{Name: "ops", Prompt: &prompt})
	app := o.ownBot(t, "ops")
	ev := func(text string, n int) map[string]any { return msgEvent("U0000ALX", "C0000DEP", text, slackTS(n)) }

	// Default 1-minute HeardEvery logs only the first dropped message in a burst.
	for i := 1; i <= 5; i++ {
		o.botEvent(t, app, "own-signing", fmt.Sprintf("Q%d", i), ev("quiet", i))
	}
	waitFor(t, "first count logged", func() bool { log.mu.Lock(); defer log.mu.Unlock(); return len(log.seen) == 1 })
	time.Sleep(300 * time.Millisecond)
	log.mu.Lock()
	requiretest.That(t, len(log.lines) == 1 && strings.HasSuffix(log.lines[0], "org=acme bot.below_threshold=1"), "rate-limited log: %q", log.lines)
	log.mu.Unlock()

	// Unthrottled, every drop/hear gate logs its reason alone with no message, ID, or agent leaks.
	o.ext.HeardEvery = time.Nanosecond
	want := []string{"bot.below_threshold"}
	check := func(id, reason string, event, env map[string]any) {
		t.Helper()
		full := map[string]any{"type": "event_callback", "team_id": "T1", "api_app_id": app, "event_id": id, "event": event}
		for k, v := range env {
			full[k] = v
		}
		requiretest.Equal(t, o.botEventFrom(t, app, "own-signing", full), http.StatusOK)
		want = append(want, "bot."+reason)
		slices.Sort(want)
		waitFor(t, "reason "+reason, func() bool { log.mu.Lock(); defer log.mu.Unlock(); return slices.Equal(log.seen, want) })
	}

	joined := ev("<@U0000ALX> joined", 17)
	joined["subtype"] = "channel_join"
	for i, c := range []struct {
		reason     string
		event, env map[string]any
	}{
		{"social", ev("lunch?", 11), nil},
		{"quoted", ev("&gt; the deploy is failing", 12), nil},
		{"mentions_someone", ev("<@U0000BOB> the deploy is failing", 13), nil},
		{"stale", msgEvent("U0000ALX", "C0000DEP", "the deploy failed", fmt.Sprintf("%d.000000", time.Now().Add(-time.Hour).Unix())), nil},
		{"slack_connect", ev("the deploy is failing", 14), map[string]any{"is_ext_shared_channel": true}},
		{"other_workspace", ev("the deploy is failing", 15), map[string]any{"team_id": "T2"}},
		{"thread_not_followed", threadEvent("U0000ALX", "C0000DEP", slackTS(99), "the deploy is failing", slackTS(16)), nil},
		{"subtype", joined, nil},
		{"relevance_error", ev("boom, the deploy", 18), nil},
		{"heard", ev("the deploy is failing", 19), nil},
	} {
		check(fmt.Sprintf("E%d", i+1), c.reason, c.event, c.env)
	}
	waitFor(t, "heard answer", func() bool { return len(o.posts()) == 1 })

	o.post(t, "agents/edit", hireapi.Settings{Name: "ops", Deny: []string{"read_slack"}}, nil)
	check("E11", "no_listener", ev("the deploy is failing", 20), nil)
	o.post(t, "agents/edit", hireapi.Settings{Name: "ops", Allow: []string{"read_slack"}}, nil)
	restrict(t, o.c)
	check("E12", "sender_not_linked", msgEvent("U0000EVE", "C0000DEP", "the deploy is failing", slackTS(21)), nil)
	link(t, &org{o.Org}, "U0000ALX", "u_alex", "Alex")
	bots(t, o.c, slack.BotsRequest{Op: "archive", Name: "Ops"})
	check("E13", "bot_archived", ev("the deploy is failing", 22), nil)
	if len(o.posts()) != 1 || len(o.slack.called("reactions.add"))+len(o.slack.called("reactions.remove")) != 0 {
		t.Fatalf("unexpected posts=%d or reactions", len(o.posts()))
	}

	log.mu.Lock()
	defer log.mu.Unlock()
	for _, l := range log.lines {
		for _, leak := range []string{"deploy", "lunch", "quiet", "U0000", "C0000", app, "ops", "Ops", "You watch", "agent="} {
			requiretest.That(t, !strings.Contains(l, leak), "logged %q containing %q", l, leak)
		}
	}
}

func TestHirePostKeepsItsOriginWhenRelayed(t *testing.T) {
	for _, own := range []bool{false, true} {
		t.Run(fmt.Sprintf("ownBot=%t", own), func(t *testing.T) {
			agents := newAgents(t, "")
			o := staffedOrg(t, agents)
			ops, w := o.ops(t), fakeWorkerOf(t, agents)
			help := o.create(t, o.c, hireapi.Settings{Name: "help", Machines: []string{hireapi.All}})
			var app string
			if own {
				o.post(t, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1"}, nil)
				var out struct{ Apps []hireapi.HireApp }
				o.post(t, "agents/app", map[string]any{"name": "ops"}, &out)
				o.installOAuth(t, out.Apps[0].InstallURL)
				app = bots(t, o.c, slack.BotsRequest{Op: "list"}).Bots[0].AppID
			}
			for _, name := range []string{"help", "ops"} {
				o.post(t, "agents/edit", hireapi.Settings{Name: name, Channels: []string{"C0000DEP"}}, nil)
			}
			out, err := o.c.Send(t.Context(), agentapi.SendRequest{To: "#deploys", Text: "Ready?", Agent: "cc-00000001"})
			requiretest.NoError(t, err)
			thread := out.Results[0].ID
			o.sendTo(t, help, "remember the launch code")
			o.sendTo(t, help, "post in "+thread+": here")
			o.waitSettled(t)
			check := func(text string, org bool) {
				t.Helper()
				waitFor(t, "echo of "+text, func() bool {
					for _, turn := range w.Given() {
						if strings.Contains(turn.Text, "Slack message from agent") && strings.Contains(turn.Text, ops) && strings.HasSuffix(turn.Text, "\n\n"+text) && turn.Said != "" {
							requiretest.That(t, (turn.Scope == "org") == org && (org || !strings.Contains(turn.Said, "launch code")), "unexpected echo: %+v", turn)
							return true
						}
					}
					return false
				})
			}
			o.sendTo(t, ops, "post in "+thread+": org post")
			check("org post", true)
			ev := threadEvent("U0000XYZ", "C0000DEP", strings.TrimPrefix(thread, "slack:C0000DEP/"), "post in "+thread+": recall", "1700000060.000000")
			if own {
				o.botEvent(t, app, "own-signing", "E1", ev)
			} else {
				o.slackEvent(t, "E1", ev)
			}
			check("recall", false)
		})
	}
}
