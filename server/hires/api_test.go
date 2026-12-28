package hires

import (
	"encoding/json"
	"slices"
	"testing"

	"contextdrop.dev/context-drop/core/requiretest"
)

// The HTTP tests exercise active keys. Exercise the race here: a tool request
// can outlive the input, its key, or both.
func TestAppCallAuthority(t *testing.T) {
	c := hire{Name: "ops", Sandbox: true, Denied: []string{"send_keys"},
		APIKeys: []apiKey{{ID: "k1", Tools: true}},
		Pending: []job{{ID: "app", API: &apiRef{Key: "k1"}}, {ID: "human"}}}
	turnTools := func(j job) []string {
		tools, refused := new(Ext).turnTools(t.Context(), "", c, j)
		requiretest.Equal(t, refused, "")
		return tools
	}
	tools := turnTools(c.Pending[0])
	requiretest.That(t, slices.Contains(tools, appTool) && slices.Contains(tools, "bash") && !slices.Contains(tools, "send_keys"), "app tool grants: %v", tools)
	tools = turnTools(c.Pending[1])
	requiretest.That(t, !slices.Contains(tools, appTool) && slices.Contains(tools, "bash"), "human tool grants: %v", tools)
	c.Denied = []string{appTool}
	requiretest.That(t, !slices.Contains(turnTools(c.Pending[0]), appTool), "an app's message got message_app, which was taken away")
	for _, tc := range []struct {
		active, tool string
		allow        bool
	}{
		{"app", appTool, true}, {"app", "list_agents", true},
		{"human", appTool, false}, {"human", "list_agents", true},
		{"", appTool, false},
	} {
		c.Turn = tc.active
		requiretest.That(t, (c.mayCallNow(tc.tool) == "") == tc.allow, "wrong tool authority: %+v", tc)
	}
	c.APIKeys = nil
	c.Turn = "app"
	for _, tool := range []string{appTool, "list_agents"} {
		requiretest.That(t, c.mayCallNow(tool) != "", "revoked key retained %s", tool)
	}
	_, refused := new(Ext).turnTools(t.Context(), "", c, c.Pending[0])
	requiretest.That(t, refused != "", "a revoked key's message was answered")
}

// A conversation a revoked key left takes no place of the ones the agent's keys may have.
func TestARevokedKeysConversationsDoNotCount(t *testing.T) {
	st := apiState{Convs: map[string]*apiConv{"k1/a": {Key: "k1"}, "k1/b": {Key: "k1"}, "gone/c": {Key: "gone"}}}
	requiretest.Equal(t, st.count([]string{"k1", "k2"}), 2)
}

// A key stored without tools is from when keys only let an app be answered: it is gone once its hire is read,
// and never gains the tools.
func TestAStoredKeyWithoutToolsIsDropped(t *testing.T) {
	var c hire
	requiretest.NoError(t, json.Unmarshal([]byte(`{"name": "ops", "api_keys": [{"id": "old", "label": "billing"}, {"id": "k1", "label": "terminal", "tools": true}]}`), &c))
	requiretest.That(t, len(c.APIKeys) == 1 && c.key("k1") != nil && c.key("old") == nil, "the keys read: %+v", c.APIKeys)
}
