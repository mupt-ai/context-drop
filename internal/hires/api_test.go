package hires

import (
	"slices"
	"testing"

	"contextdrop.dev/context-drop/internal/require"
)

// The HTTP tests exercise active keys. Exercise the race here: a tool request
// can outlive the input, its key, or both. A legacy caller omits the turn ID.
func TestAppCallAuthority(t *testing.T) {
	c := hire{Name: "ops", Sandbox: true, Denied: []string{"send_keys"},
		APIKeys: []apiKey{{ID: "new", Tools: true}, {ID: "old"}},
		Pending: []job{{ID: "a", API: &apiRef{Key: "new"}}, {ID: "b", API: &apiRef{Key: "old"}}, {ID: "human"}}}
	tools, refused := turnTools(c, c.Pending[0])
	require.Equal(t, refused, "")
	require.That(t, slices.Contains(tools, "bash") && !slices.Contains(tools, "send_keys"), "app tool grants: %v", tools)
	c.Denied = []string{appTool}
	tools, _ = turnTools(c, c.Pending[1])
	require.Equal(t, len(tools), 0)
	for _, tc := range []struct {
		active, called, tool string
		allow                bool
	}{
		{"a", "a", appTool, true}, {"a", "", appTool, false}, {"a", "", "list_agents", true},
		{"a", "b", "list_agents", false}, {"b", "", appTool, false}, {"b", "", "list_agents", false},
		{"human", "a", appTool, false}, {"human", "a", "list_agents", false}, {"human", "", "list_agents", true},
		{"", "a", appTool, false},
	} {
		c.Turn = tc.active
		require.That(t, (c.mayCallNow(tc.tool, tc.called) == "") == tc.allow, "wrong tool authority: %+v", tc)
	}
	c.APIKeys = nil
	c.Turn = "a"
	for _, tool := range []string{appTool, "list_agents"} {
		require.That(t, c.mayCallNow(tool, "a") != "", "revoked key retained %s", tool)
	}
}

// A conversation a revoked key left takes no place of the ones the agent's keys may have.
func TestARevokedKeysConversationsDoNotCount(t *testing.T) {
	st := apiState{Convs: map[string]*apiConv{"k1/a": {Key: "k1"}, "k1/b": {Key: "k1"}, "gone/c": {Key: "gone"}}}
	require.Equal(t, st.count([]string{"k1", "k2"}), 2)
}
