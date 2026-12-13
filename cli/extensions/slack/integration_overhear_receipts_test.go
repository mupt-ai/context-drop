package slack_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/extensions/slack"
	"contextdrop.dev/context-drop/internal/orgserver"
	"contextdrop.dev/context-drop/internal/persistent"
	"contextdrop.dev/context-drop/internal/pool"
)

// stallingStaff is an org whose persistent agents' worker hangs on the first message that says "stall
// once", until the test calls resume: an agent busy with something while what it overheard waits.
func stallingStaff(t *testing.T, installed bool) (o *staffed, w *fakeWorker, resume func()) {
	t.Helper()
	ext := newAgents(t, "")
	w = fakeWorkerOf(t, ext)
	w.Stall, w.Stalled, w.Resume = true, make(chan struct{}), make(chan struct{})
	o = newStaffed(t, installed, ext)
	var once sync.Once
	resume = func() { once.Do(func() { close(w.Resume) }) }
	t.Cleanup(resume)
	return o, w, resume
}

// busy has a persistent agent start on a message it hangs on, so what it is handed next waits.
func (o *staffed) busy(t *testing.T, w *fakeWorker, agent string) {
	t.Helper()
	if _, err := o.c.Send(context.Background(), pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "stall once"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-w.Stalled:
	case <-time.After(10 * time.Second):
		t.Fatal("the agent never started on the message it hangs on")
	}
}

// notices are what the app or a bot said in Slack about an agent being slow to see a message, or ended.
func (o *staffed) notices() []string {
	var out []string
	for _, n := range []string{"your message", "is busy", "waiting on someone"} {
		out = append(out, o.slack.posted(n)...)
	}
	return out
}

