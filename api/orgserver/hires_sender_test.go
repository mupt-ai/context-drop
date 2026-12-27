package orgserver

import (
	"context"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/hires"
)

func TestSenderPlans(t *testing.T) {
	ext := newAgents(t, "")
	ext.SenderPlans = true
	ext.Key = "sk-ant-right"
	w := fakeWorkerOf(t, ext)
	s := newFakeSubs()
	w.subs = s
	l := newLab(t, ext)
	in := hires.Settings{Name: "team", People: hires.PeopleOwner, SenderPlan: true}
	var made consoleAgent
	if code := l.bob.call("POST", "agents?org=lab", true, in, nil); code != 403 {
		t.Fatal(code)
	}
	if code := l.ada.call("POST", "agents?org=lab", true, in, &made); code != 201 {
		t.Fatal(code)
	}
	if !made.SenderPlan || made.Front || made.Provider != "" || made.KeyFrom != "" {
		t.Fatal("fixed payer or app set")
	}
	if code := l.ada.call("PUT", "agents/team?org=lab", true, hires.Settings{Name: "team", Key: "sk-ant-right"}, nil); code != 400 {
		t.Fatalf("switched modes: %d", code)
	}
	const grok = "xai/grok-demo"
	send := func(b *browser, text, consent string, want int) {
		t.Helper()
		plan, model := subChatGPT, subAstra
		if b == l.bob {
			plan, model = "xai_grok", grok
		}
		if text == "unsupported" {
			model = subAstra
		}
		if text == "borrow owner's" {
			plan, model = subChatGPT, subAstra
		}
		if code := b.call("POST", "agents/team/messages?org=lab", true, map[string]string{"text": text, "provider": plan, "model": model, "use_plan": consent, "requester": "Ada"}, nil); code != want {
			t.Fatalf("%s: got %d want %d", text, code, want)
		}
	}
	signIn(t, l.ada, s)
	send(l.ada, "without consent", "", 400)
	send(l.bob, "borrow owner's", made.Agent, 400)
	s.set(func(s *fakeSubs) { s.serves = []string{grok} })
	signInTo(t, l.bob, s, "xai_grok")
	s.set(func(s *fakeSubs) { s.serves = nil })
	send(l.bob, "unsupported", made.Agent, 400)
	send(l.bob, "borrow owner's", made.Agent, 400)
	send(l.bob, "wrong target", "other", 400)
	w.stall, w.stalled, w.resume = true, make(chan struct{}), make(chan struct{})
	defer func() {
		if w.resume != nil {
			select {
			case <-w.resume:
			default:
				close(w.resume)
			}
		}
	}()
	send(l.ada, "stall once", made.Agent, 202)
	<-w.stalled
	if w.given()[0].SteerUntil != 0 {
		t.Fatal("sender-paid turn was opened to steering")
	}
	if m, key := givenKey(t, w, 0); m.Model != subAstra || key != "at-1" {
		t.Fatal("not Ada's plan")
	}
	send(l.bob, "second", made.Agent, 202)
	send(l.ada, "third", made.Agent, 202)
	if code := l.ada.call("DELETE", "agent-credentials/mine/"+subChatGPT+"?org=lab", true, nil, nil); code != 200 {
		t.Fatal(code)
	}
	signIn(t, l.ada, s)
	close(w.resume)
	if m, key := givenKey(t, w, 1); m.Model != grok || key != "at-2" {
		t.Fatal("not Bob's plan")
	}
	waitFor(t, "stale queued grant refused and unresolved active input parked", func() bool {
		a := consoleAgents(t, l.ada)["team"]
		return a.Waiting == 1 && strings.Contains(a.Failed, "conversation is paused")
	})
	if len(w.given()) != 2 {
		t.Fatal("queued message used later sign-in")
	}
	w.down.Store(1) // retry must resolve the same person again
	send(l.ada, "new consent", made.Agent, 202)
	if m, key := givenKey(t, w, 2); m.Model != subAstra || key != "at-3" {
		t.Fatal("not new sign-in")
	}
	if err := (host{s: l.server}).Deliver(extensionapi.WithRequester(context.Background(), "claimed"), "lab", made.Agent, "follow-up", "Ada"); err == nil {
		t.Fatal("forwarded requester accepted")
	}
	waitFor(t, "retry settled", func() bool { return consoleAgents(t, l.ada)["team"].Waiting == 1 })
	// The worker might have accepted a previous request without confirming completion.
	changeAgentsState(t, l, func(st map[string]any) {
		st["agents"].(map[string]any)["team"].(map[string]any)["unsettled"] = "previous-job"
	})
	send(l.bob, "do not resume someone else's work", made.Agent, 202)
	waitFor(t, "ambiguous resume blocked", func() bool {
		a := consoleAgents(t, l.ada)["team"]
		return a.Waiting == 1 && strings.Contains(a.Failed, "conversation is paused")
	})
	if len(w.given()) != 3 {
		t.Fatal("unsettled work charged to another message")
	}
	// A confirmed answer survives losing the final queue write.
	changeAgentsState(t, l, func(st map[string]any) {
		st["agents"].(map[string]any)["team"].(map[string]any)["unsettled"] = "already-done"
	})
	send(l.bob, "after recovery", made.Agent, 202)
	if m, key := givenKey(t, w, 3); m.Model != grok || key != "at-2" {
		t.Fatal("wrong payer after recovery")
	}
	for _, turn := range w.given() {
		if turn.Computer == nil || turn.Computer.Key != ext.E2BKey || strings.Contains(turn.Text, "at-") || turn.Agent != w.given()[0].Agent {
			t.Fatal("secret in prompt or wrong worker")
		}
	}
}

func TestSenderPlanRequiresOptIn(t *testing.T) {
	ext := newAgents(t, "")
	l := newLab(t, ext)
	if code := l.ada.call("POST", "agents?org=lab", true, hires.Settings{Name: "team", SenderPlan: true}, nil); code != 400 {
		t.Fatal(code)
	}
}

func TestSenderLosesMembershipWhileQueued(t *testing.T) {
	ext := newAgents(t, "")
	ext.SenderPlans = true
	w := fakeWorkerOf(t, ext)
	w.subs = newFakeSubs()
	w.stall, w.stalled, w.resume = true, make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-w.resume:
		default:
			close(w.resume)
		}
	}()
	l := newLab(t, ext)
	var team consoleAgent
	if code := l.ada.call("POST", "agents?org=lab", true, hires.Settings{Name: "team", SenderPlan: true}, &team); code != 201 {
		t.Fatal(code)
	}
	for _, b := range []*browser{l.ada, l.bob} {
		signIn(t, b, w.subs)
		text := "after"
		if b == l.ada {
			text = "stall once"
		}
		if code := b.call("POST", "agents/team/messages?org=lab", true, map[string]string{"text": text, "provider": subChatGPT, "model": subAstra, "use_plan": team.Agent}, nil); code != 202 {
			t.Fatal(code)
		}
		if b == l.ada {
			<-w.stalled
		}
	}
	if _, err := l.server.store.db.Exec(`DELETE FROM org_members WHERE org='lab' AND user_id IN (SELECT id FROM users WHERE name='Bob')`); err != nil {
		t.Fatal(err)
	}
	close(w.resume)
	waitFor(t, "former member refused", func() bool {
		a := consoleAgents(t, l.ada)["team"]
		return a.Waiting == 0 && strings.Contains(a.Failed, "org membership changed")
	})
	if len(w.given()) != 1 {
		t.Fatal("charged former member")
	}
}
