package persistent

import (
	"slices"
	"strings"
	"testing"
	"time"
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
	if slices.Contains(other, appTool) || !slices.Contains(other, "list_agents") || !slices.Contains(other, "bash") {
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
	c := persistent{Name: "ops", APIKeys: []apiKey{{ID: "k1"}}, Pending: []job{{ID: "app1", API: &apiRef{Key: "k1"}}, {ID: "msg1"}}, Turn: "app1"}
	switch {
	case c.mayCallNow(appTool, "app1") != "":
		t.Fatal("message_app refused while answering its app")
	case c.mayCallNow(appTool, "") == "":
		t.Fatal("message_app let through from a worker that names no message")
	case c.mayCallNow("list_agents", "app1") == "", c.mayCallNow("message_ext", "") == "", c.mayCallNow("list_agents", "") == "":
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
	c.Turn = "msg1"
	switch {
	case c.mayCallNow(appTool, "app1") == "", c.mayCallNow("message_ext", "app1") == "":
		t.Fatal("a call made for a message the agent finished was let through")
	case c.mayCallNow(appTool, "msg1") == "":
		t.Fatal("message_app let through outside an app's message")
	case c.mayCallNow("message_ext", "msg1") != "", c.mayCallNow("message_ext", "") != "":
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
	app, first, late := job{ID: "app1", API: &apiRef{Key: "k1"}}, job{ID: "msg1"}, job{ID: "msg2"}
	got := inOrder([]job{app, first}, []job{first, late})
	ids := []string{}
	for _, j := range got {
		ids = append(ids, j.ID)
	}
	if !slices.Equal(ids, []string{"app1", "msg1", "msg2"}) {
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

// A key made now has the agent's tools: its app's messages get every tool the agent was given, message_app
// included, and nothing it was not, and the heading says whose key it is and that the app is not them. A key made
// before keys had the tools keeps message_app alone. Revoked, the next call is refused, whatever the tool.
func TestAKeyWithToolsGivesItsAppsMessagesTheAgentsTools(t *testing.T) {
	c := persistent{Name: "ops", Sandbox: true, Denied: []string{"send_keys"},
		APIKeys: []apiKey{{ID: "k1", Label: "terminal", By: "Ada", Tools: true}, {ID: "k2", Label: "billing"}},
		Pending: []job{{ID: "app1", API: &apiRef{Key: "k1"}}, {ID: "app2", API: &apiRef{Key: "k2"}}}, Turn: "app1"}
	got, refused := turnTools(c, c.Pending[0])
	if refused != "" || !slices.Contains(got, appTool) || !slices.Contains(got, "list_agents") || !slices.Contains(got, "bash") || slices.Contains(got, "send_keys") {
		t.Fatalf("a message with a key that has the tools: %v %q", got, refused)
	}
	if got, _ := turnTools(c, c.Pending[1]); !slices.Equal(got, []string{appTool}) {
		t.Fatalf("an older key's message: %v", got)
	}
	switch {
	case c.mayCallNow("list_agents", "app1") != "", c.mayCallNow("message_ext", "") != "", c.mayCallNow(appTool, "app1") != "":
		t.Fatal("a message with a key that has the tools was refused a tool the agent has")
	case c.mayCallNow(appTool, "") == "":
		t.Fatal("message_app let through from a worker that names no message")
	case c.mayCallNow("list_agents", "app2") == "":
		t.Fatal("a call made for another message was let through")
	}
	older := c
	older.Turn = "app2"
	if older.mayCallNow("list_agents", "app2") == "" || older.mayCallNow(appTool, "app2") != "" {
		t.Fatal("an older key's message got the agent's tools, or lost message_app")
	}
	revoked := c
	revoked.APIKeys = nil
	if revoked.mayCallNow("list_agents", "app1") == "" || revoked.mayCallNow(appTool, "app1") == "" {
		t.Fatal("a revoked key's message kept a tool")
	}
	head := apiHeading(c.APIKeys[0], apiRef{Conversation: "tty"}, time.Now())
	if !strings.Contains(head, "Its key, from Ada, has your tools") || !strings.Contains(head, "It is an app, not Ada or anyone else") {
		t.Fatalf("the heading of a key with the tools: %s", head)
	}
	if head := apiHeading(c.APIKeys[1], apiRef{Conversation: "x"}, time.Now()); strings.Contains(head, "tools") {
		t.Fatalf("an older key's heading: %s", head)
	}
}
