package orgserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/hireapi"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

// One hire messages another with send. These run on the stand-in worker, which answers every message
// from an agent.

// Two of the org's hires talk for as long as what they are doing calls for: here, a request each
// passes on to the other six times, then an answer. Nothing in what they hear says they must answer.
func TestHiresTalkForAsLongAsTheyChoose(t *testing.T) {
	o := staffedOrg(t)
	ops := o.ops(t)
	qa := o.create(t, o.c, hireapi.Settings{Name: "qa"})
	tell(t, o.c, qa, "tell "+ops+": tell "+qa+": tell "+ops+": tell "+qa+": tell "+ops+": tell "+qa+": is the build green?")
	// qa→ops, ops→qa, qa→ops, ops→qa, qa→ops, ops→qa, and qa's answer to ops: seven messages.
	requiretest.Contains(t, fixtureSaid(t, o.org, "acme", ops, "you said: is the build green?"), "From agent "+qa+".")
	for _, a := range []string{ops, qa} {
		heard := 0
		for _, e := range fixtureEntries(t, o.org, "acme", a) {
			requiretest.That(t, !e.Failed, "one of %s's messages was refused: %+v", a, e)
			if !strings.Contains(e.Text, "From agent ") {
				continue
			}
			heard++
			if !strings.Contains(e.Text, "if this calls for an answer") || strings.Contains(e.Text, "To answer it") {
				t.Fatalf("%s heard %q, want it told how to answer only if it calls for one", a, e.Text)
			}
		}
		requiretest.That(t, heard >= 3, "%s heard %d messages from the other, want at least 3", a, heard)
	}
}

// A hire messages the org's others by ID or by name. The sender is told the same whether the other is not there, or is
// one removed or in another org, by ID or by name.
func TestAHireReachesOnlyTheHiresThereAre(t *testing.T) {
	o := staffedOrg(t)
	ops := o.ops(t)
	ada := o.create(t, o.c, hireapi.Settings{Name: "ada"})

	sends := 0
	send := func(id, text string) string {
		t.Helper()
		tell(t, o.c, ada, "tell "+id+": "+text)
		sends++
		return toolSaid(t, o, ada, "send", sends)
	}
	for i, to := range []struct{ id, text string }{{ops, "is the deploy done?"}, {hireapi.Machine("ops"), "and the migration?"}} {
		send(to.id, to.text)
		requiretest.Contains(t, fixtureSaid(t, o.org, "acme", ops, to.text), "From agent "+ada+".")
		requiretest.Contains(t, toolSaid(t, o, ops, "send", i+1), "Delivered to "+ada)
	}

	var refused string
	// Another org's ops, or one removed, is an ID of the name that is not the agent's now.
	for _, id := range []string{hireapi.Machine("ghost") + "/pi-00000000", hireapi.Machine("ops") + "/pi-0badc0de", hireapi.Machine("ghost"), "ghost"} {
		got := strings.ReplaceAll(send(id, "hi"), id, "ID")
		if refused == "" {
			refused = got
		}
		requiretest.That(t, got == refused && strings.Contains(got, "did not take the message"), "Ada's agent messaging %s: %q, want %q as for any other it cannot reach", id, got, refused)
	}
	for _, tc := range []struct{ id, text, want string }{
		{ada, "hi", "that is you"},
		{hireapi.Machine("ada"), "hi", "that is you"},
		{ops, strings.Repeat("x", 17<<10), "16384 at most"},
	} {
		requiretest.Contains(t, send(tc.id, tc.text), tc.want)
	}
}

