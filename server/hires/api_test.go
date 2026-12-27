package hires

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

// An agent no app has a key to is told nothing of apps, and has no message_app. One that has keys
// has it for an app's message, and for no other.
func TestOnlyAnAppsMessageGivesMessageApp(t *testing.T) {
	plain := hire{Name: "ops", Sandbox: true}
	if slices.Contains(plain.tools(), appTool) || strings.Contains(systemPrompt("acme", plain, false), "# Apps") {
		t.Fatal("an agent with no API keys was given message_app or told of apps")
	}
	keyed := plain
	keyed.APIKeys = []apiKey{{ID: "k1", Label: "a"}}
	if !strings.Contains(systemPrompt("acme", keyed, false), "# Apps") {
		t.Fatal("an agent with API keys is not told of apps")
	}
	other, _ := new(Ext).turnTools(t.Context(), "", keyed, job{ID: "j0"})
	if slices.Contains(other, appTool) || !slices.Contains(other, "list_agents") || !slices.Contains(other, "bash") {
		t.Fatalf("a message from no app: %v", other)
	}
	if got, refused := new(Ext).turnTools(t.Context(), "", keyed, job{ID: "j1", API: &apiRef{Key: "k1"}}); refused != "" || !slices.Contains(got, appTool) {
		t.Fatalf("an app's message: %v %q", got, refused)
	}
	denied := keyed
	denied.Denied = []string{appTool}
	if got, _ := new(Ext).turnTools(t.Context(), "", denied, job{ID: "j1", API: &apiRef{Key: "k1"}}); slices.Contains(got, appTool) {
		t.Fatalf("an app's message, message_app taken away: %v", got)
	}
	if _, refused := new(Ext).turnTools(t.Context(), "", keyed, job{ID: "j3", API: &apiRef{Key: "gone"}}); refused == "" {
		t.Fatal("a revoked key's message was answered")
	}
}

// The server checks each call against the message the agent is on now, and the one the worker made it for.
func TestAToolCallIsBoundToTheMessageItWasMadeFor(t *testing.T) {
	c := hire{Name: "ops", APIKeys: []apiKey{{ID: "k1"}}, Pending: []job{{ID: "app1", API: &apiRef{Key: "k1"}}, {ID: "msg1"}}, Turn: "app1"}
	switch {
	case c.mayCallNow(appTool, "app1") != "", c.mayCallNow("list_agents", "app1") != "", c.mayCallNow("message_ext", "") != "":
		t.Fatal("a call for the app's message the agent is on was refused")
	}
	// Revoked in the middle of the message: nothing more reaches the app.
	revoked := c
	revoked.APIKeys = nil
	if revoked.mayCallNow(appTool, "app1") == "" || revoked.mayCallNow("list_agents", "app1") == "" {
		t.Fatal("a tool let through after its key was revoked")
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

// An app's message gets every tool the agent was given, message_app included, and nothing it was not, and its
// heading says whose key it is and that the app is not them. Revoked, the next call is refused, whatever the tool.
func TestAKeyGivesItsAppsMessagesTheAgentsTools(t *testing.T) {
	c := hire{Name: "ops", Sandbox: true, Denied: []string{"send_keys"},
		APIKeys: []apiKey{{ID: "k1", Label: "terminal", By: "Ada", Tools: true}},
		Pending: []job{{ID: "app1", API: &apiRef{Key: "k1"}}}, Turn: "app1"}
	got, refused := new(Ext).turnTools(t.Context(), "", c, c.Pending[0])
	if refused != "" || !slices.Contains(got, appTool) || !slices.Contains(got, "list_agents") || !slices.Contains(got, "bash") || slices.Contains(got, "send_keys") {
		t.Fatalf("an app's message: %v %q", got, refused)
	}
	switch {
	case c.mayCallNow("list_agents", "app1") != "", c.mayCallNow("message_ext", "") != "", c.mayCallNow(appTool, "app1") != "":
		t.Fatal("an app's message was refused a tool the agent has")
	case c.mayCallNow("list_agents", "app2") == "":
		t.Fatal("a call made for another message was let through")
	}
	revoked := c
	revoked.APIKeys = nil
	if revoked.mayCallNow("list_agents", "app1") == "" || revoked.mayCallNow(appTool, "app1") == "" {
		t.Fatal("a revoked key's message kept a tool")
	}
	head := apiHeading(c.APIKeys[0], apiRef{Conversation: "tty"}, time.Now())
	if !strings.Contains(head, "Its key, from Ada, has your tools") || !strings.Contains(head, "It is an app, not Ada or anyone else") {
		t.Fatalf("the heading: %s", head)
	}
}

// A key stored without tools is from when keys only let an app be answered: it is gone once its hire is read,
// and never gains the tools.
func TestAStoredKeyWithoutToolsIsDropped(t *testing.T) {
	var c hire
	if err := json.Unmarshal([]byte(`{"name": "ops", "api_keys": [{"id": "old", "label": "billing"}, {"id": "k1", "label": "terminal", "tools": true}]}`), &c); err != nil {
		t.Fatal(err)
	}
	if len(c.APIKeys) != 1 || c.key("k1") == nil || c.key("old") != nil {
		t.Fatalf("the keys read: %+v", c.APIKeys)
	}
}
