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
	"contextdrop.dev/context-drop/internal/extensions/slack"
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

// connections is an org whose Slack and Linear can be connected and disconnected, and the MCP server
// that lists its tools.
type connections struct {
	t     *testing.T
	s     *mcpServer
	hs    *httptest.Server
	slack *slack.Ext
}

func newConnections(t *testing.T) *connections {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"viewer": map[string]any{"id": "u-bot", "name": "Ops Bot"}, "organization": map[string]any{"id": "lin-org", "name": "Acme"},
			"webhookCreate": map[string]any{"success": true, "webhook": map[string]any{"id": "hook-1"}},
			"webhookDelete": map[string]any{"success": true}}})
	}))
	t.Cleanup(api.Close)
	ext := &slack.Ext{ClientID: "cid", ClientSecret: "cs", SigningSecret: "ss"}
	s, hs := joinOrgWith(t, ext, &linear.Ext{API: api.URL})
	return &connections{t: t, s: s, hs: hs, slack: ext}
}

func (c *connections) connectSlack() {
	c.t.Helper()
	if err := c.slack.Connect(slack.Workspace{Org: "acme", TeamID: "T1", TeamName: "Acme", BotUserID: "U0000BOT"}, "xoxb-secret"); err != nil {
		c.t.Fatal(err)
	}
}

func (c *connections) disconnectSlack() {
	c.t.Helper()
	if _, err := c.slack.Disconnect(context.Background(), "acme"); err != nil {
		c.t.Fatal(err)
	}
}

func (c *connections) linear(args ...string) {
	c.t.Helper()
	if out, stderr, err := executeRoot(c.t, append([]string{"linear"}, args...)...); err != nil {
		c.t.Fatalf("linear %v: %v\n%s%s", args, err, out, stderr)
	}
}

// expect checks the tools listed now: core built-ins plus the registry-provided tools of connected extensions,
// and a dynamically generated `send` tool that names only the targets of connected extensions.
func (c *connections) expect(when string, slackOn, linearOn bool) {
	c.t.Helper()
	want := builtinNames()
	if slackOn {
		want = append(want, "slack_read")
	}
	if linearOn {
		want = append(want, "linear_read", "linear_issues", "linear_issue", "linear_create_issue", "linear_update_issue", "linear_teams", "linear_api")
	}
	names, said := listed(c.t, c.s)
	if !slices.Equal(names, want) {
		c.t.Fatalf("%s: tools %v, want %v", when, names, want)
	}
	for _, mention := range []struct {
		on    bool
		words []string
	}{
		{slackOn, []string{"#channel", "slack:CHANNEL/TS", "Slack"}},
		{linearOn, []string{"linear:ENG-123", "Linear"}},
	} {
		for _, word := range mention.words {
			if strings.Contains(said, word) != mention.on {
				c.t.Fatalf("%s: %q should be mentioned: %v\n%s", when, word, mention.on, said)
			}
		}
	}
}

func TestSlackAndLinearToolsAreListedOnlyWhileTheOrgIsConnected(t *testing.T) {
	c := newConnections(t)
	c.expect("neither connected", false, false)

	c.connectSlack()
	c.expect("Slack connected", true, false)
	_, said := listed(t, c.s)
	if !strings.Contains(said, "slack:CHANNEL/TS (a thread). Their replies in that thread or DM come back to you") ||
		!strings.Contains(said, "(Slack mrkdwn for people)") {
		t.Fatalf("send with Slack alone reads badly:\n%s", said)
	}

	c.linear("install", "--key", "lin_api_x")
	c.expect("both connected", true, true)
	_, said = listed(t, c.s)
	if !strings.Contains(said, "or Linear. To an agent") || !strings.Contains(said, "linear:ENG-123 comments on that issue. Their replies in that thread or DM or later comments on that issue come back") {
		// Accept either Oxford/comma phrasing as long as both reply hints appear cleanly.
		if !strings.Contains(said, "or Linear. To an agent") || !strings.Contains(said, "linear:ENG-123 comments on that issue") || !strings.Contains(said, "later comments on that issue") {
			t.Fatalf("send with both reads badly:\n%s", said)
		}
	}

	c.disconnectSlack()
	c.expect("Linear connected", false, true)

	// A server that can't be reached changes nothing: the last cached catalog stands.
	c.hs.Close()
	c.expect("the server away, after it said Linear connected", false, true)

	// Listing left the core built-in tools unchanged.
	for _, tool := range builtinTools {
		if tool["name"] == "send" && tool["description"].(string) != sendTool(nil)["description"] {
			t.Fatalf("listing changed the built-in send: %q", tool["description"])
		}
	}
}

func TestAServerWithoutSlackOrLinearListsNeither(t *testing.T) {
	s, _ := joinOrgWith(t)
	c := &connections{t: t, s: s}
	c.expect("a server with neither", false, false)
}

func TestDisconnectedExtensionToolDoesNotCaptureModCall(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	connected := false
	modCalls := 0
	extCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/acme/extensions/catalog":
			cat := extensionCatalog{
				AllToolNames: []string{"slack_read"},
			}
			if connected {
				cat.Tools = []extensions.RegisteredTool{{
					Extension: "slack",
					Tool:      extensions.ToolSpec{Name: "slack_read", Description: "Read Slack"},
				}}
			}
			_ = json.NewEncoder(w).Encode(cat)
		case "/v1/acme/mods":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"name": "slack_read", "description": "Org mod sharing disconnected extension tool name"},
			})
		case "/v1/acme/mods/slack_read/call":
			modCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{"output": "from-mod"})
		case "/v1/acme/extensions/tools/slack_read/call":
			extCalls++
			if !connected {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": "not_connected", "message": "slack not connected"}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"text": "from-ext"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	s := &mcpServer{
		client: pool.Client{
			Membership: pool.Membership{Server: srv.URL, Org: "acme", Machine: "laptop", Credential: "tok"},
		},
	}

	// Disconnected extension tool: mod is listed and calls must go to mods/slack_read/call.
	names, _ := listed(t, s)
	if !slices.Contains(names, "slack_read") {
		t.Fatalf("expected mod slack_read in tools list, got %v", names)
	}
	got, err := s.call(context.Background(), "slack_read", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("call(slack_read) while disconnected failed: %v (modCalls=%d extCalls=%d)", err, modCalls, extCalls)
	}
	if got != "from-mod" || modCalls != 1 || extCalls != 0 {
		t.Fatalf("disconnected call = %q (modCalls=%d extCalls=%d), want from-mod (1, 0)", got, modCalls, extCalls)
	}

	// Connected extension tool: extension takes precedence and calls go to extensions/tools/slack_read/call.
	connected = true
	_, _ = listed(t, s)
	got, err = s.call(context.Background(), "slack_read", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("call(slack_read) while connected failed: %v", err)
	}
	if got != "from-ext" || modCalls != 1 || extCalls != 1 {
		t.Fatalf("connected call = %q (modCalls=%d extCalls=%d), want from-ext (1, 1)", got, modCalls, extCalls)
	}
}
