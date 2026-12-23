package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/config"
	"contextdrop.dev/context-drop/internal/mods"
	"contextdrop.dev/context-drop/internal/pool"
)

func toolArgs(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestStopToolStopsWhatCdropStopWould(t *testing.T) {
	h := newCoordHost(t)
	srv := &mcpServer{client: pool.Client{Membership: pool.Membership{Machine: "laptop"}}}
	ctx := context.Background()
	// The session the server runs under is its own agent's: refused, as the command refuses it.
	if out, err := srv.call(ctx, "stop", toolArgs(t, map[string]any{"id": h.a})); err == nil || !strings.Contains(err.Error(), "own session") {
		t.Fatalf("stop of its own session = %q, %v", out, err)
	}
	// An agent on another machine is the org's to reach, and this machine is in none: nothing here is stopped.
	if _, err := srv.call(ctx, "stop", toolArgs(t, map[string]any{"id": "devbox/" + h.b})); err == nil || !strings.Contains(err.Error(), "devbox") || len(h.signals) != 0 {
		t.Fatalf("stop of another machine's agent: %v, signals %q", err, h.signals)
	}
	// One here is, named the way list names it.
	out, err := srv.call(ctx, "stop", toolArgs(t, map[string]any{"id": "laptop/" + h.b}))
	if err != nil || !strings.Contains(out, "stopped "+h.b) || strings.Join(h.signals, ",") != "terminated 43" {
		t.Fatalf("stop = %q, %v, signals %q", out, err, h.signals)
	}
}

func TestStopToolStopsTheCallerItselfAsMe(t *testing.T) {
	h := newCoordHost(t)
	ctx := context.Background()
	srv := &mcpServer{client: pool.Client{Membership: pool.Membership{Machine: "laptop"}}}
	pid := selfPID
	selfPID = func() int { return 1 }
	_, err := srv.call(ctx, "stop", toolArgs(t, map[string]any{"id": "me"}))
	selfPID = pid
	if err == nil {
		t.Fatal("stop me succeeded outside any agent session")
	}
	// A session no agent started for itself keeps the guard on its own session.
	if _, err := srv.call(ctx, "stop", toolArgs(t, map[string]any{"id": "me"})); err == nil || !strings.Contains(err.Error(), "own session") {
		t.Fatalf("stop me of a session nobody started for an agent: %v", err)
	}
	// One an agent started ends itself: its own pane is closed.
	h.startedFor(t, h.a, 42, "%1", "agent-ops/pi-1")
	h.onPoll = func(_ int, procs map[int]agents.Process) error {
		if slices.Contains(h.commands, "tmux kill-pane -t %1") {
			delete(procs, 42)
		}
		return nil
	}
	if out, err := srv.call(ctx, "stop", toolArgs(t, map[string]any{"id": "me"})); err != nil || !strings.Contains(out, "stopped "+h.a+" (closed tmux pane %1)") {
		t.Fatalf("stop me = %q, %v", out, err)
	}
	if len(h.signals) != 0 {
		t.Fatalf("signals = %q", h.signals)
	}
}

func TestUploadToolReturnsTheLinkAndLeavesTheClipboardAlone(t *testing.T) {
	useTempCLIConfig(t)
	var ttl string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ttl = r.Header.Get("X-TTL")
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprint(w, `{"id":"drop-1","url":"http://example.test/d/drop-1","expires_at":"2026-05-23T12:00:00Z","content_type":"text/plain","size":5}`)
	}))
	defer server.Close()
	// The person's config copies links to the clipboard; an agent's upload must not.
	if err := config.SaveCLIConfig(config.CLIConfig{Endpoint: server.URL, DefaultTTL: time.Hour, Clipboard: true}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "-report.txt") // a name that reads as a flag
	if err := os.WriteFile(file, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := &mcpServer{}
	out, err := srv.call(context.Background(), "upload", toolArgs(t, map[string]any{"path": file, "ttl": "2h"}))
	if err != nil || !strings.Contains(out, "http://example.test/d/drop-1") || !strings.Contains(out, "expires_at") || strings.Contains(out, "clipboard") {
		t.Fatalf("upload = %q, %v", out, err)
	}
	if ttl != "2h0m0s" {
		t.Fatalf("the server was asked for ttl %q, want two hours", ttl)
	}
	if _, err := srv.call(context.Background(), "upload", toolArgs(t, map[string]any{"path": file, "ttl": "soon"})); err == nil {
		t.Fatal("a ttl that is no duration was accepted")
	}
}

