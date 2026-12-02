package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/agents"
)

func TestStartOpensAnAgentTheChosenAppCannotStartInAMultiplexer(t *testing.T) {
	newFakeMachine(t, "darwin")
	t.Setenv("CONTEXT_DROP_LAUNCH_IN", "conductor") // what `setup launcher` saves for Conductor
	t.Setenv("TMUX", "/tmp/tmux-501/default,1,0")
	if _, said, err := executeRoot(t, "start", "pi", "--cwd", t.TempDir()); err != nil || !strings.Contains(said, "tmux pane %77") {
		t.Fatalf("start pi with Conductor as the default: %q, %v", said, err)
	}
	// Asked for by name, the app is not swapped for something else.
	if _, _, err := executeRoot(t, "start", "pi", "--in", "conductor", "--cwd", t.TempDir()); err == nil || !strings.Contains(err.Error(), "claude and codex") {
		t.Fatalf("start pi --in conductor: %v", err)
	}
}

func TestListFiltersByTheAppHostingASession(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	f.procs[700] = agents.Process{PID: 700, PPID: 1, Command: "/Applications/T3 Code (Beta).app/Contents/MacOS/T3 Code (Beta)"}
	f.procs[800] = agents.Process{PID: 800, PPID: 1, Command: "/Applications/Conductor.app/Contents/MacOS/Conductor"}
	ids := map[string]string{}
	for pid, parent := range map[int]int{701: 700, 801: 800} {
		native := fmt.Sprintf("session-%d", pid)
		f.procs[pid] = agents.Process{PID: pid, PPID: parent, Command: "claude --output-format stream-json"}
		path := filepath.Join(f.home, ".claude", "sessions", fmt.Sprintf("%d.json", pid))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"pid":%d,"sessionId":%q,"cwd":"/work","status":"idle"}`, pid, native)), 0o644); err != nil {
			t.Fatal(err)
		}
		ids[map[int]string{700: "t3", 800: "conductor"}[parent]] = agents.MakeID(agents.Claude, native)
	}
	for in, want := range map[string][]string{"t3": {ids["t3"]}, "conductor": {ids["conductor"]}, "desktop": {ids["t3"], ids["conductor"]}} {
		out, _, err := executeRoot(t, "list", "--local", "--in", in)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			if strings.Contains(out, id) != strings.Contains(strings.Join(want, " "), id) {
				t.Errorf("list --in %s:\n%s", in, out)
			}
		}
	}
}

// This machine's codex cannot be handed a thread (there is none here to talk to), so the app is opened
// for a person to send the prompt, and start says so.
func TestStartInTheCodexDesktopAppFallsBackToTheComposer(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	_, said, err := executeRoot(t, "start", "codex", "--in", "desktop", "--cwd", t.TempDir(), "--prompt", "fix the build", "--timeout", "20ms")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"codex desktop could not be started without you", "the prompt is filled in; press Enter there"} {
		if !strings.Contains(said, want) {
			t.Errorf("start did not say %q:\n%s", want, said)
		}
	}
	if ran := f.commands(); !strings.Contains(ran, "open codex://threads/new?") || !strings.Contains(ran, "prompt=fix+the+build") {
		t.Errorf("ran:\n%s", ran)
	}
	// With --wait there is no known message to wait on once a person may edit it.
	if _, _, err := executeRoot(t, "start", "codex", "--in", "desktop", "--cwd", t.TempDir(), "--prompt", "x", "--wait"); err == nil || !strings.Contains(err.Error(), "--wait does not work") {
		t.Errorf("--wait after falling back: %v", err)
	}
}

// T3 Code took the prompt, but no agent of it ever showed up: start has no session to print, and says so
// with a failing exit instead of passing for a start that worked.
func TestStartFailsWhenTheAppTakesThePromptButNoSessionAppears(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	t3Home := t.TempDir()
	t.Setenv("CONTEXT_DROP_T3_BIN", "t3")
	t.Setenv("T3CODE_HOME", t3Home)
	manifest := filepath.Join(t3Home, "userdata", "model-manifest.json")
	if err := os.MkdirAll(filepath.Dir(manifest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest, []byte(`{"manifest":{"currentModels":{"claudeAgent":["claude-opus-5-5"]}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	id, _, err := executeRoot(t, "start", "claude", "--in", "t3", "--cwd", t.TempDir(), "--prompt", "fix the build", "--wait", "--timeout", "20ms")
	if err == nil || !strings.Contains(err.Error(), "started t3 code thread t-1, but its claude session has not appeared") || strings.TrimSpace(id) != "" {
		t.Fatalf("start = %q, %v\n%s", id, err, f.commands())
	}
}
