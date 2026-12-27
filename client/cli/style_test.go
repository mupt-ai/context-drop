package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/server/orgserver"
)

// sendAbout is what the MCP server's send tool says of itself now.
func sendAbout(t *testing.T) string {
	t.Helper()
	m, _ := membership()
	srv := &mcpServer{client: pool.Client{Membership: m}}
	for _, tool := range srv.tools(context.Background()) {
		if tool["name"] == "send" {
			return tool["description"].(string)
		}
	}
	t.Fatal("the MCP server has no send tool")
	return ""
}

func TestStyleSaysHowAgentsWriteToPeople(t *testing.T) {
	t.Setenv("CONTEXT_DROP_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	store, err := orgserver.OpenStore(filepath.Join(t.TempDir(), "orgs.json"))
	if err != nil {
		t.Fatal(err)
	}
	token, _ := store.CreateOrg("acme")
	mux := http.NewServeMux()
	orgserver.New(store, "", nil).Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	if _, _, err := executeRoot(t, "join", "--server", hs.URL, "--name", "laptop", "--no-daemon", "--no-agents", token); err != nil {
		t.Fatal(err)
	}

	// An org that hasn't said: agents are told the default, and `style` prints it.
	out, said, err := executeRoot(t, "people", "style")
	if err != nil || strings.TrimSpace(out) != pool.DefaultStyle || !strings.Contains(said, "hasn't said") {
		t.Fatalf("style in an org that hasn't said: %q, %q, %v", out, said, err)
	}
	var builtin any
	for _, tool := range builtinTools {
		if tool["name"] == "send" {
			builtin = tool["description"]
		}
	}
	plain := sendAbout(t)
	if !strings.HasSuffix(plain, pool.DefaultStyle) {
		t.Fatalf("send, in an org that hasn't said, ends: %q", plain[max(0, len(plain)-120):])
	}

	if _, _, err := executeRoot(t, "people", "style", "Two sentences.", "No headers."); err != nil {
		t.Fatal(err)
	}
	if out, _, err := executeRoot(t, "people", "style"); err != nil || strings.TrimSpace(out) != "Two sentences. No headers." {
		t.Fatalf("style after setting it: %q, %v", out, err)
	}
	// The org's words take the default's place in the tool, and the rest of the tool stays.
	about := sendAbout(t)
	if !strings.HasSuffix(about, pool.StyleNote("Two sentences. No headers.")) || strings.Contains(about, pool.DefaultStyle) ||
		!strings.HasPrefix(about, strings.TrimSuffix(plain, pool.DefaultStyle)) {
		t.Fatalf("send, in an org with a style: %q", about)
	}
	// The list every harness's rules are written from is as it was.
	for _, tool := range builtinTools {
		if tool["name"] == "send" && tool["description"] != builtin {
			t.Fatalf("listing the tools changed the built-in send: %q", tool["description"])
		}
	}

	for _, bad := range [][]string{{"people", "style", ""}, {"people", "style", "--reset", "Loud."}, {"people", "style", strings.Repeat("x", pool.StyleMax+1)}} {
		if _, _, err := executeRoot(t, bad...); err == nil {
			t.Errorf("%q should fail", bad[2:])
		}
	}
	if _, _, err := executeRoot(t, "people", "style", "--reset"); err != nil {
		t.Fatal(err)
	}
	if got := sendAbout(t); got != plain {
		t.Fatalf("send after a reset: %q", got)
	}
}
