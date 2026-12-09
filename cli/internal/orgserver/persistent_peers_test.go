package orgserver

import (
	"context"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/persistent"
	"contextdrop.dev/context-drop/internal/pool"
)

// One persistent agent messages another with message_agent, and hears its answer as a message. These run on the
// stand-in worker, which answers every message from an agent with message_agent.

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

// Ada's own agent hears only Ada. Asked to, it messages the org's agent by name, and that agent's answer
// reaches it as the answer to its message. Two round trips later neither may send the other more.
func TestPersistentAgentsAnswerEachOtherForTwoRoundTripsAtMost(t *testing.T) {
	o := staffedOrg(t)
	o.people(t)
	ops := o.ops(t)
	ada := o.create(t, o.c, persistent.Settings{Name: "ada", Personal: true})
	tell(t, o.c, ada, "tell ops: is the deploy done?")

	if got := said(t, o.c, ops, "is the deploy done?"); !strings.Contains(got, "From agent "+ada+".") {
		t.Fatalf("ops was told %q, want it from Ada's agent", got)
	}
	said(t, o.c, ada, "you said: is the deploy done?")
	said(t, o.c, ops, "you said: you said: is the deploy done?")
	if got := said(t, o.c, ada, "you said: you said: you said: is the deploy done?"); !strings.Contains(got, "do not answer it with message_agent") {
		t.Fatalf("the fourth message came as %q, want it to say it is the last", got)
	}
	if got := said(t, o.c, ada, "tool message_agent: refused:"); !strings.Contains(got, "sent each other 4 messages") {
		t.Fatalf("a fifth message: %q, want it refused", got)
	}
	if holds(t, o.c, ops, "you said: you said: you said: you said:") {
		t.Fatal("ops got a fifth message")
	}
}

// A persistent agent that hears only its person takes from another persistent agent only the answer to a
// message it sent. The sender is told the same whether the other refused it, is not there, or is in
// another org.
func TestAPersistentAgentReachesOnlyThePersistentAgentsThatTakeItsMessages(t *testing.T) {
	o := staffedOrg(t)
	_, desk := o.people(t)
	ops := o.ops(t)
	ada := o.create(t, o.c, persistent.Settings{Name: "ada", Personal: true})
	bob := o.create(t, desk, persistent.Settings{Name: "bob", Personal: true})

	// The org's agent writing to Ada's out of the blue answers nothing it sent.
	tell(t, o.c, ops, "tell ada: are you free?")
	if got := said(t, o.c, ops, "tool message_agent:"); !strings.Contains(got, "did not take the message") {
		t.Fatalf("ops messaging Ada's agent: %q, want it refused", got)
	}

	ghost := persistent.AgentID("acme", "ghost")
	elsewhere := persistent.AgentID("other", "ops")
	for _, id := range []string{"bob", "ghost", elsewhere, "ada"} {
		tell(t, o.c, ada, "tell "+id+": hi")
	}
	got := saidAll(t, o.c, ada, "tool message_agent:", 4)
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

// An answer that comes after the time for it is refused.
func TestALateAnswerFromAPersistentAgentIsRefused(t *testing.T) {
	ext := newAgents(t, "")
	ext.ReplyWithin = time.Nanosecond
	o := staffedOrg(t, ext)
	o.people(t)
	ops := o.ops(t)
	ada := o.create(t, o.c, persistent.Settings{Name: "ada", Personal: true})
	tell(t, o.c, ada, "tell ops: status?")
	if got := said(t, o.c, ops, "tool message_agent:"); !strings.Contains(got, "did not take the message") {
		t.Fatalf("ops answering late: %q, want it refused", got)
	}
	if holds(t, o.c, ada, "you said: status?") {
		t.Fatal("the late answer was delivered")
	}
}
