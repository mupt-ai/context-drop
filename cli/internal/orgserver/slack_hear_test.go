package orgserver

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/extensions/slack"
	"contextdrop.dev/context-drop/internal/persistent"
	"contextdrop.dev/context-drop/internal/pool"
)

// heard returns what the laptop's agent was handed that holds text.
func (f *fakeMachine) heard(agent, text string) []pool.LocalSend {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []pool.LocalSend
	for _, s := range f.sent {
		if s.ID == agent && strings.Contains(s.Text, text) {
			out = append(out, s)
		}
	}
	return out
}

// Agents in a thread hear each other there, as they hear the people in it, until three of their messages
// in a row have gone by with no person speaking. Every reply in the thread reaches every agent in it, and
// one meant for someone else says so.
func TestAgentsInAThreadHearEachOtherUntilAPersonHasToSpeak(t *testing.T) {
	o, _, laptop, c := slackOrg(t)
	ctx := context.Background()
	laptop.mu.Lock()
	laptop.agents = append(laptop.agents, agent("laptop", "cc-00000002", "/work/app", "main", "", "2026-11-17T10:00:00Z"))
	laptop.mu.Unlock()
	waitFor(t, "the second agent", func() bool { return len(o.server.agents("acme")) == 2 })
	out, err := c.Send(ctx, pool.SendRequest{Slack: "#deploys", Text: "May I ship v2?", Agent: "cc-00000001"})
	if err != nil {
		t.Fatal(err)
	}
	thread := out.Results[0].ID
	post := func(agent, text string) {
		t.Helper()
		if _, err := c.Send(ctx, pool.SendRequest{Slack: thread, Text: text, Agent: agent}); err != nil {
			t.Fatal(err)
		}
	}
	other := map[string]string{"cc-00000001": "cc-00000002", "cc-00000002": "cc-00000001"}
	// Three agents' messages in a row each reach the other agent, with where to answer.
	for i, agent := range []string{"cc-00000002", "cc-00000001", "cc-00000002"} {
		text := "relay " + string(rune('1'+i))
		post(agent, text)
		waitFor(t, "the other agent to hear "+text, func() bool { return len(laptop.heard(other[agent], text)) == 1 })
		if got := laptop.heard(other[agent], text)[0].Text; !strings.Contains(got, "from agent") || !strings.Contains(got, "cdrop reply "+thread) {
			t.Fatalf("%s was handed %q, want who said it and how to answer in the thread", other[agent], got)
		}
	}
	// The fourth is not handed on: agents answering each other stop until a person speaks.
	post("cc-00000001", "relay 4")
	time.Sleep(300 * time.Millisecond)
	if got := laptop.heard("cc-00000002", "relay 4"); len(got) != 0 {
		t.Fatalf("the fourth agent message in a row was handed on: %v", got)
	}

	// A person speaks, to someone else: both agents hear it, told it is not for them.
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "<@U0000BOB> can you approve?", "channel": "C0000DEP",
		"channel_type": "channel", "ts": "1700000050.000000", "thread_ts": strings.TrimPrefix(thread, "slack:C0000DEP/")})
	for _, agent := range []string{"cc-00000001", "cc-00000002"} {
		waitFor(t, agent+" to hear the person", func() bool { return len(laptop.heard(agent, "can you approve?")) == 1 })
		if got := laptop.heard(agent, "can you approve?")[0].Text; !strings.Contains(got, "not to you") {
			t.Fatalf("%s was handed %q, want it told the reply is for someone else", agent, got)
		}
	}
	// And the agents hear each other again.
	post("cc-00000002", "relay 5")
	waitFor(t, "the agents to hear each other again", func() bool { return len(laptop.heard("cc-00000001", "relay 5")) == 1 })
}

