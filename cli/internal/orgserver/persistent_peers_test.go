package orgserver

import (
	"context"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/persistent"
	"contextdrop.dev/context-drop/internal/pool"
)

// One persistent agent messages another with message_agent. These run on the stand-in worker, which answers
// every message from an agent with message_agent.

// tell hands a persistent agent a message from c's machine.
func tell(t *testing.T, c pool.Client, agent, text string) {
	t.Helper()
	if _, err := c.Send(context.Background(), pool.SendRequest{Target: pool.Selector{ID: agent}, Text: text}); err != nil {
		t.Fatal(err)
	}
}

// saidAll returns the n first entries of an agent's transcript that hold text, once it has that many.
func saidAll(t *testing.T, c pool.Client, agent, text string, n int) []string {
	t.Helper()
	var got []string
	waitFor(t, "the persistent agent's "+text, func() bool {
		got = nil
		res, err := c.Read(context.Background(), agent, pool.ReadOptions{})
		if err != nil {
			return false
		}
		for _, e := range res.Entries {
			if strings.Contains(e.Text, text) {
				got = append(got, e.Text)
			}
		}
		return len(got) >= n
	})
	return got[:n]
}

// holds reports whether an agent's transcript holds text, after its queue has had a moment to empty.
func holds(t *testing.T, c pool.Client, agent, text string) bool {
	t.Helper()
	time.Sleep(200 * time.Millisecond)
	res, err := c.Read(context.Background(), agent, pool.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range res.Entries {
		if strings.Contains(e.Text, text) {
			return true
		}
	}
	return false
}

// Ada's own agent, kept to her machines, messages the org's agent by its ID. Its answer does not reach Ada's
// agent, which hears only Ada: nothing yet binds an answer to the message it answers.
func TestAPersonalPersistentAgentMessagesTheOrgsPersistentAgent(t *testing.T) {
	o := staffedOrg(t)
	o.people(t)
	ops := o.ops(t)
	ada := o.create(t, o.c, persistent.Settings{Name: "ada", Personal: true})
	tell(t, o.c, ada, "tell "+ops+": is the deploy done?")
	if got := said(t, o.c, ops, "is the deploy done?"); !strings.Contains(got, "From agent "+ada+".") {
		t.Fatalf("ops was told %q, want it from Ada's agent", got)
	}
	if got := said(t, o.c, ops, "tool message_agent:"); !strings.Contains(got, "did not take the message") {
		t.Fatalf("ops answering Ada's agent: %q, want it refused", got)
	}
	if holds(t, o.c, ada, "you said:") {
		t.Fatal("Ada's agent took ops's answer")
	}
}

// Two of the org's persistent agents talk for as long as what they are doing calls for: here, a request each
// passes on to the other six times, then an answer. Nothing in what they hear says they must answer.
func TestPersistentAgentsTalkForAsLongAsTheyChoose(t *testing.T) {
	o := staffedOrg(t)
	ops := o.ops(t)
	qa := o.create(t, o.c, persistent.Settings{Name: "qa"})
	tell(t, o.c, qa, "tell "+ops+": tell "+qa+": tell "+ops+": tell "+qa+": tell "+ops+": tell "+qa+": is the build green?")
	// qa→ops, ops→qa, qa→ops, ops→qa, qa→ops, ops→qa, and qa's answer to ops: seven messages.
	if got := said(t, o.c, ops, "you said: is the build green?"); !strings.Contains(got, "From agent "+qa+".") {
		t.Fatalf("ops was told %q, want qa's answer", got)
	}
	for _, a := range []string{ops, qa} {
		res, err := o.c.Read(context.Background(), a, pool.ReadOptions{})
		if err != nil {
			t.Fatal(err)
		}
		heard := 0
		for _, e := range res.Entries {
			if !strings.Contains(e.Text, "From agent ") {
				continue
			}
			heard++
			if !strings.Contains(e.Text, "if this calls for an answer") || strings.Contains(e.Text, "To answer it") {
				t.Fatalf("%s heard %q, want it told how to answer only if it calls for one", a, e.Text)
			}
		}
		if heard < 3 {
			t.Fatalf("%s heard %d messages from the other, want at least 3", a, heard)
		}
		if holds(t, o.c, a, "refused") {
			t.Fatalf("one of %s's messages was refused", a)
		}
	}
}

// A persistent agent that hears only its person takes no message from another persistent agent. The sender
// is told the same whether the other refused it, is not there, or is in another org.
func TestAPersistentAgentReachesOnlyThePersistentAgentsThatTakeItsMessages(t *testing.T) {
	o := staffedOrg(t)
	_, desk := o.people(t)
	ops := o.ops(t)
	ada := o.create(t, o.c, persistent.Settings{Name: "ada", Personal: true})
	bob := o.create(t, desk, persistent.Settings{Name: "bob", Personal: true})

	tell(t, o.c, ops, "tell "+ada+": are you free?")
	if got := said(t, o.c, ops, "tool message_agent:"); !strings.Contains(got, "did not take the message") {
		t.Fatalf("ops messaging Ada's agent: %q, want it refused", got)
	}

	ghost := persistent.AgentID("acme", "ghost")
	elsewhere := persistent.AgentID("other", "ops")
	for _, id := range []string{bob, ghost, elsewhere, ada} {
		tell(t, o.c, ada, "tell "+id+": hi")
	}
	tell(t, o.c, ada, "tell "+ops+": "+strings.Repeat("x", 17<<10))
	// An agent is reached by its ID alone: its name, with or without the agent- prefix, reaches nothing.
	tell(t, o.c, ada, "tell ops: are you there?")
	tell(t, o.c, ada, "tell "+pool.AgentPrefix+"ops: are you there?")
	got := saidAll(t, o.c, ada, "tool message_agent:", 7)
	if !strings.Contains(got[4], "16384 at most") {
		t.Fatalf("a message too long for ops: %q", got[4])
	}
	for _, g := range got[5:] {
		if !strings.Contains(g, "is not an agent ID") {
			t.Fatalf("Ada's agent messaging ops by name: %q, want it refused as no agent ID", g)
		}
	}
	if holds(t, o.c, ops, "are you there?") {
		t.Fatal("a message to a bare name reached ops")
	}
	strip := func(s, id string) string { return strings.ReplaceAll(s, id, "ID") }
	refused := strip(got[0], bob)
	if !strings.Contains(refused, "did not take the message") || strip(got[1], ghost) != refused || strip(got[2], elsewhere) != refused {
		t.Fatalf("Ada's agent messaging Bob's, one that is not there, and another org's:\n%s", strings.Join(got[:3], "\n"))
	}
	if !strings.Contains(got[3], "that is you") {
		t.Fatalf("Ada's agent messaging itself: %q", got[3])
	}
	if holds(t, o.c, ada, "are you free?") || holds(t, desk, bob, "From agent "+ada) {
		t.Fatal("a refused message was delivered")
	}
}
