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

	"contextdrop.dev/context-drop/internal/require"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/extensions/slack"
	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
)

func TestAgentsInAThreadHearEachOtherAndAutoCopies(t *testing.T) {
	o, _, laptop, c, ext := slackOrgExt(t)
	ctx := t.Context()
	laptop.Mu.Lock()
	laptop.AgentList = append(laptop.AgentList, agent("laptop", "cc-00000002", "/work/app", "main", "", "2026-11-17T10:00:00Z"))
	laptop.Mu.Unlock()
	waitFor(t, "second agent", func() bool { return len(o.Server.Agents("acme")) == 2 })
	out, err := c.Send(ctx, pool.SendRequest{To: "#deploys", Text: "May I ship v2?", Agent: "cc-00000001"})
	require.NoError(t, err)
	thread, ts := out.Results[0].ID, strings.TrimPrefix(out.Results[0].ID, "slack:C0000DEP/")
	other := map[string]string{"cc-00000001": "cc-00000002", "cc-00000002": "cc-00000001"}
	post := func(a, text string) {
		_, err := c.Send(ctx, pool.SendRequest{To: thread, Text: text, Agent: a})
		require.NoError(t, err)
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
	require.Equal(t, len(laptop.Heard("cc-00000002", "relay 4")), 0)

	// Person mentioning someone else reaches both agents marked "not to you" and resets the relay cap.
	o.slackEvent(t, "E1", threadEvent("U0000ALX", "C0000DEP", ts, "<@U0000BOB> can you approve?", "1700000050.000000"))
	for _, a := range []string{"cc-00000001", "cc-00000002"} {
		waitFor(t, a+" hears person", func() bool { return len(laptop.Heard(a, "can you approve?")) == 1 })
		require.Contains(t, laptop.Heard(a, "can you approve?")[0].Text, "not to you")
	}
	post("cc-00000002", "relay 5")
	waitFor(t, "relay resumed", func() bool { return len(laptop.Heard("cc-00000001", "relay 5")) == 1 })

	// In auto mode, copies answer a question and each agent hears the other's copy without consuming relay turns.
	ext.Classify = func(context.Context, string) (bool, error) { return true, nil }
	slackMode(t, c, slack.ModeAuto)
	o.slackEvent(t, "E2", threadEvent("U0000ALX", "C0000DEP", ts, "which region?", "1700000060.000000"))
	for a, them := range other {
		waitFor(t, a+" hears copy", func() bool { return len(laptop.Heard(a, "a copy of "+them+" says: ")) == 1 })
		require.Contains(t, laptop.Heard(a, "a copy of "+them+" says: ")[0].Text, `answered a person's question in the thread, "which region?"`)
	}
	for i, a := range []string{"cc-00000001", "cc-00000002", "cc-00000001"} {
		text := "after " + string(rune('1'+i))
		post(a, text)
		waitFor(t, text, func() bool { return len(laptop.Heard(other[a], text)) == 1 })
	}
}

func TestOrgAppAndOwnBotOverhearingAndChannelAccess(t *testing.T) {
	t.Run("org_app_own_bot_and_read_fallback", func(t *testing.T) {
		o := staffedOrg(t)
		var mu sync.Mutex
		weighed := map[string][]extensionapi.Listener{}
		o.ext.Relevant = func(_ context.Context, l extensionapi.Listener, text string) (bool, string, error) {
			mu.Lock()
			weighed[text] = append(weighed[text], l)
			mu.Unlock()
			return strings.Contains(text, "deploy"), "", nil
		}
		prompt := "You watch deploys."
		ops := o.create(t, o.c, hires.Settings{Name: "ops", Channels: []string{hires.All}, Prompt: &prompt})
		o.create(t, o.c, hires.Settings{Name: "watch", Channels: []string{"C0000DEP"}, Prompt: &prompt})
		bot := o.ownBotNamed(t, "Deploy Watcher", "agent-ops")

		// Send mode: console fact notes own bots hear where invited; org app does not overhear.
		for _, f := range o.ext.Summary(t.Context(), "acme").Facts {
			if f.Label == "Channel Messages Nobody Tagged" && f.Value != "Heard Where Agents' Bots Are Invited; Not Through the Org's App (Auto Mode Off)" {
				t.Fatalf("console fact = %q", f.Value)
			}
		}
		o.slackEvent(t, "E1", msgEvent("U0000ALX", "C0000DEP", "the deploy is failing", slackTS(1)))
		time.Sleep(300 * time.Millisecond)
		require.Equal(t, len(o.posts()), 0)

		// Auto mode: org app filters wrong channel/social/mentions/stale, skips hires with own bots, and passes prompt without handle.
		slackMode(t, o.c, slack.ModeAuto)
		o.slackEvent(t, "E2", msgEvent("U0000ALX", "C0000DEP", "lunch?", slackTS(2)))
		o.slackEvent(t, "E3", msgEvent("U0000ALX", "C0000OTH", "the deploy is failing", slackTS(3)))
		o.slackEvent(t, "E4", msgEvent("U0000ALX", "C0000DEP", "<@U0000BOB> the deploy is failing", slackTS(4)))
		o.slackEvent(t, "E5", msgEvent("U0000ALX", "C0000DEP", "the deploy failed", fmt.Sprintf("%d.000000", time.Now().Add(-time.Hour).Unix())))
		ts := slackTS(6)
		o.slackEvent(t, "E6", msgEvent("U0000ALX", "C0000DEP", "the deploy is failing again", ts))
		waitFor(t, "org app overhear", func() bool { return len(o.posts()) == 1 })
		time.Sleep(300 * time.Millisecond)
		if p := o.posts(); len(p) != 1 || p[0]["channel"] != "C0000DEP" || p[0]["thread_ts"] != ts || p[0]["text"] != "you said: the deploy is failing again" {
			t.Fatalf("org app posted %v", p)
		}
		mu.Lock()
		orgL := slices.Clone(weighed["the deploy is failing again"])
		mu.Unlock()
		require.That(t, len(orgL) == 1 && orgL[0].Name == "watch" && orgL[0].Prompt == prompt && orgL[0].Handle == "", "org app weighed %+v", orgL)

		// Own bot passes display name as Handle and only weighs its own hire.
		o.botEvent(t, bot.AppID, "own-signing", "E7", msgEvent("U0000ALX", "C0000DEP", "deploy watcher, is the deploy done", slackTS(7)))
		waitFor(t, "own bot answer", func() bool { return len(o.posts()) == 2 })
		mu.Lock()
		botL := slices.Clone(weighed["deploy watcher, is the deploy done"])
		mu.Unlock()
		require.That(t, len(botL) == 1 && botL[0].Name == "ops" && botL[0].Handle == "Deploy Watcher", "own bot weighed %+v", botL)

		// Invited channels (including private by name) read via own bot; uninvited falls back to org app.
		o.setInvited("C0000DEP", "G0000WAR")
		for i, target := range []string{"C0000DEP", "#war-room"} {
			o.sendTo(t, ops, "read "+target)
			waitFor(t, "reading "+target, func() bool { return len(o.slack.called("conversations.history")) == i+1 })
			if a := o.slack.auths("conversations.history"); a[i] != "Bearer xoxb-own" {
				t.Fatalf("read %s auth = %s, want own bot", target, a[i])
			}
		}
		if c := o.slack.called("conversations.history"); c[1]["channel"] != "G0000WAR" {
			t.Fatalf("read %v, want G0000WAR", c[1])
		}
		o.setInvited()
		o.sendTo(t, ops, "read C0000DEP")
		waitFor(t, "fallback read", func() bool { return len(o.slack.called("conversations.history")) == 3 })
		if a := o.slack.auths("conversations.history"); a[2] != "Bearer xoxb-secret" {
			t.Fatalf("fallback read auth = %s, want org app", a[2])
		}
	})

	t.Run("own_bot_without_org_app_and_permissions", func(t *testing.T) {
		o := newStaffed(t, false)
		o.ext.Relevant = func(_ context.Context, _ extensionapi.Listener, text string) (bool, string, error) {
			return strings.Contains(text, "deploy"), "", nil
		}
		prompt := "You watch deploys."
		ops := o.create(t, o.c, hires.Settings{Name: "ops", Prompt: &prompt})
		app := o.ownBot(t, "ops")

		var st slack.Status
		o.post(t, "slack/status", struct{}{}, &st)
		require.That(t, !st.Installed && st.Mode != slack.ModeAuto, "status %+v, want org app uninstalled and auto mode off", st)
		ts := slackTS(1)
		o.botEvent(t, app, "own-signing", "E1", msgEvent("U0000ALX", "C0000DEP", "the deploy is failing", ts))
		waitFor(t, "own bot overhear", func() bool { return len(o.posts()) == 1 })
		if p := o.posts()[0]; p["channel"] != "C0000DEP" || p["thread_ts"] != ts || p["text"] != "you said: the deploy is failing" || o.slack.auths("chat.postMessage")[0] != "Bearer xoxb-own" {
			t.Fatalf("posted %v", p)
		}

		ask := func(id, text string, n int) string {
			t.Helper()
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
			t.Fatalf("invited read: %q auths=%v", got, o.slack.auths("conversations.history"))
		}
		if _, got := o.slackTool(t, ops, ask("E5", "post in C0000OTH: hello", 5), "message_slack"); !strings.Contains(got, "was not given channel C0000OTH") {
			t.Fatalf("uninvited post: %q", got)
		}
		if _, got := o.slackTool(t, ops, ask("E6", "read C0000OTH", 6), "read_slack"); !strings.Contains(got, "was not given channel C0000OTH") || len(o.posts()) != 3 || len(o.slack.called("conversations.history")) != 1 {
			t.Fatalf("uninvited read: %q posts=%d reads=%d", got, len(o.posts()), len(o.slack.called("conversations.history")))
		}
		o.post(t, "agents/edit", hires.Settings{Name: "ops", Deny: []string{"message_slack"}}, nil)
		o.slackJournalEntry(t, ops, ask("E7", "still failing?", 7), "message_slack denied", func(e slackJournalEntry) bool {
			return e.Role == "tool" && e.Name == "message_slack" && strings.Contains(e.Result, "was not given message_slack") ||
				e.Role == "assistant" && e.Text == "tool message_slack: no such tool"
		})
		require.Equal(t, len(o.posts()), 3)
	})

	t.Run("session_bot_does_not_overhear", func(t *testing.T) {
		o, _, _, c, ext := slackOrgExt(t)
		ext.Relevant = func(context.Context, extensionapi.Listener, string) (bool, string, error) { return true, "", nil }
		require.NoError(t, c.Post(t.Context(), "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: "Acme Agents"}, nil))
		o.installOAuth(t, bots(t, c, slack.BotsRequest{Op: "create", Name: "Deployer", Agent: "cc-00000001"}).Bots[0].InstallURL)
		for _, f := range ext.Summary(t.Context(), "acme").Facts {
			require.That(t, !(f.Label == "Channel Messages Nobody Tagged" && f.Value != "Not Heard (Auto Mode Off)"), "session bot console fact = %q", f.Value)
		}
	})
}

type heardLog struct {
	mu    sync.Mutex
	lines []string
}

func (h *heardLog) Enabled(context.Context, slog.Level) bool { return true }
func (h *heardLog) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *heardLog) WithGroup(string) slog.Handler            { return h }
func (h *heardLog) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "slack channel messages heard and not" {
		return nil
	}
	line := r.Message
	r.Attrs(func(a slog.Attr) bool { line += " " + a.Key + "=" + a.Value.String(); return true })
	h.mu.Lock()
	h.lines = append(h.lines, line)
	h.mu.Unlock()
	return nil
}

func (h *heardLog) reasons() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, l := range h.lines {
		for _, f := range strings.Fields(l) {
			if k, _, ok := strings.Cut(f, "="); ok && k != "org" && !slices.Contains(out, k) {
				out = append(out, k)
			}
		}
	}
	slices.Sort(out)
	return out
}