// A hire given only some of the people's machines messages the org's other hires, by ID
// or by name, as one given every machine does: the machines it was given are people's, and an agent-* machine is
// nobody's. It still reads none of them, and reaches no agent on a people's machine it was not given. An agent in
// another org reaches none of them.
func TestAHireGivenSomeMachinesMessagesTheOrgsHires(t *testing.T) {
	o := staffedOrg(t)
	o.people(t)
	ops := o.ops(t)
	qa := o.create(t, o.c, hireapi.Settings{Name: "qa", Machines: []string{"laptop"}})

	for id, text := range map[string]string{ops: "is the build green?", hireapi.Machine("ops"): "is the deploy done?"} {
		tell(t, o.c, qa, "tell "+id+": "+text)
		requiretest.Contains(t, fixtureSaid(t, o.org, "acme", ops, text), "From agent "+qa+".")
		requiretest.Contains(t, fixtureSaid(t, o.org, "acme", qa, "you said: "+text), "From agent "+ops+".")
	}
	for _, tc := range []struct{ text, tool, machine string }{
		{`call read_agent {"id":"` + ops + `"}`, "read_agent", "agent-ops"},
		{`call ask_agent {"id":"` + ops + `","question":"what are you on?"}`, "ask_agent", "agent-ops"},
		{"tell desk/cc-00000002: hi", "send", "desk"},
	} {
		tell(t, o.c, qa, tc.text)
		requiretest.Contains(t, fixtureSaid(t, o.org, "acme", qa, "tool "+tc.tool+": refused"), "was not given machine "+tc.machine)
	}

	// The same agent's caller, in an org where ops is not, reaches nothing.
	other := Caller{"globex", sdk.ToolCaller{Name: "qa", ReplyTo: hireapi.Machine("qa") + "/pi-0badc0de",
		Sends: []string{hireapi.SendAgents}, Machines: []string{"laptop"}}}
	if _, err := o.server.CallTool(context.Background(), other, "send", json.RawMessage(`{"to":"`+ops+`","text":"from another org"}`)); err == nil {
		t.Fatal("an agent in another org messaged ops")
	}
	requiretest.That(t, !holds(t, o.c, ops, "from another org"), "a message from another org reached ops")
}

// What a hire passes on for someone the server cannot name, or for a program, stays out of the other hire's memory for the
// org, as it did out of its own. So does what an extension repeats of someone nobody linked.
func TestWhatIsPassedOnFromOutsideStaysOutOfTheOrgsMemory(t *testing.T) {
	agents := newAgents(t, "")
	w := fakeWorkerOf(t, agents)
	l := newLab(t, newFakeExt("chat", "TeamChat"), agents)
	ops := makeHire(t, l.ada, hireapi.Settings{Name: "ops", Key: "sk-ant-right"}).Agent
	help := makeHire(t, l.ada, hireapi.Settings{Name: "help", Key: "sk-ant-right"}).Agent
	scope := func(text string) (scope string) {
		t.Helper()
		waitFor(t, text, func() bool {
			for _, turn := range w.Given() {
				if turn.Said != "" && strings.HasSuffix(turn.Text, "\n\n"+text) {
					scope = turn.Scope
				}
			}
			return scope != ""
		})
		return scope
	}
	deliver := func(ctx context.Context, text string) {
		t.Helper()
		if perr := (host{s: l.server, ext: "chat"}).Deliver(ctx, "lab", ops, text, "someone on Chat"); perr != nil {
			t.Fatal(perr)
		}
	}

	consoleSend(t, l.ada, "ops", "tell "+help+": from ada")
	requiretest.Equal(t, scope("from ada"), "org")
	deliver(sdk.WithSender(t.Context(), "T1/U_NEW/C1"), "tell "+help+": from a stranger")
	requiretest.That(t, scope("from a stranger") != "org", "a stranger's message is in the other hire's memory for the org")
	key := l.makeKeyTo(l.ada, "ci", canStart).Key
	body, _ := json.Marshal(map[string]string{"to": ops, "text": "tell " + help + ": from a key"})
	req, err := http.NewRequest(http.MethodPost, l.srv.URL+"/v1/messages", bytes.NewReader(body))
	requiretest.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	requiretest.NoError(t, err)
	res.Body.Close()
	requiretest.That(t, scope("from a key") != "org", "a key's message is in the other hire's memory for the org")

	deliver(sdk.WithRelay(t.Context()), "an agent's post")
	requiretest.Equal(t, scope("an agent's post"), "org")
	deliver(sdk.WithRelay(sdk.WithSender(t.Context(), "T1/U_NEW/C1")), "a stranger's, repeated")
	requiretest.That(t, scope("a stranger's, repeated") != "org", "a stranger's message came in with a relay")
	deliver(sdk.WithRelay(sdk.WithMessageDetails(t.Context(), sdk.MessageDetails{Sender: "U_NEW", Channel: "C1", ReplyTo: "chat:C1"})), "an answer to a stranger")
	requiretest.That(t, scope("an answer to a stranger") != "org", "a stranger's question came in with its answer")
}
