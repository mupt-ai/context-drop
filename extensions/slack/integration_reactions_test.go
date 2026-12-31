package slack_test

import (
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/requiretest"
)

func TestAHireReactsOnlyWhenAllowedAndAsTheSelectedApp(t *testing.T) {
	ext := newAgents(t, "")
	o, w := staffedOrg(t, ext), fakeWorkerOf(t, ext)
	o.ops(t)
	app := o.ownBot(t, "ops")
	const dm, channel = "D0000ALX", "C0000DEP"
	first, reply := slackTS(11), slackTS(12)

	var turn workerTurn
	active := func(event string) func() {
		release := w.HoldTurns()
		t.Cleanup(release)
		o.botEvent(t, app, "own-signing", event, msgEvent("U0000ALX", dm, "list agents\n"+event+"\nlist agents", slackTS(20+len(w.Given()))))
		turn = turnOf(t, w, "\n"+event+"\n")
		return release
	}
	react := func(ch, ts, as string) (string, error) {
		call := agentapi.Client{Membership: agentapi.Membership{Server: o.Srv.URL, Org: "acme", Machine: hireapi.Machine("ops"), Credential: turn.Token}}
		var out struct{ Text string }
		err := call.Post(t.Context(), "agents/tool", map[string]any{"tool": "react_slack", "turn": turn.ID, "scope": turn.Scope,
			"args": map[string]string{"channel": ch, "ts": ts, "emoji": ":thumbsup:", "as": as}}, &out)
		return out.Text, err
	}

	release := active("reaction-default")
	stale := turn
	if _, err := react(dm, first, ""); err == nil || !strings.Contains(err.Error(), "not given react_slack") {
		t.Fatalf("reaction not denied by default: %v", err)
	}
	release()
	o.waitSettled(t)

	o.post(t, "agents/edit", hireapi.Settings{Name: "ops", Allow: []string{"react_slack"}}, nil)
	if _, err := react(dm, first, ""); err == nil || !strings.Contains(err.Error(), "no longer owns") {
		t.Fatalf("policy change did not invalidate stale turn: %v", err)
	}
	release = active("reaction-granted")
	requiretest.That(t, turn.Scope != stale.Scope, "policy change shared old scope")
	if _, err := react("C0000NOPE", first, ""); err == nil {
		t.Fatal("reaction to unauthorized channel succeeded")
	}
	if _, err := react(dm, first, "A0000000"); err == nil || len(o.slack.called("reactions.add")) != 0 {
		t.Fatalf("unassigned bot reaction err=%v calls=%d", err, len(o.slack.called("reactions.add")))
	}

	o.setInvited(channel)
	for _, target := range [][2]string{{dm, first}, {channel, reply}} {
		if got, err := react(target[0], target[1], app); err != nil || got != "reaction added" {
			t.Fatalf("react: %q %v", got, err)
		}
		if got, err := react(target[0], target[1], app); err != nil || got != "already reacted" {
			t.Fatalf("duplicate reaction: %q %v", got, err)
		}
	}
	if _, err := react(channel, reply, "org"); err == nil {
		t.Fatal("own bot invitation authorized org app")
	}
	release()
	o.waitSettled(t)

	o.post(t, "agents/edit", hireapi.Settings{Name: "ops", Channels: []string{channel}}, nil)
	defer active("reaction-org-channel")()
	if got, err := react(channel, reply, "org"); err != nil || got != "reaction added" {
		t.Fatalf("explicit org reaction: %q %v", got, err)
	}
	if got := o.slack.auths("reactions.add"); !slices.Equal(got, []string{"Bearer xoxb-own", "Bearer xoxb-own", "Bearer xoxb-own", "Bearer xoxb-own", "Bearer xoxb-secret"}) {
		t.Fatalf("unexpected reaction callers: %v", got)
	}
	if !slices.Equal(o.slack.reactions("add", first), []string{"thumbsup", "thumbsup"}) ||
		!slices.Equal(o.slack.reactions("add", reply), []string{"thumbsup", "thumbsup", "thumbsup"}) ||
		len(o.slack.called("reactions.remove"))+len(o.slack.called("conversations.open"))+len(o.slack.called("conversations.join")) != 0 {
		t.Fatal("unexpected reaction payloads, removals, or conversation opens/joins")
	}
}

func TestAHireCannotCallSlackWhenTheExtensionIsDisabled(t *testing.T) {
	ext := newAgents(t, "")
	o, w := newOrg(t, ext), fakeWorkerOf(t, ext)
	c, ctx := o.Join(&fakeMachine{Name: "laptop"}), t.Context()
	var hire hireapi.Status
	requiretest.NoError(t, c.Post(ctx, "agents/create", hireapi.Settings{E2BKey: "e2b-test-key", Name: "ops", Key: "sk-ant-fake"}, &hire))
	waitFor(t, "hire online", func() bool {
		return slices.ContainsFunc(o.Server.Agents("acme"), func(a agentapi.Agent) bool { return a.ID == hire.Agent && a.Status != agentapi.StatusOffline })
	})
	defer w.HoldTurns()()
	if _, err := c.Send(ctx, agentapi.SendRequest{Target: agentapi.Selector{ID: hire.Agent}, Text: "fixture"}); err != nil {
		t.Fatal(err)
	}
	turn := turnOf(t, w, "fixture")
	call := agentapi.Client{Membership: agentapi.Membership{Server: o.Srv.URL, Org: "acme", Machine: hireapi.Machine("ops"), Credential: turn.Token}}
	for _, tool := range []string{"react_slack", "send_to_slack", "read_slack"} {
		err := call.Post(ctx, "agents/tool", map[string]string{"tool": tool, "turn": turn.ID, "scope": turn.Scope}, nil)
		requiretest.That(t, err != nil && strings.Contains(err.Error(), "not given "+tool), "tool %s with Slack disabled: %v", tool, err)
	}
}