func TestOverhearDropReasonLoggingAndRateLimit(t *testing.T) {
	log, was := &heardLog{}, slog.Default()
	slog.SetDefault(slog.New(log))
	t.Cleanup(func() { slog.SetDefault(was) })

	o := staffedOrg(t)
	o.ext.Relevant = func(_ context.Context, _ extensionapi.Listener, text string) (bool, string, error) {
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
	o.create(t, o.c, hires.Settings{Name: "ops", Prompt: &prompt})
	app := o.ownBot(t, "ops")

	// With default 1-minute HeardEvery, 5 dropped messages emit only the first line.
	for i := 1; i <= 5; i++ {
		o.botEvent(t, app, "own-signing", fmt.Sprintf("Q%d", i), msgEvent("U0000ALX", "C0000DEP", "quiet", slackTS(i)))
	}
	waitFor(t, "first count logged", func() bool { return len(log.reasons()) == 1 })
	time.Sleep(300 * time.Millisecond)
	log.mu.Lock()
	require.That(t, len(log.lines) == 1 && strings.HasSuffix(log.lines[0], "org=acme bot.below_threshold=1"), "rate-limited log: %q", log.lines)
	log.mu.Unlock()

	// With HeardEvery unthrottled, every gate logs its reason alone with no message/ID/agent leaks.
	o.ext.HeardEvery = time.Nanosecond
	want := []string{"bot.below_threshold"}
	check := func(id, reason string, ev, env map[string]any) {
		t.Helper()
		full := map[string]any{"type": "event_callback", "team_id": "T1", "api_app_id": app, "event_id": id, "event": ev}
		for k, v := range env {
			full[k] = v
		}
		require.Equal(t, o.botEventFrom(t, app, "own-signing", full), http.StatusOK)
		want = append(want, "bot."+reason)
		slices.Sort(want)
		waitFor(t, "reason "+reason, func() bool { return slices.Equal(log.reasons(), want) })
	}

	joined := msgEvent("U0000ALX", "C0000DEP", "<@U0000ALX> joined", slackTS(17))
	joined["subtype"] = "channel_join"
	for i, c := range []struct {
		reason  string
		ev, env map[string]any
	}{
		{"social", msgEvent("U0000ALX", "C0000DEP", "lunch?", slackTS(11)), nil},
		{"quoted", msgEvent("U0000ALX", "C0000DEP", "&gt; the deploy is failing", slackTS(12)), nil},
		{"mentions_someone", msgEvent("U0000ALX", "C0000DEP", "<@U0000BOB> the deploy is failing", slackTS(13)), nil},
		{"stale", msgEvent("U0000ALX", "C0000DEP", "the deploy failed", fmt.Sprintf("%d.000000", time.Now().Add(-time.Hour).Unix())), nil},
		{"slack_connect", msgEvent("U0000ALX", "C0000DEP", "the deploy is failing", slackTS(14)), map[string]any{"is_ext_shared_channel": true}},
		{"other_workspace", msgEvent("U0000ALX", "C0000DEP", "the deploy is failing", slackTS(15)), map[string]any{"team_id": "T2"}},
		{"thread_not_followed", threadEvent("U0000ALX", "C0000DEP", slackTS(99), "the deploy is failing", slackTS(16)), nil},
		{"subtype", joined, nil},
		{"relevance_error", msgEvent("U0000ALX", "C0000DEP", "boom, the deploy", slackTS(18)), nil},
		{"heard", msgEvent("U0000ALX", "C0000DEP", "the deploy is failing", slackTS(19)), nil},
	} {
		check(fmt.Sprintf("E%d", i+1), c.reason, c.ev, c.env)
	}
	waitFor(t, "heard answer", func() bool { return len(o.posts()) == 1 })

	o.post(t, "agents/edit", hires.Settings{Name: "ops", Deny: []string{"read_slack"}}, nil)
	check("E11", "no_listener", msgEvent("U0000ALX", "C0000DEP", "the deploy is failing", slackTS(20)), nil)
	o.post(t, "agents/edit", hires.Settings{Name: "ops", Allow: []string{"read_slack"}}, nil)
	restrict(t, o.c)
	check("E12", "sender_not_linked", msgEvent("U0000EVE", "C0000DEP", "the deploy is failing", slackTS(21)), nil)
	o.post(t, "slack/members", map[string]string{"op": "add", "user": "U0000ALX"}, nil)
	bots(t, o.c, slack.BotsRequest{Op: "archive", Name: "Ops"})
	check("E13", "bot_archived", msgEvent("U0000ALX", "C0000DEP", "the deploy is failing", slackTS(22)), nil)
	require.Equal(t, len(o.posts()), 1)

	log.mu.Lock()
	defer log.mu.Unlock()
	for _, l := range log.lines {
		for _, leak := range []string{"deploy", "lunch", "quiet", "U0000", "C0000", app, "ops", "Ops", "You watch", "agent="} {
			require.That(t, !strings.Contains(l, leak), "logged %q containing %q", l, leak)
		}
	}
}
