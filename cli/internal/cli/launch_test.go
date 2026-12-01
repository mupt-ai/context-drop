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
