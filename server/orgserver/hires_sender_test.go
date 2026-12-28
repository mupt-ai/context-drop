package orgserver

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/requiretest"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/server/hires"
)

func TestSenderPlans(t *testing.T) {
	ext, w := steeringAgents(t)
	ext.SenderPlans = true
	ext.Key = "sk-ant-right"
	s := newFakeSubs()
	w.subs = s
	l := newLab(t, ext)
	in := hireapi.Settings{Name: "team", People: hireapi.PeopleOwner, SenderPlan: true}
	requiretest.Equal(t, l.bob.call("POST", "agents?org=lab", true, in, nil), 403)
	made := makeHire(t, l.ada, in)
	requiretest.That(t, made.SenderPlan && !made.Front && made.Provider == "" && made.KeyFrom == "", "fixed payer or app set")
	requiretest.Equal(t, l.ada.call("PUT", "agents/team?org=lab", true, hireapi.Settings{Name: "team", Key: "sk-ant-right"}, nil), 400)
	const grokPlan, grok = "xai_grok", "xai/grok-demo"
	sendOn := func(b *browser, plan, model, text, consent string, want int) {
		t.Helper()
		if code := b.call("POST", "agents/team/messages?org=lab", true, map[string]string{"text": text, "provider": plan, "model": model, "use_plan": consent, "requester": "Ada"}, nil); code != want {
			t.Fatalf("%s: got %d want %d", text, code, want)
		}
	}
	ada := func(text string) { t.Helper(); sendOn(l.ada, subChatGPT, subAstra, text, made.Agent, 202) }
	bob := func(text string) { t.Helper(); sendOn(l.bob, grokPlan, grok, text, made.Agent, 202) }
	// paid checks the plan the worker was given for its n'th message.
	paid := func(n int, model, key string) {
		t.Helper()
		m, got := givenKey(t, w, n)
		requiretest.That(t, m.Model == model && got == key, "message %d was on %s with %s, want %s with %s", n+1, m.Model, got, model, key)
	}
	paused := func() {
		t.Helper()
		waitFor(t, "the conversation to be paused", func() bool {
			a := consoleAgents(t, l.ada)["team"]
			return a.Waiting == 1 && strings.Contains(a.Failed, "conversation is paused")
		})
	}
	unsettled := func(turn string) {
		t.Helper()
		changeAgentsState(t, l, func(st map[string]any) {
			st["agents"].(map[string]any)["team"].(map[string]any)["unsettled"] = turn
		})
	}

	signIn(t, l.ada, s)
	sendOn(l.ada, subChatGPT, subAstra, "without consent", "", 400)
	sendOn(l.bob, subChatGPT, subAstra, "borrow owner's", made.Agent, 400)
	s.set(func(s *fakeSubs) { s.serves = []string{grok} })
	signInTo(t, l.bob, s, grokPlan)
	s.set(func(s *fakeSubs) { s.serves = nil })
	sendOn(l.bob, grokPlan, subAstra, "unsupported", made.Agent, 400)
	sendOn(l.bob, subChatGPT, subAstra, "borrow owner's", made.Agent, 400)
	sendOn(l.bob, grokPlan, grok, "wrong target", "other", 400)

	stalledOn(t, w, func() { ada("stall once") })
	paid(0, subAstra, "at-1")
	bob("second")
	ada("third")
	tookNoSteer(t, w)
	requiretest.Equal(t, l.ada.call("DELETE", "agent-credentials/mine/"+subChatGPT+"?org=lab", true, nil, nil), 200)
	signIn(t, l.ada, s)
	close(w.Resume)
	paid(1, grok, "at-2")
	paused() // Ada's queued grant is stale, and her active input unresolved
	requiretest.Equal(t, len(w.Given()), 2)
	w.Down.Store(1) // retry must resolve the same person again
	ada("new consent")
	paid(2, subAstra, "at-3")
	if err := (host{s: l.server}).Deliver(sdk.WithRequester(context.Background(), "claimed"), "lab", made.Agent, "follow-up", "Ada"); err == nil {
		t.Fatal("forwarded requester accepted")
	}
	waitFor(t, "retry settled", func() bool { return consoleAgents(t, l.ada)["team"].Waiting == 1 })
	// The worker might have accepted a previous request without confirming completion.
	unsettled("previous-job")
	bob("do not resume someone else's work")
	paused()
	requiretest.Equal(t, len(w.Given()), 3)
	// A confirmed answer survives losing the final queue write.
	unsettled("already-done")
	bob("after recovery")
	paid(3, grok, "at-2")
	for _, turn := range w.Given() {
		requiretest.That(t, turn.Computer != nil && turn.Computer.Key == ext.E2BKey && !strings.Contains(turn.Text, "at-") && turn.Agent == w.Given()[0].Agent, "secret in prompt or wrong worker")
	}
}

// Disconnecting a plan stops the message it is paying for: its tools are refused, and the worker is cut off, since the
// hire's computer is reached without the server.
func TestDisconnectingAPlanStopsItsMessageInProgress(t *testing.T) {
	l, w, team := senderPlanLab(t)
	l.server.Extensions[0].(*hires.Ext).TurnTimeout = time.Hour // only disconnecting ends the stalled message
	signIn(t, l.ada, w.subs)
	stalledOn(t, w, func() { paidSend(t, l.ada, team, "stall once") })
	turn := w.Given()[0]
	tool := app{t, l.srv.URL, turn.Token}
	call := map[string]any{"tool": "members", "turn": turn.ID, "scope": turn.Scope}
	requiretest.Equal(t, tool.call("POST", "/v1/lab/agents/tool", call, nil), http.StatusOK)
	requiretest.Equal(t, l.ada.call("DELETE", "agent-credentials/mine/"+subChatGPT+"?org=lab", true, nil, nil), http.StatusOK)
	requiretest.Equal(t, tool.call("POST", "/v1/lab/agents/tool", call, nil), http.StatusForbidden)
	waitFor(t, "the message to be given up", func() bool { return strings.Contains(consoleAgents(t, l.ada)["team"].Failed, "conversation is paused") })
	requiretest.Equal(t, len(w.Given()), 1)
}

func TestSenderPlanRequiresOptIn(t *testing.T) {
	l := newLab(t, newAgents(t, ""))
	requiretest.Equal(t, l.ada.call("POST", "agents?org=lab", true, hireapi.Settings{Name: "team", SenderPlan: true}, nil), 400)
}

func TestSenderLosesMembershipWhileQueued(t *testing.T) {
	l, w, team := senderPlanLab(t)
	signIn(t, l.ada, w.subs)
	stalledOn(t, w, func() { paidSend(t, l.ada, team, "stall once") })
	signIn(t, l.bob, w.subs)
	paidSend(t, l.bob, team, "after")
	if _, err := l.server.store.db.Exec(`DELETE FROM org_members WHERE org='lab' AND user_id IN (SELECT id FROM users WHERE name='Bob')`); err != nil {
		t.Fatal(err)
	}
	close(w.Resume)
	waitFor(t, "former member refused", func() bool {
		a := consoleAgents(t, l.ada)["team"]
		return a.Waiting == 0 && strings.Contains(a.Failed, "org membership changed")
	})
	requiretest.Equal(t, len(w.Given()), 1)
}
