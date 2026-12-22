package orgserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
)

// One hire messages another with message_agent. These run on the stand-in worker, which answers
// every message from an agent with message_agent.

// tell hands a hire a message from c's machine.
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
	waitFor(t, "the hire's "+text, func() bool {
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

// Ada's own agent, kept to her machines, messages the org's agent by its ID, agent-ops as its full one. Its
// answer does not reach Ada's agent, which hears only Ada: nothing yet binds an answer to the message it answers.
func TestAPersonalHireMessagesTheOrgsHire(t *testing.T) {
	o := staffedOrg(t)
	o.people(t)
	ops := o.ops(t)
	ada := o.create(t, o.c, hires.Settings{Name: "ada", People: hires.PeopleOwner})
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
	tell(t, o.c, ada, "tell "+hires.Machine("ops")+": and the migration?")
	if got := said(t, o.c, ops, "and the migration?"); !strings.Contains(got, "From agent "+ada+".") {
		t.Fatalf("ops was told %q by name, want it from Ada's agent", got)
	}
}

// Two of the org's hires talk for as long as what they are doing calls for: here, a request each
// passes on to the other six times, then an answer. Nothing in what they hear says they must answer.
func TestHiresTalkForAsLongAsTheyChoose(t *testing.T) {
	o := staffedOrg(t)
	ops := o.ops(t)
	qa := o.create(t, o.c, hires.Settings{Name: "qa"})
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

// Two hires passing a request back and forth stop after twelve messages in a row: the thirteenth is not
// sent, and the hire that would have sent it is told why. A message from anyone else, here a coding
// agent's, starts the count again.
func TestHiresStopMessagingEachOtherAfterTwelveInARow(t *testing.T) {
	o := staffedOrg(t)
	ops := o.ops(t)
	qa := o.create(t, o.c, hires.Settings{Name: "qa"})
	chain := ""
	for i := range 13 {
		chain += "tell " + []string{ops, qa}[i%2] + ": "
	}
	// qa→ops is the first; the thirteenth, qa→ops again, is the one refused.
	tell(t, o.c, qa, chain+"is the build green?")
	if got := said(t, o.c, qa, "tool message_agent: refused"); !strings.Contains(got, "12 messages in a row") || !strings.Contains(got, "Tell a person") {
		t.Fatalf("qa's thirteenth message to ops: %q, want it refused and told why", got)
	}
	if holds(t, o.c, ops, "\n\nis the build green?") {
		t.Fatal("the thirteenth message between the hires was delivered")
	}
	tell(t, o.c, qa, "tell "+ops+": and the deploy?")
	if got := said(t, o.c, ops, "and the deploy?"); !strings.Contains(got, "From agent "+qa+".") {
		t.Fatalf("ops was told %q, want qa's message once a coding agent started them again", got)
	}
}

// A hire that hears only its person takes no message from another hire. The sender
// is told the same whether the other refused it, is not there, is one removed or in another org, by ID or by name.
func TestAHireReachesOnlyTheHiresThatTakeItsMessages(t *testing.T) {
	o := staffedOrg(t)
	_, desk := o.people(t)
	ops := o.ops(t)
	ada := o.create(t, o.c, hires.Settings{Name: "ada", People: hires.PeopleOwner})
	bob := o.create(t, desk, hires.Settings{Name: "bob", People: hires.PeopleOwner})

	tell(t, o.c, ops, "tell "+ada+": are you free?")
	if got := said(t, o.c, ops, "tool message_agent:"); !strings.Contains(got, "did not take the message") {
		t.Fatalf("ops messaging Ada's agent: %q, want it refused", got)
	}

	ghost := hires.Machine("ghost") + "/pi-00000000"
	// Another org's ops, or one removed: an ID of the name that is not the agent's now.
	elsewhere := hires.Machine("ops") + "/pi-0badc0de"
	for _, id := range []string{bob, ghost, elsewhere, hires.Machine("bob"), hires.Machine("ghost"), ada, hires.Machine("ada")} {
		tell(t, o.c, ada, "tell "+id+": hi")
	}
	tell(t, o.c, ada, "tell "+ops+": "+strings.Repeat("x", 17<<10))
	// A name without the agent- prefix is no agent's: it reaches nothing.
	tell(t, o.c, ada, "tell ops: are you there?")
	got := saidAll(t, o.c, ada, "tool message_agent:", 9)
	if !strings.Contains(got[7], "16384 at most") {
		t.Fatalf("a message too long for ops: %q", got[7])
	}
	if !strings.Contains(got[8], "is not an agent ID") {
		t.Fatalf("Ada's agent messaging ops by its bare name: %q, want it refused as no agent ID", got[8])
	}
	if holds(t, o.c, ops, "are you there?") {
		t.Fatal("a message to a bare name reached ops")
	}
	strip := func(s, id string) string { return strings.ReplaceAll(s, id, "ID") }
	refused := strip(got[0], bob)
	for i, id := range []string{ghost, elsewhere, hires.Machine("bob"), hires.Machine("ghost")} {
		if !strings.Contains(refused, "did not take the message") || strip(got[i+1], id) != refused {
			t.Fatalf("Ada's agent messaging Bob's, one that is not there, another org's, and those by name:\n%s", strings.Join(got[:5], "\n"))
		}
	}
	for _, g := range got[5:7] {
		if !strings.Contains(g, "that is you") {
			t.Fatalf("Ada's agent messaging itself: %q", g)
		}
	}
	if holds(t, o.c, ada, "are you free?") || holds(t, desk, bob, "From agent "+ada) {
		t.Fatal("a refused message was delivered")
	}
}

// A hire given only some of the people's machines messages the org's other hires, by ID
// or by name, as one given every machine does: the machines it was given are people's, and an agent-* machine is
// nobody's. It still reads none of them, reaches no agent on a people's machine it was not given, and an agent
// that hears only its person still refuses it. An agent in another org reaches none of them.
func TestAHireGivenSomeMachinesMessagesTheOrgsHires(t *testing.T) {
	o := staffedOrg(t)
	_, desk := o.people(t)
	ops := o.ops(t)
	bob := o.create(t, desk, hires.Settings{Name: "bob", People: hires.PeopleOwner})
	qa := o.create(t, o.c, hires.Settings{Name: "qa", Machines: []string{"laptop"}})
	cos := o.create(t, o.c, hires.Settings{Name: "ada-cos", Machines: []string{"laptop"}})

	tell(t, o.c, qa, "tell "+ops+": is the build green?")
	if got := said(t, o.c, ops, "is the build green?"); !strings.Contains(got, "From agent "+qa+".") {
		t.Fatalf("ops was told %q, want it from qa, which was given only the laptop", got)
	}
	if got := said(t, o.c, qa, "you said: is the build green?"); !strings.Contains(got, "From agent "+ops+".") {
		t.Fatalf("qa was told %q, want ops's answer", got)
	}
	tell(t, o.c, cos, "tell "+hires.Machine("ops")+": is the deploy done?")
	if got := said(t, o.c, ops, "is the deploy done?"); !strings.Contains(got, "From agent "+cos+".") {
		t.Fatalf("ops was told %q by name, want it from Ada's agent, which was given only the laptop", got)
	}

	for _, from := range []string{qa, cos} {
		tell(t, o.c, from, "tell "+bob+": are you free?")
		if got := said(t, o.c, from, "did not take the message"); !strings.Contains(got, bob) {
			t.Fatalf("%s messaging Bob's agent: %q, want it refused", from, got)
		}
		tell(t, o.c, from, `call read_agent {"id":"`+ops+`"}`)
		if got := said(t, o.c, from, "tool read_agent:"); !strings.Contains(got, "was not given machine agent-ops") {
			t.Fatalf("%s reading ops: %q, want it refused", from, got)
		}
		tell(t, o.c, from, `call ask_agent {"id":"`+ops+`","question":"what are you on?"}`)
		if got := said(t, o.c, from, "tool ask_agent:"); !strings.Contains(got, "was not given machine agent-ops") {
			t.Fatalf("%s asking about ops: %q, want it refused", from, got)
		}
		tell(t, o.c, from, "tell desk/cc-00000002: hi from "+from)
		if got := said(t, o.c, from, "was not given machine desk"); !strings.HasPrefix(got, "tool message_agent: refused") {
			t.Fatalf("%s messaging an agent on Bob's desk: %q, want it refused", from, got)
		}
	}
	if holds(t, desk, bob, "are you free?") {
		t.Fatal("a refused message reached Bob's agent")
	}

	// The same agent's caller, in an org where ops is not, reaches nothing.
	other := Caller{Org: "globex", Name: "qa", Machine: hires.Machine("qa"), ReplyTo: hires.Machine("qa") + "/pi-0badc0de",
		Access: AccessSend, Machines: []string{"laptop"}}
	if _, _, err := o.server.CallTool(context.Background(), other, "send_to_agent", json.RawMessage(`{"id":"`+ops+`","text":"from another org"}`)); err == nil {
		t.Fatal("an agent in another org messaged ops")
	}
	if holds(t, o.c, ops, "from another org") {
		t.Fatal("a message from another org reached ops")
	}
}
