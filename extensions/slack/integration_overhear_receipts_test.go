package slack_test

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/core/requiretest"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/extensions/slack"
	"contextdrop.dev/context-drop/server/orgserver"
)

func assertSilentOverhear(t *testing.T, o *staffed, timestamps ...string) {
	t.Helper()
	for _, ts := range timestamps {
		if add, rem := o.slack.reactions("add", ts), o.slack.reactions("remove", ts); len(add)+len(rem) != 0 {
			t.Fatalf("reactions on %s: add=%v remove=%v", ts, add, rem)
		}
	}
	for _, notice := range []string{"your message", "is busy", "waiting on someone", "Not delivered"} {
		requiretest.Equal(t, len(o.slack.posted(notice)), 0)
	}
}

func TestOverheardMessagesGetNoAutomaticReactionsOrNotices(t *testing.T) {
	t.Run("org_app", func(t *testing.T) {
		o, w, resume := stallingStaff(t, true)
		var weighed atomic.Int32
		o.ext.Relevant = func(ctx context.Context, l sdk.Listener, text string) (bool, string, error) {
			weighed.Add(1)
			if strings.Contains(text, "remove "+l.Name) {
				return true, "", o.c.Post(ctx, "agents/remove", map[string]string{"name": l.Name}, nil)
			}
			return strings.Contains(text, "deploy"), "social", nil
		}
		prompt := "You watch deploys."
		ops := o.create(t, o.c, hireapi.Settings{Name: "ops", Channels: []string{"C0000DEP"}, Prompt: &prompt})
		o.create(t, o.c, hireapi.Settings{Name: "watch", Channels: []string{"C0000DEP"}, Prompt: &prompt})
		slackMode(t, o.c, slack.ModeAuto)
		o.busy(t, w, ops)

		ts := slackTS(1)
		o.slackEvent(t, "E1", msgEvent("U0000ALX", "C0000DEP", "the deploy is failing", ts))
		turnOf(t, w, "ts: "+ts) // watch receives it while ops is busy
		n := weighed.Load()
		o.slackEvent(t, "E1", msgEvent("U0000ALX", "C0000DEP", "the deploy is failing", ts)) // duplicate event
		time.Sleep(3 * orgserver.ReadSlow())
		requiretest.Equal(t, weighed.Load(), n)
		var slow int
		if err := o.Server.Store().DB().QueryRow(`SELECT count(*) FROM message_receipts WHERE ext_message = ? AND slow = 1`, "C0000DEP/"+ts).Scan(&slow); err != nil || slow != 0 {
			t.Fatalf("%d receipts marked slow (%v)", slow, err)
		}
		quiet := sdk.Watch{Message: "C0000DEP/" + ts}
		o.ext.Receipts(t.Context(), "acme", []sdk.Receipt{
			{Watch: quiet, Agent: ops, State: sdk.ReceiptSlow, Status: "working", Waiting: 1, Read: 1},
			{Watch: quiet, Agent: ops, State: sdk.ReceiptEnded, Waiting: 1, Read: 1},
			{Watch: quiet, Agent: ops, State: sdk.ReceiptRead, Waiting: 0, Read: 2},
		})
		assertSilentOverhear(t, o, ts)

		resume()
		waitFor(t, "both hires received", func() bool {
			count := 0
			for _, turn := range w.Given() {
				if strings.Contains(turn.Text, "ts: "+ts) {
					count++
				}
			}
			return count == 2
		})
		one, none := slackTS(2), slackTS(3)
		o.slackEvent(t, "E2", msgEvent("U0000ALX", "C0000DEP", "remove ops, the deploy is failing", one))
		turnOf(t, w, "ts: "+one)
		o.slackEvent(t, "E3", msgEvent("U0000ALX", "C0000DEP", "remove watch, the deploy is failing", none))
		waitFor(t, "watch removed", func() bool {
			return !slices.ContainsFunc(o.Server.Agents("acme"), func(a pool.Agent) bool { return a.Machine == hireapi.Machine("watch") })
		})
		time.Sleep(3 * orgserver.ReadSlow())
		assertSilentOverhear(t, o, ts, one, none)
	})

	t.Run("own_bot", func(t *testing.T) {
		o, w, _ := stallingStaff(t, false)
		o.ext.Relevant = func(context.Context, sdk.Listener, string) (bool, string, error) { return true, "", nil }
		prompt := "You watch deploys."
		ops := o.create(t, o.c, hireapi.Settings{Name: "ops", Prompt: &prompt})
		app := o.ownBot(t, "ops")
		o.busy(t, w, ops)

		queued := slackTS(1)
		o.botEvent(t, app, "own-signing", "E1", msgEvent("U0000ALX", "C0000DEP", "the deploy is failing", queued))
		waitFor(t, "queued receipt", func() bool {
			var n int
			return o.Server.Store().DB().QueryRow(`SELECT count(*) FROM message_receipts WHERE ext_message LIKE ? AND state = ''`, "%/"+queued+"/%").Scan(&n) == nil && n == 1
		})
		time.Sleep(3 * orgserver.ReadSlow())
		assertSilentOverhear(t, o, queued)

		o.post(t, "agents/remove", map[string]string{"name": "ops"}, nil)
		waitFor(t, "ops removed", func() bool {
			return !slices.ContainsFunc(o.Server.Agents("acme"), func(a pool.Agent) bool { return a.ID == ops })
		})
		time.Sleep(3 * orgserver.ReadSlow())
		requiretest.Equal(t, len(o.posts()), 0)
		assertSilentOverhear(t, o, queued)
	})
}
