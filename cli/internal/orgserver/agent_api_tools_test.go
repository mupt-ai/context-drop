package orgserver

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/persistent"
	"contextdrop.dev/context-drop/internal/pool"
)

func makeToolsKey(t *testing.T, c pool.Client, agent, label string) persistent.KeyInfo {
	t.Helper()
	var k persistent.KeyInfo
	if err := c.Post(context.Background(), "agents/keys/create", map[string]any{"name": agent, "label": label, "tools": true}, &k); err != nil {
		t.Fatal(err)
	}
	if !k.Tools || k.ToolsBy == "" || !strings.HasPrefix(k.Key, "cdak_"+k.ID+"_") {
		t.Fatalf("made a key with tools: %+v", k)
	}
	return k
}

func keyTools(c pool.Client, agent, key string, on bool) error {
	return c.Post(context.Background(), "agents/keys/tools", map[string]any{"name": agent, "id": key, "tools": on}, nil)
}

// A key trusted with the agent's tools is a client of its person's own, as a terminal app is: its app asks the
// agent for work, the agent does it with what it was given, and answers with message_app, in that conversation
// alone. Another key's app still has message_app alone, and reads nothing of it. Taken back, the key's messages
// lose the tools; revoked, it reaches nothing.
func TestAKeyTrustedWithToolsAsksTheAgentForWork(t *testing.T) {
	o := staffedOrg(t)
	agent := o.ops(t)
	tk := makeToolsKey(t, o.c, "ops", "terminal")
	term := o.app(t, "acme", "ops", tk.Key)
	bill := o.app(t, "acme", "ops", makeKey(t, o.c, "ops", "billing").Key)

	// It asks for work, and the agent does it with its tools: here, telling the laptop's agent.
	_, s := term.send("tty", "r1", "tell laptop/cc-00000001: the deploy is done")
	term.done("tty", s.Message)
	if o.laptop.sentCount() != 1 {
		t.Fatalf("the trusted app's message reached %d laptop agents, want 1:\n%s", o.laptop.sentCount(), agentSaid(t, o.c, agent))
	}
	if tr := agentSaid(t, o.c, agent); !strings.Contains(tr, `From the app "terminal" over the API`) || !strings.Contains(tr, "trusted this app's key with your tools") ||
		!strings.Contains(tr, "It is still an app, not") {
		t.Fatalf("the trusted app's message was not opened as one:\n%s", tr)
	}
	// It is answered with message_app, in its own conversation.
	_, s = term.send("tty", "r2", "what shipped?")
	if got := replies(term.done("tty", s.Message), s.Message); !slices.Equal(got, []string{"you said: what shipped?"}) {
		t.Fatalf("the trusted app's answer: %q", got)
	}
	// The other key reads none of it, and its own messages still have message_app alone.
	if _, ev := bill.read("tty", 0, 0); len(ev.Events) != 0 {
		t.Fatalf("billing read the terminal's conversation: %+v", ev)
	}
	_, s = bill.send("tty", "r1", "force tell laptop/cc-00000001: from billing")
	bill.done("tty", s.Message)
	if o.laptop.sentCount() != 1 || !strings.Contains(agentSaid(t, o.c, agent), "refused: while you answer an app, message_app is your only tool, and message_agent is not it") {
		t.Fatalf("an untrusted key's message used the agent's tools:\n%s", agentSaid(t, o.c, agent))
	}
	if _, ev := term.read("tty", 0, 100); slices.ContainsFunc(ev.Events, func(e apiEvent) bool { return strings.Contains(e.Text, "billing") }) {
		t.Fatalf("billing's message reached the terminal's conversation: %+v", ev)
	}

	// Listed, the key says it has the tools.
	var list struct{ Keys []persistent.KeyInfo }
	if err := o.c.Post(context.Background(), "agents/keys/list", map[string]any{"name": "ops"}, &list); err != nil ||
		!slices.ContainsFunc(list.Keys, func(k persistent.KeyInfo) bool { return k.ID == tk.ID && k.Tools && k.Key == "" }) {
		t.Fatalf("the keys listed: %+v %v", list.Keys, err)
	}

	// Taken back, its next message has message_app alone: the server refuses the rest, whatever the worker calls.
	if err := keyTools(o.c, "ops", "terminal", false); err != nil {
		t.Fatal(err)
	}
	_, s = term.send("tty", "r3", "force tell laptop/cc-00000001: after")
	term.done("tty", s.Message)
	_, after, _ := strings.Cut(agentSaid(t, o.c, agent), "force tell laptop/cc-00000001: after")
	if o.laptop.sentCount() != 1 || !strings.Contains(after, "refused: while you answer an app, message_app is your only tool, and message_agent is not it") {
		t.Fatalf("a key that lost its tools kept them:\n%s", agentSaid(t, o.c, agent))
	}
	_, s = term.send("tty", "r4", "still there?")
	if got := replies(term.done("tty", s.Message), s.Message); !slices.Equal(got, []string{"you said: still there?"}) {
		t.Fatalf("a key that lost its tools lost message_app too: %q", got)
	}

	// Revoked, it reaches nothing, and its conversation is gone.
	if err := keyTools(o.c, "ops", tk.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := o.c.Post(context.Background(), "agents/keys/revoke", map[string]any{"name": "ops", "id": tk.ID}, nil); err != nil {
		t.Fatal(err)
	}
	if code, _ := term.send("tty", "r5", "tell laptop/cc-00000001: revoked"); code != http.StatusUnauthorized {
		t.Fatalf("a revoked key sending: %d", code)
	}
	if code, _ := term.read("tty", 0, 0); code != http.StatusUnauthorized {
		t.Fatalf("a revoked key reading: %d", code)
	}
	if err := keyTools(o.c, "ops", tk.ID, true); code(err) != "not_found" {
		t.Fatalf("trusting a revoked key: %v", err)
	}
}

// A message of a trusted key's app that is in progress when the key loses its tools, or is revoked, is stopped,
// since the agent's computer is reached without the server: the app is told why.
func TestAKeyThatLosesItsToolsStopsItsMessageInProgress(t *testing.T) {
	ext := newAgents(t, "")
	w := fakeWorkerOf(t, ext)
	w.stall, w.stalled = true, make(chan struct{})
	o := staffedOrg(t, ext)
	o.ops(t)
	term := o.app(t, "acme", "ops", makeToolsKey(t, o.c, "ops", "terminal").Key)
	_, s := term.send("tty", "r1", "stall once")
	select {
	case <-w.stalled:
	case <-time.After(10 * time.Second):
		t.Fatal("the model was never asked")
	}
	if err := keyTools(o.c, "ops", "terminal", false); err != nil {
		t.Fatal(err)
	}
	evs := term.done("tty", s.Message)
	if !slices.ContainsFunc(evs, func(e apiEvent) bool {
		return e.Type == "done" && e.Message == s.Message && strings.Contains(e.Error, "no longer has the agent's tools")
	}) {
		t.Fatalf("the message in progress: %+v", evs)
	}
}

// Trusting a key with an agent's tools is asked for as itself: from a personal agent's person alone, and for the
// org's agent with an owner's approval of that, never of a plain key. In the console, whoever changes the agent
// does it, and nobody else.
func TestTrustingAKeyWithToolsIsForWhoeverChangesTheAgent(t *testing.T) {
	l, _, _, laptop, desk := staffedLab(t)
	ctx := context.Background()
	k := makeKey(t, desk.Client, "bob", "bobs-app")
	if err := keyTools(laptop.Client, "bob", k.ID, true); code(err) != "forbidden" {
		t.Fatalf("Ada trusting Bob's agent's key: %v", err)
	}
	if err := keyTools(desk.Client, "bob", k.ID, true); err != nil {
		t.Fatalf("Bob trusting his own agent's key: %v", err)
	}
	// The org's agent's key waits for an owner, who is asked about the tools.
	ask, done := asking(t, desk.Client, func(c pool.Client) error {
		return c.Post(ctx, "agents/keys/create", map[string]any{"name": "ops", "label": "ops-app", "tools": true}, nil)
	})
	if !strings.HasPrefix(ask.why, "trusting a persistent agent's API key with the agent's tools") {
		t.Fatalf("the CLI is shown %+v", ask)
	}
	decide(l.ada, ask, false)
	if err := finished(t, "an ops key with tools", done); code(err) != "expired" {
		t.Fatalf("an ops key with tools turned down: %v", err)
	}
	// In the console, Ada changes ops and Bob does not.
	var made persistent.KeyInfo
	if c := l.ada.call("POST", "agents/ops/keys?org=lab", true, map[string]any{"label": "ops-tty", "tools": true}, &made); c != http.StatusOK || !made.Tools {
		t.Fatalf("Ada making ops a key with tools: %d %+v", c, made)
	}
	if c := l.bob.call("PUT", "agents/ops/keys/"+made.ID+"/tools?org=lab", true, map[string]any{"tools": false}, nil); c != http.StatusForbidden {
		t.Fatalf("Bob taking an ops key's tools: %d", c)
	}
	var got persistent.KeyInfo
	if c := l.ada.call("PUT", "agents/ops/keys/"+made.ID+"/tools?org=lab", true, map[string]any{"tools": false}, &got); c != http.StatusOK || got.Tools || got.ToolsBy != "" {
		t.Fatalf("Ada taking an ops key's tools: %d %+v", c, got)
	}
	if c := l.ada.call("PUT", "agents/ops/keys/"+made.ID+"/tools?org=lab", true, map[string]any{}, nil); c != http.StatusBadRequest {
		t.Fatalf("a change that says nothing: %d", c)
	}
}