func TestStartToolTakesOnlyAHarness(t *testing.T) {
	srv := &mcpServer{}
	// The harness is the command's first argument: nothing that reads as a flag may ride in on it.
	for _, harness := range []string{"--share", "", "bash"} {
		if out, err := srv.call(context.Background(), "start", toolArgs(t, map[string]any{"harness": harness})); err == nil || !strings.Contains(err.Error(), "claude") {
			t.Fatalf("start %q = %q, %v", harness, out, err)
		}
	}
}

func TestAModSaysItIsTheOrgsAndWhatItCanUse(t *testing.T) {
	got := modAbout(mods.Summary{Name: "standup", Description: "Post the standup", Author: "laptop/cc-1a2b", Can: []string{"list", "slack"}})
	if want := "Org mod (by laptop/cc-1a2b; can use list, slack): Post the standup"; got != want {
		t.Fatalf("modAbout = %q, want %q", got, want)
	}
	if got := modAbout(mods.Summary{Name: "greet", Description: "Greets"}); got != "Org mod (can use nothing of the org's): Greets" {
		t.Fatalf("modAbout of a mod with no author or capability = %q", got)
	}
}

func TestAToolResultSaysWhichModsCameAndWentOnce(t *testing.T) {
	srv := &mcpServer{}
	if note := srv.modsNote(); note != "" {
		t.Fatalf("before the first look: %q", note)
	}
	greet := mods.Summary{Name: "greet", Description: "Greets", Author: "laptop"}
	lock := mods.Summary{Name: "lock", Description: "Locks a path", Author: "devbox", Can: []string{"kv"}}
	// A look before the harness has listed any tools is no baseline: what it lists is.
	srv.sawMods([]mods.Summary{greet})
	if note := srv.modsNote(); note != "" {
		t.Fatalf("before the harness listed its tools: %q", note)
	}
	srv.listedMods([]mods.Summary{greet, lock}, nil)
	if note := srv.modsNote(); note != "" {
		t.Fatalf("with nothing changed: %q", note)
	}
	// A mod named like a built-in tool is never a tool, so it is never news.
	louder := greet
	louder.Description = "Greets, loudly"
	standup := mods.Summary{Name: "standup", Description: "Post the standup", Author: "laptop/cc-1", Can: []string{"list", "slack"}}
	srv.sawMods([]mods.Summary{louder, standup, {Name: "list", Description: "shadowed"}})
	note := srv.modsNote()
	for _, want := range []string{
		"[context-drop] The org's mods changed",
		"Added, and now tools here: `standup` (by laptop/cc-1; can use list, slack): Post the standup.",
		"Changed: `greet` (by laptop; can use nothing of the org's): Greets, loudly.",
		"Removed, and no longer tools: `lock`.",
	} {
		if !strings.Contains(note, want) {
			t.Fatalf("note lacks %q:\n%s", want, note)
		}
	}
	if strings.Contains(note, "shadowed") {
		t.Fatalf("note names a mod no agent can call:\n%s", note)
	}
	// The harness lists the tools again when told they changed; that takes nothing from the news, and an
	// answer older than the watcher's last look does not pass for what the mods are now.
	srv.listedMods([]mods.Summary{greet, lock}, nil)
	if again := srv.modsNote(); again != "" {
		t.Fatalf("told twice: %q", again)
	}
	// A session whose first listing could not read the mods has none, so the first it sees are news.
	late := &mcpServer{}
	late.listedMods(nil, fmt.Errorf("offline"))
	late.sawMods([]mods.Summary{greet})
	if note := late.modsNote(); !strings.Contains(note, "Added, and now tools here: `greet`") {
		t.Fatalf("after a first listing that failed: %q", note)
	}
	// A mod that came and went between two tool calls is no news either.
	srv.sawMods([]mods.Summary{louder, standup, lock})
	srv.sawMods([]mods.Summary{louder, standup})
	if note := srv.modsNote(); note != "" {
		t.Fatalf("a mod deployed and removed again: %q", note)
	}
}