// Through the org's app, a message nobody tagged that the model finds is for the agents given the channel
// is marked: 📨 once, when the first is handed it, however many are, and 👀 beside it when one takes it
// in. 📨 stays, so an agent quicker than the mark leaves no wrong one. What the model finds is not for them, could not weigh,
// or is old gets no mark, nor does Slack sending an event again mark it twice. The channel hears nothing
// of an agent slow to take it in: nobody asked it.
func TestWhatAgentsOverhearThroughTheOrgsAppIsMarkedAndNothingMoreIsSaid(t *testing.T) {
	o, w, resume := stallingStaff(t, true)
	var weighed atomic.Int32
	o.ext.Relevant = func(_ context.Context, _ extensionapi.Listener, text string) (bool, string, error) {
		weighed.Add(1)
		switch {
		case strings.Contains(text, "boom"):
			return false, "", fmt.Errorf("the model is down")
		case !strings.Contains(text, "deploy"):
			return false, "social", nil
		}
		return true, "", nil
	}
	prompt := "You watch deploys."
	ops := o.create(t, o.c, persistent.Settings{Name: "ops", Channels: []string{"C0000DEP"}, Prompt: &prompt})
	o.create(t, o.c, persistent.Settings{Name: "watch", Channels: []string{"C0000DEP"}, Prompt: &prompt})
	slackMode(t, o.c, slack.ModeAuto)
	o.busy(t, w, ops)
	event := func(id, text, ts string) {
		t.Helper()
		o.slackEvent(t, id, map[string]any{"type": "message", "user": "U0000ALX", "text": text, "channel": "C0000DEP", "channel_type": "channel", "ts": ts})
	}
	skipped := []string{slackTS(1), slackTS(2), fmt.Sprintf("%d.000003", time.Now().Add(-time.Hour).Unix())}
	event("E1", "lunch?", skipped[0])                        // not for them
	event("E2", "boom, the deploy", skipped[1])              // the model failed
	event("E3", "the deploy failed an hour ago", skipped[2]) // old
	ts := slackTS(4)
	event("E4", "the deploy is failing", ts)

	// watch takes it in at once; ops is busy.
	waitFor(t, "the message to be marked seen", func() bool { return slices.Contains(o.slack.reactions("add", ts), "eyes") })
	if got := o.slack.reactions("add", ts); !slices.Equal(got, []string{"incoming_envelope", "eyes"}) {
		t.Fatalf("reactions %v, want delivered once for both agents, then seen", got)
	}
	n := weighed.Load()
	event("E4", "the deploy is failing", ts) // Slack sends it again
	time.Sleep(3 * orgserver.ReadSlow())
	if weighed.Load() != n {
		t.Fatalf("an event Slack sent again was weighed again")
	}
	if got := o.slack.reactions("add", ts); len(got) != 2 {
		t.Fatalf("reactions %v after Slack sent it again, want the same two", got)
	}
	if got := o.slack.reactions("remove", ts); len(got) != 0 {
		t.Fatalf("took off %v while ops had yet to take it in", got)
	}
	if got := o.notices(); len(got) != 0 {
		t.Fatalf("told the channel %q about an agent slow on what it overheard, want nothing", got)
	}
	var slow int
	if err := o.Server.Store().DB().QueryRow(`SELECT count(*) FROM receipts WHERE message = ? AND slow = 1`, "C0000DEP/"+ts).Scan(&slow); err != nil || slow != 0 {
		t.Fatalf("%d receipts marked slow (%v), want none: the server has no one to tell", slow, err)
	}
	for _, s := range skipped {
		if got := append(o.slack.reactions("add", s), o.slack.reactions("remove", s)...); len(got) != 0 {
			t.Fatalf("reactions %v on a message no agent was handed, want none", got)
		}
	}
	// Were the app told an agent is slow on it, or ended first, it would have no conversation to say so
	// in, nor a route to drop. Nor does it take 📨 off once every agent is done: 📨 went on after the
	// hand-over, and may land later than this.
	quiet := extensionapi.Watch{Message: "C0000DEP/" + ts}
	o.ext.Receipts(context.Background(), "acme", []extensionapi.Receipt{
		{Watch: quiet, Agent: ops, State: extensionapi.ReceiptSlow, Status: "working", Waiting: 1, Read: 1},
		{Watch: quiet, Agent: ops, State: extensionapi.ReceiptEnded, Waiting: 1, Read: 1},
		{Watch: quiet, Agent: ops, State: extensionapi.ReceiptRead, Waiting: 0, Read: 2},
	})
	if got := o.notices(); len(got) != 0 {
		t.Fatalf("told the channel %q about an agent slow on, or ended before, what it overheard, want nothing", got)
	}
	if got := o.slack.reactions("remove", ts); len(got) != 0 {
		t.Fatalf("took off %v from what an agent overheard, want 📨 left on", got)
	}

	// ops gets to it: seen again, both marks stay, and still nothing is said.
	marked := len(o.slack.reactions("add", ts))
	resume()
	waitFor(t, "ops to take it in", func() bool { return len(o.slack.reactions("add", ts)) == marked+1 })
	time.Sleep(3 * orgserver.ReadSlow())
	if got := o.slack.reactions("add", ts); got[len(got)-1] != "eyes" || slices.Index(got, "incoming_envelope") != 0 || slices.Index(got[1:], "incoming_envelope") >= 0 {
		t.Fatalf("reactions %v, want delivered once and seen", got)
	}
	if got := o.slack.reactions("remove", ts); len(got) != 0 {
		t.Fatalf("took off %v, want both marks left on", got)
	}
	for _, method := range []string{"reactions.add", "reactions.remove"} {
		for _, auth := range o.slack.auths(method) {
			if auth != "Bearer xoxb-secret" {
				t.Fatalf("%s as %s, want the org's app, which heard it", method, auth)
			}
		}
	}
	if got := o.notices(); len(got) != 0 {
		t.Fatalf("told the channel %q, want nothing", got)
	}
}

// A message is marked handed over only when an agent has it queued: one that could be handed to none of
// the agents the model found it for gets no mark and no word.
func TestAnOverheardMessageNoAgentCouldBeHandedIsNotMarked(t *testing.T) {
	o := newStaffed(t, true)
	prompt := "You watch deploys."
	o.create(t, o.c, persistent.Settings{Name: "ops", Channels: []string{"C0000DEP"}, Prompt: &prompt})
	o.create(t, o.c, persistent.Settings{Name: "watch", Channels: []string{"C0000DEP"}, Prompt: &prompt})
	slackMode(t, o.c, slack.ModeAuto)
	// The agent the message names is removed while the model weighs it, so it can't be handed over.
	o.ext.Relevant = func(ctx context.Context, l extensionapi.Listener, text string) (bool, string, error) {
		if strings.Contains(text, "remove "+l.Name) {
			if err := o.c.Post(ctx, "agents/remove", map[string]string{"name": l.Name}, nil); err != nil {
				return false, "", err
			}
		}
		return true, "", nil
	}
	event := func(id, text, ts string) {
		t.Helper()
		o.slackEvent(t, id, map[string]any{"type": "message", "user": "U0000ALX", "text": text, "channel": "C0000DEP", "channel_type": "channel", "ts": ts})
	}
	// One of two is handed it: marked, once.
	one := slackTS(1)
	event("E1", "remove ops, the deploy is failing", one)
	waitFor(t, "watch to take it in", func() bool { return slices.Contains(o.slack.reactions("add", one), "eyes") })
	if got := o.slack.reactions("add", one); !slices.Equal(got, []string{"incoming_envelope", "eyes"}) {
		t.Fatalf("reactions %v, want delivered then seen, for the one agent handed it", got)
	}
	// Neither is: nothing.
	none := slackTS(2)
	event("E2", "remove watch, the deploy is failing", none)
	waitFor(t, "watch to be removed", func() bool {
		return !slices.ContainsFunc(o.Server.Agents("acme"), func(a pool.Agent) bool { return a.Machine == persistent.Machine("watch") })
	})
	time.Sleep(3 * orgserver.ReadSlow())
	if got := append(o.slack.reactions("add", none), o.slack.reactions("remove", none)...); len(got) != 0 {
		t.Fatalf("reactions %v on a message no agent could be handed, want none", got)
	}
	if got := o.notices(); len(got) != 0 {
		t.Fatalf("told the channel %q, want nothing", got)
	}
	if got := o.slack.posted("Not delivered"); len(got) != 0 {
		t.Fatalf("told the channel %q, want nothing", got)
	}
}