// In auto mode a copy of each agent in a thread answers a person's question there, and each agent hears
// what the other's copy answered, as it hears anything an agent posts in the thread.
func TestAgentsInAThreadHearTheAnswersTheirCopiesGave(t *testing.T) {
	o, _, laptop, c, ext := slackOrgExt(t)
	ctx := context.Background()
	laptop.mu.Lock()
	laptop.agents = append(laptop.agents, agent("laptop", "cc-00000002", "/work/app", "main", "", "2026-11-17T10:00:00Z"))
	laptop.mu.Unlock()
	waitFor(t, "the second agent", func() bool { return len(o.server.agents("acme")) == 2 })
	out, err := c.Send(ctx, pool.SendRequest{Slack: "#deploys", Text: "May I ship v2?", Agent: "cc-00000001"})
	if err != nil {
		t.Fatal(err)
	}
	thread := out.Results[0].ID
	if _, err := c.Send(ctx, pool.SendRequest{Slack: thread, Text: "I'm on it too", Agent: "cc-00000002"}); err != nil {
		t.Fatal(err)
	}
	ext.Classify = func(context.Context, string) (bool, error) { return true, nil }
	slackMode(t, c, slack.ModeAuto)
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "which region?", "channel": "C0000DEP", "channel_type": "channel",
		"ts": "1700000060.000000", "thread_ts": strings.TrimPrefix(thread, "slack:C0000DEP/")})
	other := map[string]string{"cc-00000001": "cc-00000002", "cc-00000002": "cc-00000001"}
	for agent, them := range other {
		waitFor(t, agent+" to hear the other's copy", func() bool { return len(laptop.heard(agent, "a copy of "+them+" says: ")) == 1 })
		if got := laptop.heard(agent, "a copy of "+them+" says: ")[0].Text; !strings.Contains(got, `answered a person's question in the thread, "which region?"`) {
			t.Fatalf("%s was handed %q, want it told a copy answered the person's question", agent, got)
		}
	}
	// The copies answered the person; they are not agents talking to each other, so the agents still have
	// their three messages in a row.
	for i, agent := range []string{"cc-00000001", "cc-00000002", "cc-00000001"} {
		text := "after " + string(rune('1'+i))
		if _, err := c.Send(ctx, pool.SendRequest{Slack: thread, Text: text, Agent: agent}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the other agent to hear "+text, func() bool { return len(laptop.heard(other[agent], text)) == 1 })
	}
}

// A persistent agent overhears what nobody addressed to anyone only in auto mode, only in the channels it
// was given, and only what the model finds is its business by its prompt. It answers in a thread under it.
func TestAPersistentAgentOverhearsOnlyItsBusinessInItsChannels(t *testing.T) {
	o := staffedOrg(t)
	var mu sync.Mutex
	var weighed []string
	o.ext.Relevant = func(_ context.Context, l extensions.Listener, text string) (bool, error) {
		mu.Lock()
		weighed = append(weighed, l.Name+": "+l.Prompt)
		mu.Unlock()
		return strings.Contains(text, "deploy"), nil
	}
	prompt := "You watch deploys."
	o.create(t, o.c, persistent.Settings{Name: "ops", Channels: []string{"C0000DEP"}, Prompt: &prompt})
	event := func(id, channel, text, ts string) {
		t.Helper()
		o.slackEvent(t, id, map[string]any{"type": "message", "user": "U0000ALX", "text": text, "channel": channel, "channel_type": "channel", "ts": ts})
	}
	// In send mode, a channel is only read.
	event("E1", "C0000DEP", "the deploy is failing", "1700000040.000000")
	time.Sleep(300 * time.Millisecond)
	if len(o.posts()) != 0 {
		t.Fatalf("it answered %v in send mode", o.posts())
	}

	slackMode(t, o.c, slack.ModeAuto)
	event("E2", "C0000DEP", "lunch?", "1700000041.000000")                            // not its business
	event("E3", "C0000OTH", "the deploy is failing", "1700000042.000000")             // not its channel
	event("E4", "C0000DEP", "<@U0000BOB> the deploy is failing", "1700000043.000000") // said to someone
	event("E5", "C0000DEP", "the deploy is failing again", "1700000044.000000")
	waitFor(t, "the answer to what it overheard", func() bool { return len(o.posts()) == 1 })
	time.Sleep(300 * time.Millisecond)
	posts := o.posts()
	if len(posts) != 1 || posts[0]["channel"] != "C0000DEP" || posts[0]["thread_ts"] != "1700000044.000000" || posts[0]["text"] != "you said: the deploy is failing again" {
		t.Fatalf("it posted %v, want one answer, in a thread under the message its business", posts)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(weighed, "ops: You watch deploys.") {
		t.Fatalf("the model weighed %q, want the message against the agent's prompt", weighed)
	}
}
