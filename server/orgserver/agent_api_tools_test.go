package orgserver

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/server/hires"
)

// stripTools makes k a key stored without tools, as keys once were.
func stripTools(t *testing.T, o *staffed, agent string, k hireapi.KeyInfo) {
	t.Helper()
	var st map[string]map[string]map[string]any
	err := o.server.store.UpdateExtension(context.Background(), hires.Name, "acme", &st, func() error {
		keys, _ := st["agents"][agent]["api_keys"].([]any)
		for _, raw := range keys {
			if key, _ := raw.(map[string]any); key["id"] == k.ID {
				delete(key, "tools")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// An app's key asks the agent for work as a person does on Slack: the agent does it with the tools it was given,
// and answers with message_app, in that conversation alone. Another key reads none of it, and a key stored
// without tools, from when keys only let an app be answered, no longer works. Revoked, a key reaches nothing.
func TestAnAppsKeyAsksTheAgentForWorkWithItsTools(t *testing.T) {
	o := staffedOrg(t)
	agent := o.ops(t)
	tk := makeKey(t, o.c, "ops", "terminal")
	term := o.app(t, "acme", "ops", tk.Key)
	billKey := makeKey(t, o.c, "ops", "billing")
	bill := o.app(t, "acme", "ops", billKey.Key)

	// It asks for work, and the agent does it with its tools: here, telling the laptop's agent.
	_, s := term.send("tty", "r1", "tell laptop/cc-00000001: the deploy is done")
	term.done("tty", s.Message)
	if o.laptop.sentCount() != 1 {
		t.Fatalf("the app's message reached %d laptop agents, want 1:\n%s", o.laptop.sentCount(), agentSaid(t, o.c, agent))
	}
	if tr := agentSaid(t, o.c, agent); !strings.Contains(tr, `From the app "terminal" over the API`) || !strings.Contains(tr, "has your tools") ||
		!strings.Contains(tr, "It is an app, not") {
		t.Fatalf("the app's message was not opened as an app's:\n%s", tr)
	}
	// It is answered with message_app, in its own conversation.
	_, s = term.send("tty", "r2", "what shipped?")
	if got := replies(term.done("tty", s.Message), s.Message); !slices.Equal(got, []string{"you said: what shipped?"}) {
		t.Fatalf("the app's answer: %q", got)
	}

	// Another app's key reads none of it.
	if _, ev := bill.read("tty", 0, 0); len(ev.Events) != 0 {
		t.Fatalf("billing read the terminal's conversation: %+v", ev)
	}

	stripTools(t, o, "ops", billKey)
	if code, _ := bill.send("tty", "r1", "force tell laptop/cc-00000001: from billing"); code != http.StatusUnauthorized {
		t.Fatalf("a key stored without tools sending: %d", code)
	}
	var list struct{ Keys []hireapi.KeyInfo }
	if err := o.c.Post(context.Background(), "agents/keys/list", map[string]any{"name": "ops"}, &list); err != nil ||
		len(list.Keys) != 1 || list.Keys[0].ID != tk.ID || list.Keys[0].Key != "" {
		t.Fatalf("the keys listed: %+v %v", list.Keys, err)
	}

	// Revoked, it reaches nothing, and its conversation is gone.
	if err := o.c.Post(context.Background(), "agents/keys/revoke", map[string]any{"name": "ops", "id": tk.ID}, nil); err != nil {
		t.Fatal(err)
	}
	if code, _ := term.send("tty", "r3", "tell laptop/cc-00000001: revoked"); code != http.StatusUnauthorized {
		t.Fatalf("a revoked key sending: %d", code)
	}
	if code, _ := term.read("tty", 0, 0); code != http.StatusUnauthorized {
		t.Fatalf("a revoked key reading: %d", code)
	}
}

// A message in progress when its key is revoked is stopped, since the agent's computer is reached without the
// server: the agent does not work on it to the end, and takes the next message.
func TestRevokingAKeyStopsItsMessageInProgress(t *testing.T) {
	ext := newAgents(t, "")
	ext.TurnTimeout = time.Hour // only the revocation ends the stalled message
	w := fakeWorkerOf(t, ext)
	w.stall, w.stalled = true, make(chan struct{})
	o := staffedOrg(t, ext)
	agent := o.ops(t)
	k := makeKey(t, o.c, "ops", "terminal")
	term := o.app(t, "acme", "ops", k.Key)
	_, s := term.send("tty", "r1", "stall once")
	select {
	case <-w.stalled:
	case <-time.After(10 * time.Second):
		t.Fatal("the model was never asked")
	}
	if err := o.c.Post(context.Background(), "agents/keys/revoke", map[string]any{"name": "ops", "id": k.ID}, nil); err != nil {
		t.Fatal(err)
	}
	// Stopped, it is off the agent's queue, and the agent answers the next message.
	if _, err := o.c.Send(context.Background(), pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "are you free?"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the agent to answer the next message", func() bool {
		return strings.Contains(agentSaid(t, o.c, agent), "handled: are you free?")
	})
	if strings.Contains(agentSaid(t, o.c, agent), "handled: stall once") {
		t.Fatalf("the revoked key's message was worked on to the end (%s)", s.Message)
	}
}
