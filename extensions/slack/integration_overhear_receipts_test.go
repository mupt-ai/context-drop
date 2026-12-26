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

	"contextdrop.dev/context-drop/api/orgserver"
	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/extensions/slack"
	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
)

// stallingStaff is an org whose hires' worker hangs on the first message that says "stall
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

// busy has a hire start on a message it hangs on, so what it is handed next waits.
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

// Overhearing delivers to both hires without acknowledgments, even when one is busy.
func TestWhatHiresOverhearThroughTheOrgsAppGetsNoReaction(t *testing.T) {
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
	ops := o.create(t, o.c, hires.Settings{Name: "ops", Channels: []string{"C0000DEP"}, Prompt: &prompt})
	o.create(t, o.c, hires.Settings{Name: "watch", Channels: []string{"C0000DEP"}, Prompt: &prompt})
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

	turnOf(t, w, "ts: "+ts) // watch gets it while ops is busy
	n := weighed.Load()
	event("E4", "the deploy is failing", ts) // Slack sends it again
	time.Sleep(3 * orgserver.ReadSlow())
	if weighed.Load() != n {
		t.Fatalf("an event Slack sent again was weighed again")
	}
	if got := o.slack.reactions("add", ts); len(got) != 0 {
		t.Fatalf("reactions %v after Slack sent it again, want none", got)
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
	// in, nor a route to drop. It never reacts to a hire receipt.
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
		t.Fatalf("took off %v from what an agent overheard, want none", got)
	}

	resume()
	waitFor(t, "both hires to receive the message", func() bool {
		n := 0
		for _, turn := range w.Given() {
			if strings.Contains(turn.Text, "ts: "+ts) {
				n++
			}
		}
		return n == 2
	})
	time.Sleep(3 * orgserver.ReadSlow())
	noReactions(t, o, ts)

	if got := o.notices(); len(got) != 0 {
		t.Fatalf("told the channel %q, want nothing", got)
	}
}

// A message is marked handed over only when an agent has it queued: one that could be handed to none of
// the agents the model found it for gets no mark and no word.
func TestAnOverheardMessageNoAgentCouldBeHandedIsNotMarked(t *testing.T) {
	ext := newAgents(t, "")
	o := newStaffed(t, true, ext)
	w := fakeWorkerOf(t, ext)
	prompt := "You watch deploys."
	o.create(t, o.c, hires.Settings{Name: "ops", Channels: []string{"C0000DEP"}, Prompt: &prompt})
	o.create(t, o.c, hires.Settings{Name: "watch", Channels: []string{"C0000DEP"}, Prompt: &prompt})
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
	// One of two is handed it, with no reaction.
	one := slackTS(1)
	event("E1", "remove ops, the deploy is failing", one)
	turnOf(t, w, "ts: "+one)
	noReactions(t, o, one)
	// Neither is: nothing.
	none := slackTS(2)
	event("E2", "remove watch, the deploy is failing", none)
	waitFor(t, "watch to be removed", func() bool {
		return !slices.ContainsFunc(o.Server.Agents("acme"), func(a pool.Agent) bool { return a.Machine == hires.Machine("watch") })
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

// A hire's own bot does not acknowledge overheard messages, including one left queued.
func TestWhatAHiresOwnBotOverhearsGetsNoReaction(t *testing.T) {
	o, w, _ := stallingStaff(t, false)
	o.ext.Relevant = func(_ context.Context, _ extensionapi.Listener, text string) (bool, string, error) {
		return strings.Contains(text, "deploy"), "", nil
	}
	prompt := "You watch deploys."
	ops := o.create(t, o.c, hires.Settings{Name: "ops", Prompt: &prompt})
	app := o.ownBot(t, "ops")
	hear := func(id, text, ts string) {
		t.Helper()
		o.botEvent(t, app, "own-signing", id, map[string]any{"type": "message", "user": "U0000ALX", "text": text, "channel": "C0000DEP", "channel_type": "channel", "ts": ts})
	}
	skipped := slackTS(1)
	hear("E1", "lunch?", skipped)
	first := slackTS(2)
	hear("E2", "the deploy is failing", first)
	turnOf(t, w, "ts: "+first)
	noReactions(t, o, first, skipped)

	o.busy(t, w, ops)
	next := slackTS(3)
	hear("E3", "the deploy is failing again", next)
	waitFor(t, "queued receipt", func() bool {
		var n int
		return o.Server.Store().DB().QueryRow(`SELECT count(*) FROM receipts WHERE message LIKE ? AND state = ''`, "%/"+next+"/%").Scan(&n) == nil && n == 1
	})
	time.Sleep(3 * orgserver.ReadSlow())
	noReactions(t, o, next)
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
	noReactions(t, o, next)
}

func noReactions(t *testing.T, o *staffed, timestamps ...string) {
	t.Helper()
	for _, ts := range timestamps {
		if add, remove := o.slack.reactions("add", ts), o.slack.reactions("remove", ts); len(add)+len(remove) != 0 {
			t.Fatalf("automatic reactions to %s: added %v, removed %v", ts, add, remove)
		}
	}
}
