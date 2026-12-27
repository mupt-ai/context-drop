package orgserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/require"

	"contextdrop.dev/context-drop/internal/hires"
)

// One hire messages another with message_agent. These run on the stand-in worker, which answers
// every message from an agent with message_agent.

// Two of the org's hires talk for as long as what they are doing calls for: here, a request each
// passes on to the other six times, then an answer. Nothing in what they hear says they must answer.
func TestHiresTalkForAsLongAsTheyChoose(t *testing.T) {
	o := staffedOrg(t)
	ops := o.ops(t)
	qa := o.create(t, o.c, hires.Settings{Name: "qa"})
	tell(t, o.c, qa, "tell "+ops+": tell "+qa+": tell "+ops+": tell "+qa+": tell "+ops+": tell "+qa+": is the build green?")
	// qa→ops, ops→qa, qa→ops, ops→qa, qa→ops, ops→qa, and qa's answer to ops: seven messages.
	require.Contains(t, fixtureSaid(t, o.org, "acme", ops, "you said: is the build green?"), "From agent "+qa+".")
	for _, a := range []string{ops, qa} {
		heard := 0
		for _, e := range fixtureEntries(t, o.org, "acme", a) {
			require.That(t, !e.Failed, "one of %s's messages was refused: %+v", a, e)
			if !strings.Contains(e.Text, "From agent ") {
				continue
			}
			heard++
			if !strings.Contains(e.Text, "if this calls for an answer") || strings.Contains(e.Text, "To answer it") {
				t.Fatalf("%s heard %q, want it told how to answer only if it calls for one", a, e.Text)
			}
		}
		require.That(t, heard >= 3, "%s heard %d messages from the other, want at least 3", a, heard)
	}
}

// A hire that hears only its person messages the org's, by ID or by name, and takes no message from another hire,
// not even an answer: nothing yet binds one to the message it answers. The sender is told the same whether the
// other refused it, is not there, is one removed or in another org, by ID or by name.
func TestAHireReachesOnlyTheHiresThatTakeItsMessages(t *testing.T) {
	o := staffedOrg(t)
	_, desk := o.people(t)
	ops := o.ops(t)
	ada := o.create(t, o.c, hires.Settings{Name: "ada", People: hires.PeopleOwner})
	bob := o.create(t, desk, hires.Settings{Name: "bob", People: hires.PeopleOwner})

	sends := 0
	send := func(id, text string) string {
		t.Helper()
		tell(t, o.c, ada, "tell "+id+": "+text)
		sends++
		return toolSaid(t, o, ada, "message_agent", sends)
	}
	for i, to := range []struct{ id, text string }{{ops, "is the deploy done?"}, {hires.Machine("ops"), "and the migration?"}} {
		send(to.id, to.text)
		require.Contains(t, fixtureSaid(t, o.org, "acme", ops, to.text), "From agent "+ada+".")
		require.Contains(t, toolSaid(t, o, ops, "message_agent", i+1), "did not take the message")
	}

	var refused string
	// Another org's ops, or one removed, is an ID of the name that is not the agent's now.
	for _, id := range []string{bob, hires.Machine("ghost") + "/pi-00000000", hires.Machine("ops") + "/pi-0badc0de", hires.Machine("bob"), hires.Machine("ghost")} {
		got := strings.ReplaceAll(send(id, "hi"), id, "ID")
		if refused == "" {
			refused = got
		}
		require.That(t, got == refused && strings.Contains(got, "did not take the message"), "Ada's agent messaging %s: %q, want %q as for any other it cannot reach", id, got, refused)
	}
	for _, tc := range []struct{ id, text, want string }{
		{ada, "hi", "that is you"},
		{hires.Machine("ada"), "hi", "that is you"},
		{ops, strings.Repeat("x", 17<<10), "16384 at most"},
		{"ops", "are you there?", "is not an agent ID"}, // a name without the agent- prefix is no agent's
	} {
		require.Contains(t, send(tc.id, tc.text), tc.want)
	}
	require.That(t, !holds(t, o.c, ada, "you said:") && !holds(t, desk, bob, "From agent "+ada) && !holds(t, o.c, ops, "are you there?"), "a refused message was delivered")
}

// A hire given only some of the people's machines messages the org's other hires, by ID
// or by name, as one given every machine does: the machines it was given are people's, and an agent-* machine is
// nobody's. It still reads none of them, and reaches no agent on a people's machine it was not given. An agent in
// another org reaches none of them.
func TestAHireGivenSomeMachinesMessagesTheOrgsHires(t *testing.T) {
	o := staffedOrg(t)
	o.people(t)
	ops := o.ops(t)
	qa := o.create(t, o.c, hires.Settings{Name: "qa", Machines: []string{"laptop"}})

	for id, text := range map[string]string{ops: "is the build green?", hires.Machine("ops"): "is the deploy done?"} {
		tell(t, o.c, qa, "tell "+id+": "+text)
		require.Contains(t, fixtureSaid(t, o.org, "acme", ops, text), "From agent "+qa+".")
		require.Contains(t, fixtureSaid(t, o.org, "acme", qa, "you said: "+text), "From agent "+ops+".")
	}
	for _, tc := range []struct{ text, tool, machine string }{
		{`call read_agent {"id":"` + ops + `"}`, "read_agent", "agent-ops"},
		{`call ask_agent {"id":"` + ops + `","question":"what are you on?"}`, "ask_agent", "agent-ops"},
		{"tell desk/cc-00000002: hi", "message_agent", "desk"},
	} {
		tell(t, o.c, qa, tc.text)
		require.Contains(t, fixtureSaid(t, o.org, "acme", qa, "tool "+tc.tool+": refused"), "was not given machine "+tc.machine)
	}

	// The same agent's caller, in an org where ops is not, reaches nothing.
	other := Caller{Org: "globex", Name: "qa", Machine: hires.Machine("qa"), ReplyTo: hires.Machine("qa") + "/pi-0badc0de",
		Access: AccessSend, Machines: []string{"laptop"}}
	if _, _, err := o.server.CallTool(context.Background(), other, "send_to_agent", json.RawMessage(`{"id":"`+ops+`","text":"from another org"}`)); err == nil {
		t.Fatal("an agent in another org messaged ops")
	}
	require.That(t, !holds(t, o.c, ops, "from another org"), "a message from another org reached ops")
}
