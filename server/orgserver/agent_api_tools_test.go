package orgserver

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core/hireapi"
)

// stripTools makes ops's key k one stored without tools, as keys once were.
func stripTools(t *testing.T, o *staffed, k hireapi.KeyInfo) {
	t.Helper()
	o.changeOps(t, func(ops map[string]any) {
		keys, _ := ops["api_keys"].([]any)
		for _, raw := range keys {
			if key, _ := raw.(map[string]any); key["id"] == k.ID {
				delete(key, "tools")
			}
		}
	})
}

// An app's key asks the agent for work as a person does on Slack: the agent does it with the tools it was given,
// and answers with message_app, in that conversation alone. A key stored without tools, from when keys only let an
// app be answered, no longer works.
func TestAnAppsKeyAsksTheAgentForWorkWithItsTools(t *testing.T) {
	o := staffedOrg(t)
	agent := o.ops(t)
	termKey, billKey := makeKey(t, o.c, "ops", "terminal"), makeKey(t, o.c, "ops", "billing")
	term, bill := o.app(t, "acme", "ops", termKey.Key), o.app(t, "acme", "ops", billKey.Key)
	stripTools(t, o, billKey)
	if code, _ := bill.send("tty", "r1", "what shipped?"); code != http.StatusUnauthorized {
		t.Fatalf("a key stored without tools sending: %d", code)
	}
	var list struct{ Keys []hireapi.KeyInfo }
	must(t, o.c, "agents/keys/list", map[string]any{"name": "ops"}, &list)
	if len(list.Keys) != 1 || list.Keys[0].ID != termKey.ID || list.Keys[0].Key != "" {
		t.Fatalf("the keys listed: %+v, want the one with the agent's tools alone", list.Keys)
	}

	// It asks for work, and the agent does it with its tools: here, telling the laptop's agent.
	s, _ := term.ask("tty", "r1", "tell laptop/cc-00000001: the deploy is done")
	_, worked := appTurn(t, o.org, agent, s.Message)
	for _, want := range []string{`From the app "terminal" over the API`, "has your tools", "It is an app, not"} {
		if !strings.Contains(worked[0].Text, want) {
			t.Fatalf("the app's message was not opened as an app's: %s", worked[0].Text)
		}
	}
	tool := slices.IndexFunc(worked, func(e entry) bool { return e.Role == "tool" && e.Name == "message_agent" && !e.Failed })
	if o.laptop.sentCount() != 1 || tool < 0 || worked[tool].Result == "" {
		t.Fatalf("the app's message reached %d laptop agents, want 1, with its result recorded: %+v", o.laptop.sentCount(), worked)
	}
	// It is answered with message_app, in its own conversation.
	if _, got := term.ask("tty", "r2", "what shipped?"); !slices.Equal(got, []string{"you said: what shipped?"}) {
		t.Fatalf("the app's answer: %q", got)
	}
	noAppTranscript(t, o.c, agent, "the deploy is done", worked[tool].Result, "what shipped?")
}

// A message in progress when its key is revoked is stopped, since the agent's computer is reached without the
// server: the agent does not work on it to the end, and takes the next message.
func TestRevokingAKeyStopsItsMessageInProgress(t *testing.T) {
	ext, w := steeringAgents(t)
	ext.TurnTimeout = time.Hour // only the revocation ends the stalled message
	o := staffedOrg(t, ext)
	agent := o.ops(t)
	k := makeKey(t, o.c, "ops", "terminal")
	var s sent
	stalledOn(t, w, func() { _, s = o.app(t, "acme", "ops", k.Key).send("tty", "r1", "stall once") })
	must(t, o.c, "agents/keys/revoke", map[string]any{"name": "ops", "id": k.ID}, nil)
	// The revoked scope cannot resume, but the independent machine scope can run.
	tell(t, o.c, agent, "are you free?")
	waitFor(t, "the agent to answer the next message", func() bool { return handledOnce(o.c, agent, "are you free?") })
	if _, stopped := appTurn(t, o.org, agent, s.Message); len(stopped) != 1 || stopped[0].Role != "user" {
		t.Fatalf("the revoked key's message ran after revocation: %+v", stopped)
	}
}
