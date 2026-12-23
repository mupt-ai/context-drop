package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/orgserver"
	"contextdrop.dev/context-drop/internal/pool"
)

type fakeExt struct {
	name     string
	manifest extensionapi.Manifest

	mu        sync.Mutex
	connected bool
}

func (f *fakeExt) Name() string                                     { return f.name }
func (f *fakeExt) Register(*http.ServeMux, extensionapi.Host) error { return nil }
func (f *fakeExt) Owns(target string) bool                          { return strings.HasPrefix(target, f.name+":") }
func (f *fakeExt) Manifest() extensionapi.Manifest                  { return f.manifest }
func (f *fakeExt) Send(_ context.Context, _ extensionapi.Caller, target, _, _, _ string) (extensionapi.SendResult, *extensionapi.Error) {
	return extensionapi.SendResult{ID: target, Via: f.name}, nil
}
func (f *fakeExt) Summary(_ context.Context, _ string) extensionapi.Summary {
	f.mu.Lock()
	conn := f.connected
	f.mu.Unlock()
	return extensionapi.Summary{Name: f.name, Title: f.manifest.Title, Connected: conn}
}
func (f *fakeExt) setConnected(on bool) {
	f.mu.Lock()
	f.connected = on
	f.mu.Unlock()
}
func (f *fakeExt) HandleCommand(_ context.Context, req extensionapi.CommandRequest) (extensionapi.CommandResponse, error) {
	if len(req.Command) == 1 && req.Command[0] == "connect" {
		f.setConnected(true)
		return extensionapi.CommandResponse{
			Steps: []extensionapi.CommandStep{{Kind: extensionapi.StepText, Text: "connected " + f.name}},
			Done:  true,
		}, nil
	}
	return extensionapi.CommandResponse{
		Steps: []extensionapi.CommandStep{{Kind: extensionapi.StepText, Text: "ok"}},
		Done:  true,
	}, nil
}