// What an agent's own bot overhears is marked by the bot: 📨 when its agent has it, 👀 beside it when the
// agent takes it in. An agent busy with something leaves 📨 alone, and the bot
// says nothing of it, nor of the agent ending before it saw the message.
func TestWhatAnAgentsOwnBotOverhearsIsMarkedByTheBotAndNothingMoreIsSaid(t *testing.T) {
	o, w, _ := stallingStaff(t, false)
	o.ext.Relevant = func(_ context.Context, _ extensionapi.Listener, text string) (bool, string, error) {
		return strings.Contains(text, "deploy"), "", nil
	}
	prompt := "You watch deploys."
	ops := o.create(t, o.c, persistent.Settings{Name: "ops", Prompt: &prompt})
	app := o.ownBot(t, "ops")
	hear := func(id, text, ts string) {
		t.Helper()
		o.botEvent(t, app, "own-signing", id, map[string]any{"type": "message", "user": "U0000ALX", "text": text, "channel": "C0000DEP", "channel_type": "channel", "ts": ts})
	}
	skipped := slackTS(1)
	hear("E1", "lunch?", skipped)
	first := slackTS(2)
	hear("E2", "the deploy is failing", first)
	waitFor(t, "seen", func() bool { return slices.Contains(o.slack.reactions("add", first), "eyes") })
	time.Sleep(3 * orgserver.ReadSlow())
	if add, remove := o.slack.reactions("add", first), o.slack.reactions("remove", first); !slices.Equal(add, []string{"incoming_envelope", "eyes"}) || len(remove) != 0 {
		t.Fatalf("added %v and took off %v, want seen beside delivered", add, remove)
	}
	if got := o.slack.reactions("add", skipped); len(got) != 0 {
		t.Fatalf("reactions %v on a message not for it, want none", got)
	}

	// Busy, it leaves the next one waiting: delivered, and no word of it.
	o.busy(t, w, ops)
	next := slackTS(3)
	hear("E3", "the deploy is failing again", next)
	waitFor(t, "the next to be marked delivered", func() bool { return len(o.slack.reactions("add", next)) == 1 })
	time.Sleep(3 * orgserver.ReadSlow())
	if got := o.slack.reactions("add", next); got[0] != "incoming_envelope" || len(got) != 1 {
		t.Fatalf("reactions %v while the agent is busy, want delivered alone", got)
	}
	posts := len(o.posts()) // its answer to the first
	if got := o.notices(); len(got) != 0 {
		t.Fatalf("the bot said %q about a busy agent, want nothing", got)
	}

	// It ends before it gets to it: still nothing said.
	if err := o.c.Post(context.Background(), "agents/remove", map[string]string{"name": "ops"}, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the agent to be gone", func() bool {
		return !slices.ContainsFunc(o.Server.Agents("acme"), func(a pool.Agent) bool { return a.ID == ops })
	})
	time.Sleep(3 * orgserver.ReadSlow())
	if len(o.posts()) != posts {
		t.Fatalf("the bot posted %v after its agent ended, want nothing", o.posts()[posts:])
	}
	if got := o.slack.reactions("add", next); len(got) != 1 {
		t.Fatalf("reactions %v for an agent that ended unseen, want delivered alone", got)
	}
	for _, method := range []string{"reactions.add", "reactions.remove"} {
		for _, auth := range o.slack.auths(method) {
			if auth != "Bearer xoxb-own" {
				t.Fatalf("%s as %s, want the bot, which heard it", method, auth)
			}
		}
	}
}
