package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/extensions/linear"
	"contextdrop.dev/context-drop/internal/orgserver"
	"contextdrop.dev/context-drop/internal/pool"
)

// joinOrgWith starts a server with these extensions, joins this machine to it as laptop, and returns
// an MCP server for it and the org server, to close.
func joinOrgWith(t *testing.T, exts ...extensions.Extension) (*mcpServer, *httptest.Server) {
	t.Helper()
	t.Setenv("CONTEXT_DROP_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	store, err := orgserver.OpenStore(filepath.Join(t.TempDir(), "orgs.json"))
	if err != nil {
		t.Fatal(err)
	}
	store.SetSealKey("token-key")
	token, _ := store.CreateOrg("acme")
	srv := orgserver.New(store, "", nil)
	srv.Extensions = exts
	mux := http.NewServeMux()
	srv.Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	if _, _, err := executeRoot(t, "join", "--server", hs.URL, "--name", "laptop", "--no-daemon", "--no-agents", token); err != nil {
		t.Fatal(err)
	}
	m, _ := membership()
	return &mcpServer{client: pool.Client{Membership: m}}, hs
}

// listed is the names of the tools the MCP server lists now, and everything it says of them.
func listed(t *testing.T, s *mcpServer) (names []string, said string) {
	t.Helper()
	tools := s.tools(context.Background())
	for _, tool := range tools {
		names = append(names, tool["name"].(string))
	}
	raw, _ := json.Marshal(tools)
	return names, string(raw)
}

func linearTools() []string {
	return slices.DeleteFunc(builtinNames(), func(name string) bool { return !strings.HasPrefix(name, "linear_") })
}

func TestLinearToolsAreListedOnlyWhileTheOrgIsConnected(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"viewer": map[string]any{"id": "u-bot", "name": "Ops Bot"}, "organization": map[string]any{"id": "lin-org", "name": "Acme"},
			"webhookCreate": map[string]any{"success": true, "webhook": map[string]any{"id": "hook-1"}},
			"webhookDelete": map[string]any{"success": true}}})
	}))
	t.Cleanup(api.Close)
	s, hs := joinOrgWith(t, &linear.Ext{API: api.URL})
	if len(linearTools()) != 7 {
		t.Fatalf("the Linear tools are %v", linearTools())
	}
	without := slices.DeleteFunc(builtinNames(), func(name string) bool { return strings.HasPrefix(name, "linear_") })

	// Not connected: no Linear tool, and nothing listed speaks of Linear.
	names, said := listed(t, s)
	if !slices.Equal(names, without) || strings.Contains(strings.ToLower(said), "linear") {
		t.Fatalf("before Linear is connected: %v\n%s", names, said)
	}
	if !strings.Contains(said, "slack:CHANNEL/TS (a thread). Their replies in that thread or DM come back to you") ||
		!strings.Contains(said, "or slack:CHANNEL/TS\"") || !strings.Contains(said, "(Slack mrkdwn for people)") {
		t.Fatalf("send without Linear reads badly:\n%s", said)
	}

	if out, stderr, err := executeRoot(t, "linear", "install", "--key", "lin_api_x"); err != nil {
		t.Fatalf("linear install: %v\n%s%s", err, out, stderr)
	}
	names, said = listed(t, s)
	if !slices.Equal(names, builtinNames()) || !strings.Contains(said, "linear:ENG-123 comments on that issue") {
		t.Fatalf("once Linear is connected: %v\n%s", names, said)
	}

	if out, stderr, err := executeRoot(t, "linear", "uninstall"); err != nil {
		t.Fatalf("linear uninstall: %v\n%s%s", err, out, stderr)
	}
	if names, _ = listed(t, s); !slices.Equal(names, without) {
		t.Fatalf("after Linear is disconnected: %v", names)
	}

	// A server that can't be reached changes nothing: the last answer stands.
	hs.Close()
	if names, _ = listed(t, s); !slices.Equal(names, without) {
		t.Fatalf("with the server away, after it said not connected: %v", names)
	}
	// With no answer yet, the tools are listed: an org that has them loses none to a slow start.
	fresh := &mcpServer{client: s.client}
	if names, _ = listed(t, fresh); !slices.Equal(names, builtinNames()) {
		t.Fatalf("with the server away from the start: %v", names)
	}
	// Listing left the built-in tools as they were.
	for _, tool := range builtinTools {
		if tool["name"] == "send" && !strings.Contains(tool["description"].(string), sendLinearTarget) {
			t.Fatalf("listing changed the built-in send: %q", tool["description"])
		}
	}
}

func TestAServerWithoutLinearListsNoLinearTools(t *testing.T) {
	s, _ := joinOrgWith(t)
	if names, said := listed(t, s); slices.ContainsFunc(names, func(n string) bool { return strings.HasPrefix(n, "linear_") }) ||
		strings.Contains(strings.ToLower(said), "linear") {
		t.Fatalf("a server with no Linear lists %v\n%s", names, said)
	}
}