// joinOrgWith starts a server with these extensions, joins this machine to it as laptop, and returns
// an MCP server for it and the org server, to close.
func joinOrgWith(t *testing.T, exts ...extensionapi.Extension) (*mcpServer, *httptest.Server) {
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

type connections struct {
	t       *testing.T
	s       *mcpServer
	hs      *httptest.Server
	chat    *fakeExt
	tracker *fakeExt
}

func newConnections(t *testing.T) *connections {
	chat := &fakeExt{
		name: "chat",
		manifest: extensionapi.Manifest{
			Name:    "chat",
			Version: "1.0.0",
			Title:   "TeamChat",
			Targets: []extensionapi.TargetSpec{
				{Prefix: "#", Example: "#channel"},
				{Prefix: "chat:", Example: "chat:ROOM/TS"},
			},
			SendWording: &extensionapi.SendWording{
				Place:      "TeamChat",
				Usage:      "on TeamChat, use #channel or chat:ROOM/TS (a thread)",
				TargetHint: "people on TeamChat: #channel or chat:ROOM/TS",
				ReplyHint:  "their replies in that thread",
				Format:     "TeamChat markup",
			},
			Tools: []extensionapi.ToolSpec{
				{Name: "chat_read", Description: "Read TeamChat messages", Audience: []extensionapi.ToolAudience{extensionapi.AudienceAgents}},
			},
			Commands: []extensionapi.CommandSpec{
				{Name: "connect", Short: "Connect TeamChat"},
			},
		},
	}
	tracker := &fakeExt{
		name: "tracker",
		manifest: extensionapi.Manifest{
			Name:    "tracker",
			Version: "1.0.0",
			Title:   "IssueTracker",
			Targets: []extensionapi.TargetSpec{
				{Prefix: "tracker:", Example: "tracker:BUG-123"},
			},
			SendWording: &extensionapi.SendWording{
				Place:      "IssueTracker",
				Usage:      "tracker:BUG-123 comments on that issue",
				TargetHint: "tracker:BUG-123",
				ReplyHint:  "later comments on that issue",
				Format:     "markdown",
			},
			Tools: []extensionapi.ToolSpec{
				{Name: "tracker_read", Description: "Read issue", Audience: []extensionapi.ToolAudience{extensionapi.AudienceAgents}},
				{Name: "tracker_issues", Description: "List issues", Audience: []extensionapi.ToolAudience{extensionapi.AudienceAgents}},
			},
			Commands: []extensionapi.CommandSpec{
				{Name: "connect", Short: "Connect IssueTracker"},
			},
		},
	}
	s, hs := joinOrgWith(t, chat, tracker)
	return &connections{t: t, s: s, hs: hs, chat: chat, tracker: tracker}
}

func (c *connections) expect(when string, chatOn, trackerOn bool) {
	c.t.Helper()
	want := builtinNames()
	if chatOn {
		want = append(want, "chat_read")
	}
	if trackerOn {
		want = append(want, "tracker_read", "tracker_issues")
	}
	names, said := listed(c.t, c.s)
	if !slices.Equal(names, want) {
		c.t.Fatalf("%s: tools %v, want %v", when, names, want)
	}
	for _, mention := range []struct {
		on    bool
		words []string
	}{
		{chatOn, []string{"#channel", "chat:ROOM/TS", "TeamChat"}},
		{trackerOn, []string{"tracker:BUG-123", "IssueTracker"}},
	} {
		for _, word := range mention.words {
			if strings.Contains(said, word) != mention.on {
				c.t.Fatalf("%s: %q should be mentioned: %v\n%s", when, word, mention.on, said)
			}
		}
	}
}

func TestExtensionToolsAreListedOnlyWhileTheOrgIsConnected(t *testing.T) {
	c := newConnections(t)
	c.expect("neither connected", false, false)

	c.chat.setConnected(true)
	c.expect("TeamChat connected", true, false)
	_, said := listed(t, c.s)
	if !strings.Contains(said, "chat:ROOM/TS (a thread). Their replies in that thread come back to you") ||
		!strings.Contains(said, "(TeamChat markup for people)") {
		t.Fatalf("send with TeamChat alone reads badly:\n%s", said)
	}

	// Connect tracker via the dynamic top-level CLI command dispatch (`cdrop tracker connect`).
	root := NewRootCommand(BuildInfo{})
	rewritten := CommandArgs(root, []string{"tracker", "connect"})
	if out, stderr, err := executeRoot(t, rewritten...); err != nil || !strings.Contains(out, "connected tracker") {
		t.Fatalf("dynamic command dispatch: out=%q stderr=%q err=%v", out, stderr, err)
	}
	c.expect("both connected", true, true)
	_, said = listed(t, c.s)
	if !strings.Contains(said, "or IssueTracker. To an agent") || !strings.Contains(said, "tracker:BUG-123 comments on that issue") || !strings.Contains(said, "later comments on that issue") {
		t.Fatalf("send with both reads badly:\n%s", said)
	}

	c.chat.setConnected(false)
	c.expect("IssueTracker connected", false, true)

	// A server that can't be reached changes nothing: the last cached catalog stands.
	c.hs.Close()
	c.expect("the server away, after it said IssueTracker connected", false, true)

	// Listing left the core built-in tools unchanged.
	for _, tool := range builtinTools {
		if tool["name"] == "send" && tool["description"].(string) != sendTool(nil)["description"] {
			t.Fatalf("listing changed the built-in send: %q", tool["description"])
		}
	}
}

func TestAServerWithoutExtensionsListsOnlyBuiltins(t *testing.T) {
	s, _ := joinOrgWith(t)
	c := &connections{t: t, s: s}
	c.expect("a server with no extensions", false, false)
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
				AllToolNames: []string{"chat_read"},
			}
			if connected {
				cat.Tools = []extensionapi.RegisteredTool{{
					Extension: "chat",
					Tool:      extensionapi.ToolSpec{Name: "chat_read", Description: "Read TeamChat"},
				}}
			}
			_ = json.NewEncoder(w).Encode(cat)
		case "/v1/acme/mods":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"name": "chat_read", "description": "Org mod sharing disconnected extension tool name"},
			})
		case "/v1/acme/mods/chat_read/call":
			modCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{"output": "from-mod"})
		case "/v1/acme/extensions/tools/chat_read/call":
			extCalls++
			if !connected {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": "not_connected", "message": "chat not connected"}})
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

	// Disconnected extension tool: mod is listed and calls must go to mods/chat_read/call.
	names, _ := listed(t, s)
	if !slices.Contains(names, "chat_read") {
		t.Fatalf("expected mod chat_read in tools list, got %v", names)
	}
	got, err := s.call(context.Background(), "chat_read", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("call(chat_read) while disconnected failed: %v (modCalls=%d extCalls=%d)", err, modCalls, extCalls)
	}
	if got != "from-mod" || modCalls != 1 || extCalls != 0 {
		t.Fatalf("disconnected call = %q (modCalls=%d extCalls=%d), want from-mod (1, 0)", got, modCalls, extCalls)
	}

	// Connected extension tool: extension takes precedence and calls go to extensions/tools/chat_read/call.
	connected = true
	_, _ = listed(t, s)
	got, err = s.call(context.Background(), "chat_read", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("call(chat_read) while connected failed: %v", err)
	}
	if got != "from-ext" || modCalls != 1 || extCalls != 1 {
		t.Fatalf("connected call = %q (modCalls=%d extCalls=%d), want from-ext (1, 1)", got, modCalls, extCalls)
	}
}
