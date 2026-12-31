package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/agents"
)

// fakePiHost stages one Pi session without the Context Drop extension, running
// in herdr pane w9N:p2, and records every command the CLI runs. messages are
// its transcript's message rows, a short exchange when none are given.
func fakePiHost(t *testing.T, messages ...string) *[]string {
	t.Helper()
	home := t.TempDir()
	sessionDir := filepath.Join(home, ".pi", "agent", "sessions", "--work-m--")
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(sessionDir, "2026-11-03T05-00-00-pi-m.jsonl")
	if len(messages) == 0 {
		messages = []string{
			`{"type":"message","timestamp":"2026-11-03T05:00:01Z","message":{"role":"user","content":"hello there"}}`,
			`{"type":"message","timestamp":"2026-11-03T05:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"hi!"}]}}`,
		}
	}
	rows := append([]string{`{"type":"session","id":"pi-m-1","cwd":"/work/m"}`}, messages...)
	if err := os.WriteFile(file, []byte(strings.Join(rows, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var commands []string
	var mu sync.Mutex // Locate reads the multiplexers concurrently
	oldEnv, oldProviders := newEnv, allProviders
	t.Cleanup(func() { newEnv, allProviders = oldEnv, oldProviders })
	allProviders = func() []agents.Provider { return agents.Providers() }
	newEnv = func() (*agents.Env, error) {
		return &agents.Env{
			Home: home,
			Run: func(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
				mu.Lock()
				commands = append(commands, strings.Join(append([]string{name}, args...), " "))
				mu.Unlock()
				switch {
				case name == "herdr" && args[0] == "pane" && args[1] == "list":
					return []byte(`{"result":{"panes":[{"pane_id":"w9N:p2"}]}}`), nil
				case name == "herdr" && args[0] == "pane" && args[1] == "process-info":
					return []byte(`{"result":{"process_info":{"shell_pid":7,"foreground_processes":[{"pid":42}]}}}`), nil
				case name == "tmux":
					return nil, os.ErrNotExist
				}
				return nil, nil
			},
			Processes: func(context.Context) (map[int]agents.Process, error) {
				return map[int]agents.Process{42: {PID: 42, TTY: "/dev/ttys004", Command: "pi", Start: time.Now().Add(-time.Hour)}}, nil
			},
			OpenFiles: func(context.Context, []string) (map[string][]int, error) { return nil, nil },
			Cwds:      func(context.Context, []int) (map[int]string, error) { return map[int]string{42: "/work/m"}, nil },
			Getenv: func(k string) string {
				if k == "CONTEXT_DROP_HOME" {
					return filepath.Join(home, ".context-drop")
				}
				return ""
			},
		}, nil
	}
	return &commands
}

func TestListReadAndSend(t *testing.T) {
	commands := fakePiHost(t)
	id := agentapi.MakeID(agentapi.Pi, "pi-m-1")

	stdout, _, err := executeRoot(t, "list", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var listed []agents.Session
	if err := json.Unmarshal([]byte(stdout), &listed); err != nil || len(listed) != 1 || listed[0].ID != id || listed[0].Cwd != "/work/m" ||
		listed[0].Delivery != "herdr pane w9N:p2" {
		t.Fatalf("list = %s (%v)", stdout, err)
	}

	stdout, _, err = executeRoot(t, "read", id)
	if err != nil || !strings.Contains(stdout, "hello there") || !strings.Contains(stdout, "hi!") {
		t.Fatalf("read = %q, %v", stdout, err)
	}

	_, stderr, err := executeRoot(t, "send", id, "run", "the", "tests")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr, "sent to "+id+" via herdr pane w9N:p2") {
		t.Fatalf("stderr = %q", stderr)
	}
	joined := strings.Join(*commands, "\n")
	if !strings.Contains(joined, "herdr pane send-text w9N:p2 \x1b[200~run the tests\x1b[201~") || !strings.Contains(joined, "herdr pane send-keys w9N:p2 enter") {
		t.Fatalf("commands = %s", joined)
	}

	if _, _, err := executeRoot(t, "send", "pi-nope", "hi"); err == nil {
		t.Fatal("unknown target accepted")
	}
}

func TestReadShowsWhatABusyAgentIsDoing(t *testing.T) {
	msg := func(minute int, role, content string) string {
		return fmt.Sprintf(`{"type":"message","timestamp":"2026-11-03T05:%02d:00Z","message":{"role":%q,"content":%s}}`, minute, role, content)
	}
	call := func(minute int, id, command string) string {
		return msg(minute, "assistant", fmt.Sprintf(`[{"type":"toolCall","id":%q,"name":"bash","arguments":{"command":%q}}]`, id, command))
	}
	rows := []string{
		msg(1, "user", `"fix the lint"`),
		call(2, "c1", "make lint"),
		msg(3, "assistant", `[{"type":"text","text":"Lint is clean."}]`),
		msg(4, "user", `"now run the tests"`),
	}
	for i := 1; i <= 6; i++ {
		rows = append(rows, call(4+i, fmt.Sprintf("t%d", i), fmt.Sprintf("go test ./pkg%d", i)))
		if i < 6 { // the last call is still running
			rows = append(rows, fmt.Sprintf(`{"type":"message","message":{"role":"toolResult","toolCallId":"t%d","isError":%t,"content":[{"type":"text","text":"result %d"}]}}`, i, i == 5, i))
		}
	}
	fakePiHost(t, rows...)
	id := agentapi.MakeID(agentapi.Pi, "pi-m-1")

	stdout, _, err := executeRoot(t, "read", id, "-n", "2")
	if err != nil {
		t.Fatal(err)
	}
	// The run is stamped with its first call, though only the last four are listed.
	started := "6 tool calls · " + time.Date(2026, 11, 3, 5, 5, 0, 0, time.UTC).Local().Format("Jan 2 15:04")
	for _, want := range []string{id + " · pi", "Lint is clean.", "now run the tests", started, "… 2 earlier",
		"bash: go test ./pkg3  → result 3", "bash: go test ./pkg5  ✗ result 5", "bash: go test ./pkg6\n"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("read -n 2 lacks %q:\n%s", want, stdout)
		}
	}
	for _, gone := range []string{"fix the lint", "make lint", "pkg2"} {
		if strings.Contains(stdout, gone) {
			t.Errorf("read -n 2 shows %q:\n%s", gone, stdout)
		}
	}

	stdout, _, err = executeRoot(t, "read", id, "-n", "1", "--json")
	var msgs []agents.Message
	if err != nil || json.Unmarshal([]byte(stdout), &msgs) != nil || len(msgs) != 7 || msgs[6].Tool == nil ||
		msgs[6].Tool.Name != "bash" || msgs[6].Tool.Input != "go test ./pkg6" {
		t.Fatalf("read --json = %s (%v)", stdout, err)
	}
}

func TestSetupPiInstallsExtension(t *testing.T) {
	fakePiHost(t)
	env, _ := newEnv()
	stdout, _, err := executeRoot(t, "setup", "pi")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(env.Home, ".pi", "agent", "extensions", "context-drop.ts")
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "sendUserMessage") || !strings.Contains(stdout, path) {
		t.Fatalf("installed %q: %v; stdout %q", path, err, stdout)
	}
}

func TestWithFilesListsAbsolutePaths(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "notes.md")
	if err := os.WriteFile(file, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := withFiles("review this", []string{file, dir})
	if err != nil {
		t.Fatal(err)
	}
	want := "review this\n\nFiles (on this machine; read them in place):\n- " + file + " (5 bytes)\n- " + dir + "/ (directory)"
	if got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	if _, err := withFiles("x", []string{filepath.Join(dir, "missing")}); err == nil {
		t.Fatal("missing file accepted")
	}
	if got, _ := withFiles("plain", nil); got != "plain" {
		t.Fatalf("no files changed the text: %q", got)
	}
}
