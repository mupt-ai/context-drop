package slack_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
)

func TestAHireReactsOnlyWhenAllowedAndAsTheSelectedApp(t *testing.T) {
	ext := newAgents(t, "")
	o := newStaffed(t, true, ext)
	w := fakeWorkerOf(t, ext)
	o.ops(t)
	ctx := context.Background()
	app := o.ownBot(t, "ops")
	const dm, channel = "D0000ALX", "C0000DEP"
	first, reply := slackTS(11), slackTS(12)
	active := func(event string) (workerTurn, func()) {
		t.Helper()
		release := w.HoldTurns()
		t.Cleanup(release)
		o.botEvent(t, app, "own-signing", event, map[string]any{"type": "message", "channel": dm, "channel_type": "im", "user": "U0000ALX", "ts": slackTS(20 + len(w.Given())), "text": "list agents\n" + event + "\nlist agents"})
		return turnOf(t, w, "\n"+event+"\n"), release
	}
	drain := func(release func()) {
		release()
		waitFor(t, "reaction fixture to settle", func() bool {
			var list hires.List
			return o.c.Post(ctx, "agents/list", struct{}{}, &list) == nil && len(list.Agents) == 1 && list.Agents[0].Waiting == 0
		})
	}
	turn, release := active("reaction-default")
	stale := turn
	react := func(channel, ts, as string) (string, error) {
		call := pool.Client{Membership: pool.Membership{Server: o.Srv.URL, Org: "acme", Machine: hires.Machine("ops"), Credential: turn.Token}}
		var out struct{ Text string }
		err := call.Post(ctx, "agents/tool", map[string]any{"tool": "react_slack", "turn": turn.ID, "scope": turn.Scope, "args": map[string]string{"channel": channel, "ts": ts, "emoji": ":thumbsup:", "as": as}}, &out)
		return out.Text, err
	}
	if _, err := react(dm, first, ""); err == nil || !strings.Contains(err.Error(), "not given react_slack") {
		t.Fatalf("reaction was not denied by default: %v", err)
	}
	drain(release)
	if err := o.c.Post(ctx, "agents/edit", hires.Settings{Name: "ops", Allow: []string{"react_slack"}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := react(dm, first, ""); err == nil || !strings.Contains(err.Error(), "no longer owns") {
		t.Fatalf("policy change did not invalidate old context: %v", err)
	}
	turn, release = active("reaction-granted")
	if turn.Scope == stale.Scope {
		t.Fatal("policy change shared the old scope")
	}
	if _, err := react("C0000NOPE", first, ""); err == nil {
		t.Fatal("reaction to an unauthorized channel succeeded")
	}
	if _, err := react(dm, first, "A0000000"); err == nil {
		t.Fatal("reaction as a bot not assigned to the hire succeeded")
	}
	if len(o.slack.called("reactions.add")) != 0 {
		t.Fatal("denied or automatic reaction reached Slack")
	}
	o.slack.mu.Lock()
	o.slack.invited = []string{channel}
	o.slack.mu.Unlock()
	for _, target := range [][2]string{{dm, first}, {channel, reply}} {
		if got, err := react(target[0], target[1], app); err != nil || got != "reaction added" {
			t.Fatalf("react: %q %v", got, err)
		}
		if got, err := react(target[0], target[1], app); err != nil || got != "already reacted" {
			t.Fatalf("duplicate reaction: %q %v", got, err)
		}
	}
	if _, err := react(channel, reply, "org"); err == nil {
		t.Fatal("the own bot's invitation authorized the org app")
	}
	drain(release)
	if err := o.c.Post(ctx, "agents/edit", hires.Settings{Name: "ops", Channels: []string{channel}}, nil); err != nil {
		t.Fatal(err)
	}
	turn, release = active("reaction-org-channel")
	defer release()
	if got, err := react(channel, reply, "org"); err != nil || got != "reaction added" {
		t.Fatalf("explicit org reaction: %q %v", got, err)
	}
	if got := o.slack.auths("reactions.add"); !slices.Equal(got, []string{"Bearer xoxb-own", "Bearer xoxb-own", "Bearer xoxb-own", "Bearer xoxb-own", "Bearer xoxb-secret"}) {
		t.Fatalf("unexpected reaction callers: %v", got)
	}
	if !slices.Equal(o.slack.reactions("add", first), []string{"thumbsup", "thumbsup"}) ||
		!slices.Equal(o.slack.reactions("add", reply), []string{"thumbsup", "thumbsup", "thumbsup"}) || len(o.slack.called("reactions.remove")) != 0 {
		t.Fatal("unexpected reaction payloads or automatic cleanup")
	}
	if len(o.slack.called("conversations.open"))+len(o.slack.called("conversations.join")) != 0 {
		t.Fatal("reacting opened or joined a conversation")
	}
}

func TestAHireCannotCallSlackWhenTheExtensionIsDisabled(t *testing.T) {
	ext := newAgents(t, "")
	o := newOrg(t, ext)
	c := o.Join(&fakeMachine{Name: "laptop"})
	ctx := context.Background()
	var hire hires.Status
	if err := c.Post(ctx, "agents/create", hires.Settings{Name: "ops", Key: "sk-ant-fake"}, &hire); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "hire running", func() bool {
		return slices.ContainsFunc(o.Server.Agents("acme"), func(a pool.Agent) bool { return a.ID == hire.Agent && a.Status != pool.StatusOffline })
	})
	worker := fakeWorkerOf(t, ext)
	release := worker.HoldTurns()
	defer release()
	if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: hire.Agent}, Text: "fixture"}); err != nil {
		t.Fatal(err)
	}
	turn := turnOf(t, worker, "fixture")
	call := pool.Client{Membership: pool.Membership{Server: o.Srv.URL, Org: "acme", Machine: hires.Machine("ops"), Credential: turn.Token}}
	for _, tool := range []string{"react_slack", "message_slack", "read_slack"} {
		if err := call.Post(ctx, "agents/tool", map[string]string{"tool": tool, "turn": turn.ID, "scope": turn.Scope}, nil); err == nil || !strings.Contains(err.Error(), "not given "+tool) {
			t.Fatalf("tool %s with Slack disabled: %v", tool, err)
		}
	}
}
