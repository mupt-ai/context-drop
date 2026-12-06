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

// builtinsWithout is the built-in tools' names but those that start with prefix.
func builtinsWithout(prefixes ...string) []string {
	return slices.DeleteFunc(builtinNames(), func(name string) bool {
		return slices.ContainsFunc(prefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) })
	})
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

// expect checks the tools listed now: every one but those that start with a prefix in absent, and a send
// that names the targets of Slack or Linear when they are connected, and only then.
func (c *connections) expect(when string, slackOn, linearOn bool) {
	c.t.Helper()
	var absent []string
	if !slackOn {
		absent = append(absent, "slack_")
	}
	if !linearOn {
		absent = append(absent, "linear_")
	}
	names, said := listed(c.t, c.s)
	if !slices.Equal(names, builtinsWithout(absent...)) {
		c.t.Fatalf("%s: tools %v", when, names)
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
	if !strings.Contains(said, "or Linear. To an agent") || !strings.Contains(said, "linear:ENG-123 comments on that issue. Their replies in that thread or DM, or later comments on that issue, come back") {
		t.Fatalf("send with both reads badly:\n%s", said)
	}

	c.disconnectSlack()
	c.expect("Linear connected", false, true)
	c.linear("uninstall")
	c.expect("neither connected again", false, false)

	// A server that can't be reached changes nothing: the last answer stands.
	c.hs.Close()
	c.expect("the server away, after it said neither", false, false)
	// With no answer yet, the tools are listed: an org that has them loses none to a slow start.
	c.s = &mcpServer{client: c.s.client}
	c.expect("the server away from the start", true, true)
	// Listing left the built-in tools as they were.
	for _, tool := range builtinTools {
		if tool["name"] == "send" && tool["description"].(string) != sendTool(true, true)["description"] {
			t.Fatalf("listing changed the built-in send: %q", tool["description"])
		}
	}
}

func TestAServerWithoutSlackOrLinearListsNeither(t *testing.T) {
	s, _ := joinOrgWith(t)
	c := &connections{t: t, s: s}
	c.expect("a server with neither", false, false)
}
