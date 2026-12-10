package persistent

import (
	"slices"
	"strings"
	"testing"
)

// An agent no app has a key to is told nothing of apps, and has no message_app. One that has keys answers an
// app's message with message_app alone, and any other message without it.
func TestAnAppsMessageGivesOnlyMessageApp(t *testing.T) {
	plain := persistent{Name: "ops", Sandbox: true}
	if slices.Contains(plain.tools(), appTool) || strings.Contains(systemPrompt("acme", plain), "# Apps") {
		t.Fatal("an agent with no API keys was given message_app or told of apps")
	}
	keyed := plain
	keyed.APIKeys = []apiKey{{ID: "k1", Label: "a"}}
	if !strings.Contains(systemPrompt("acme", keyed), "# Apps") {
		t.Fatal("an agent with API keys is not told of apps")
	}
	other, _ := turnTools(keyed, job{ID: "j0"})
	if slices.Contains(other, appTool) || !slices.Contains(other, "message_slack") || !slices.Contains(other, "bash") {
		t.Fatalf("a message from no app: %v", other)
	}
	if got, refused := turnTools(keyed, job{ID: "j1", API: &apiRef{Key: "k1"}}); refused != "" || !slices.Equal(got, []string{appTool}) {
		t.Fatalf("an app's message: %v %q", got, refused)
	}
	denied := keyed
	denied.Denied = []string{appTool}
	if got, _ := turnTools(denied, job{ID: "j1", API: &apiRef{Key: "k1"}}); len(got) != 0 {
		t.Fatalf("an app's message, message_app taken away: %v", got)
	}
	if _, refused := turnTools(keyed, job{ID: "j3", API: &apiRef{Key: "gone"}}); refused == "" {
		t.Fatal("a revoked key's message was answered")
	}
}

// The server checks each call against the message the agent is on now, and the one the worker made it for.
func TestAToolCallIsBoundToTheMessageItWasMadeFor(t *testing.T) {
	c := persistent{Name: "ops", APIKeys: []apiKey{{ID: "k1"}}, Pending: []job{{ID: "app1", API: &apiRef{Key: "k1"}}, {ID: "slack1"}}, Turn: "app1"}
	switch {
	case c.mayCallNow(appTool, "app1") != "":
		t.Fatal("message_app refused while answering its app")
	case c.mayCallNow(appTool, "") == "":
		t.Fatal("message_app let through from a worker that names no message")
	case c.mayCallNow("list_agents", "app1") == "", c.mayCallNow("message_slack", "") == "", c.mayCallNow("list_agents", "") == "":
		// "" is a worker from before calls named their message: none of its calls run during an app's message.
		t.Fatal("another tool let through while answering an app")
	}
	// Revoked in the middle of the message: nothing more reaches the app.
	revoked := c
	revoked.APIKeys = nil
	if revoked.mayCallNow(appTool, "app1") == "" {
		t.Fatal("message_app let through after its key was revoked")
	}
	// The agent has moved on: a call made for the app's message, still in flight, does nothing, whatever the
	// tool, and message_app answers no app while the agent is on another message.
	c.Turn = "slack1"
	switch {
	case c.mayCallNow(appTool, "app1") == "", c.mayCallNow("message_slack", "app1") == "":
		t.Fatal("a call made for a message the agent finished was let through")
	case c.mayCallNow(appTool, "slack1") == "":
		t.Fatal("message_app let through outside an app's message")
	case c.mayCallNow("message_slack", "slack1") != "", c.mayCallNow("message_slack", "") != "":
		t.Fatal("a call for the message the agent is on was refused")
	}
	// A message the agent gave up on is off the record: a late call for it does nothing.
	c.Pending, c.Turn = c.Pending[1:], ""
	if c.mayCallNow(appTool, "app1") == "" {
		t.Fatal("a call for a message off the record was let through")
	}
}

// Messages are answered in the order they came in, whichever server took them: an app's message another
// server queued is not passed by one sent here after it.
func TestAMessageAnotherServerQueuedIsNotPassed(t *testing.T) {
	app, slack, late := job{ID: "app1", API: &apiRef{Key: "k1"}}, job{ID: "slack1"}, job{ID: "slack2"}
	got := inOrder([]job{app, slack}, []job{slack, late})
	ids := []string{}
	for _, j := range got {
		ids = append(ids, j.ID)
	}
	if !slices.Equal(ids, []string{"app1", "slack1", "slack2"}) {
		t.Fatalf("the queue is %v, want the app's message first, then those sent here", ids)
	}
}

// A conversation a revoked key left takes no place of the ones the agent's keys may have.
func TestARevokedKeysConversationsDoNotCount(t *testing.T) {
	st := apiState{Convs: map[string]*apiConv{"k1/a": {Key: "k1"}, "k1/b": {Key: "k1"}, "gone/c": {Key: "gone"}}}
	if n := st.count([]string{"k1", "k2"}); n != 2 {
		t.Fatalf("the live keys have %d conversations, want 2", n)
	}
}