func TestMachinesToolSaysWhichMachinesAcceptStartsFromHere(t *testing.T) {
	rows := machineRows("laptop", []pool.MachineInfo{
		{Name: "devbox", Online: true, Agents: 2, Accept: pool.AcceptMine, Startable: true},
		{Name: "laptop", Startable: true},
		{Name: "mini"},
	})
	b, _ := json.Marshal(rows)
	want := `[{"accepts_messages_from":"mine","accepts_starts_from_here":true,"agents":2,"name":"devbox","online":true},` +
		`{"accepts_starts_from_here":true,"agents":0,"name":"laptop","online":false,"this_machine":true},` +
		`{"accepts_starts_from_here":false,"agents":0,"name":"mini","online":false}]`
	if string(b) != want {
		t.Fatalf("machines = %s\nwant      %s", b, want)
	}
}

// Every session reads its briefing, so it stays short: the instructions, tools, and skill say the rest.
func TestBriefingsStayAtThreeSentences(t *testing.T) {
	for name, text := range map[string]string{"briefingAbout": briefingAbout, "briefingTools": briefingTools} {
		if n := strings.Count(text, ". ") + 1; n > 3 {
			t.Errorf("%s is %d sentences, want at most 3:\n%s", name, n, text)
		}
	}
}

func TestStartToolTrustIsOptIn(t *testing.T) {
	for _, tool := range builtinTools {
		schema := tool["inputSchema"].(map[string]any)
		props, _ := schema["properties"].(map[string]any)
		trust, ok := props["trust"].(map[string]any)
		if tool["name"] != "start" {
			if ok {
				t.Errorf("%s unexpectedly takes trust", tool["name"])
			}
			continue
		}
		if trust["type"] != "boolean" || trust["default"] != false || slices.Contains(schema["required"].([]string), "trust") {
			t.Fatalf("start schema: %v", schema)
		}
		for _, guidance := range []string{mcpInstructions, tool["description"].(string)} {
			for _, term := range []string{"trust: true", "waiting_for_setup", "waiting_for_trust", "read", "peek"} {
				if !strings.Contains(guidance, term) {
					t.Errorf("missing %q in %s", term, guidance)
				}
			}
		}
	}
	srv := &mcpServer{}
	if _, err := srv.call(context.Background(), "start", json.RawMessage(`{"trust":"true"}`)); err == nil || !strings.Contains(strings.ToLower(err.Error()), "trust") {
		t.Errorf("non-boolean trust: %v", err)
	}
}

func TestJoinedUploadCommandAndTool(t *testing.T) {
	useTempCLIConfig(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/demo/drops" || r.Header.Get("Authorization") != "Bearer test" || r.Header.Get("X-Visibility") != "private" {
			t.Error("unscoped upload")
			w.WriteHeader(403)
			return
		}
		w.WriteHeader(201)
		fmt.Fprint(w, `{"visibility":"private","url":"https://example.invalid/file"}`)
	}))
	defer server.Close()
	if err := pool.SaveMembership(os.Getenv("CONTEXT_DROP_HOME"), pool.Membership{Org: "demo", Machine: "desk", Credential: "test", Server: server.URL}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "demo.txt")
	if err := os.WriteFile(file, []byte("demo"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := runCommand(ctx, newUploadCommand(), "--visibility=private", file); err != nil {
		t.Fatal(err)
	}
	if _, err := runCommand(ctx, newUploadCommand(), "--endpoint=https://example.invalid", file); err == nil {
		t.Fatal("accepted override")
	}
	if _, err := (&mcpServer{}).call(ctx, "upload", toolArgs(t, map[string]any{"path": file, "visibility": "private"})); err != nil {
		t.Fatal(err)
	}
}
