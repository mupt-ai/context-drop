package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/pool"
)

// claude runs a Claude Code session as process pid, or, for a pid that already runs one, gives that
// process a new session: what /clear does. It returns the session's ID.
func (f *fakeMachine) claude(t *testing.T, pid int, native, cwd string) string {
	t.Helper()
	start := time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)
	f.mu.Lock()
	f.procs[pid] = agents.Process{PID: pid, PPID: 1, TTY: fmt.Sprintf("/dev/ttys%03d", pid), Command: "claude", Start: start}
	f.cwds[pid] = cwd
	f.mu.Unlock()
	reg, _ := json.Marshal(map[string]any{"pid": pid, "sessionId": native, "cwd": cwd, "status": "idle", "startedAt": start.UnixMilli()})
	path := f.path(filepath.Join(".claude", "sessions", fmt.Sprintf("%d.json", pid)))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, reg, 0o600); err != nil {
		t.Fatal(err)
	}
	return agents.MakeID(agents.Claude, native)
}

func TestASharedAgentStaysSharedWhenItStartsANewConversation(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	server, token := orgToJoin(t)
	if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	runDaemon(t)
	org := joinTeammate(t, server, token)
	home := filepath.Join(f.home, ".context-drop")

	first := f.claude(t, 50, "11111111-aaaa", "/work/app")
	other := f.claude(t, 60, "33333333-cccc", "/work/api")
	if out, _, err := executeRoot(t, "share", first); err != nil || !strings.HasPrefix(out, "Shared "+first+" ") {
		t.Fatalf("share: %q, %v", out, err)
	}
	org.lists("laptop", "laptop/"+first)
	if procs, err := pool.LoadProcesses(home); err != nil || len(procs) != 1 || procs[0].PID != 50 {
		t.Fatalf("sharing a session follows its process: %+v, %v", procs, err)
	}

	// /clear: process 50 now holds a session with another ID. Nobody shares it again.
	second := f.claude(t, 50, "22222222-bbbb", "/work/app")
	org.lists("laptop", "laptop/"+second)
	if out, _, err := executeRoot(t, "list", "--local"); err != nil || !rowHas(out, second, "added") || !rowHas(out, other, "-") {
		t.Fatalf("list --local after the new conversation: %v\n%s", err, out)
	}

	// Taken off, it stays off: the process is no longer followed, so no later scan puts it back.
	if out, _, err := executeRoot(t, "unshare", second); err != nil || !strings.HasPrefix(out, "Took "+second+" ") {
		t.Fatalf("unshare: %q, %v", out, err)
	}
	org.lists("laptop")
	if procs, _ := pool.LoadProcesses(home); len(procs) != 0 {
		t.Fatalf("still following %+v after unshare", procs)
	}
	third := f.claude(t, 50, "44444444-dddd", "/work/app")
	time.Sleep(3 * time.Second) // longer than the daemon's scan
	if list, err := org.List(context.Background(), pool.Selector{Machine: "laptop"}); err != nil || len(list) != 0 {
		t.Fatalf("after unshare the org lists %+v (%v); %s was never shared", list, err, third)
	}
}

func TestUnshareAllStopsFollowingEveryProcess(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	server, token := orgToJoin(t)
	if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes", "--no-daemon"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	home := filepath.Join(f.home, ".context-drop")
	a, b := f.claude(t, 50, "11111111-aaaa", "/work/app"), f.claude(t, 60, "22222222-bbbb", "/work/api")
	if _, _, err := executeRoot(t, "share", a, b); err != nil {
		t.Fatal(err)
	}
	if procs, _ := pool.LoadProcesses(home); len(procs) != 2 {
		t.Fatalf("following %+v, want both agents' processes", procs)
	}
	if _, _, err := executeRoot(t, "unshare", "--all"); err != nil {
		t.Fatal(err)
	}
	if procs, _ := pool.LoadProcesses(home); len(procs) != 0 {
		t.Fatalf("following %+v after unshare --all", procs)
	}
}
