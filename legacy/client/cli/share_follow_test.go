package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/agents"
	"contextdrop.dev/context-drop/legacy/client/local"
)

// claude runs a Claude Code session as process pid, or, for a pid that already runs one, gives that
// process a new session: what /clear does. It returns the session's ID.
func (f *fakeMachine) claude(t *testing.T, pid int, native, cwd string) string {
	t.Helper()
	return f.claudeUnder(t, pid, 1, native, cwd)
}

// claudeUnder is claude as a child of process parent, such as the `cdrop claude` that started it. The
// process has its parent from the moment it is listed, as a real one does: a look in between would
// see it under no one.
func (f *fakeMachine) claudeUnder(t *testing.T, pid, parent int, native, cwd string) string {
	t.Helper()
	start := time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)
	f.mu.Lock()
	f.procs[pid] = agents.Process{PID: pid, PPID: parent, TTY: fmt.Sprintf("/dev/ttys%03d", pid), Command: "claude", Start: start}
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
	return agentapi.MakeID(agentapi.Claude, native)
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
	if procs, err := local.LoadProcesses(home); err != nil || len(procs) != 1 || procs[0].PID != 50 {
		t.Fatalf("sharing a session follows its process: %+v, %v", procs, err)
	}

	// /clear: process 50 now holds a session with another ID. Nobody shares it again.
	second := f.claude(t, 50, "22222222-bbbb", "/work/app")
	org.lists("laptop", "laptop/"+second)
	if out, _, err := executeRoot(t, "list", "--all", "--local"); err != nil || !rowHas(out, second, "added") || !rowHas(out, other, "-") {
		t.Fatalf("list --local after the new conversation: %v\n%s", err, out)
	}

	// Taken off, it stays off: the process is no longer followed, so no later scan puts it back.
	if out, _, err := executeRoot(t, "unshare", second); err != nil || !strings.HasPrefix(out, "Took "+second+" ") {
		t.Fatalf("unshare: %q, %v", out, err)
	}
	org.lists("laptop")
	if procs, _ := local.LoadProcesses(home); len(procs) != 0 {
		t.Fatalf("still following %+v after unshare", procs)
	}
	third := f.claude(t, 50, "44444444-dddd", "/work/app")
	time.Sleep(10 * daemonScanEvery) // several of the daemon's scans
	if list, err := org.List(context.Background(), agentapi.Selector{Machine: "laptop"}); err != nil || len(list) != 0 {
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
	if procs, _ := local.LoadProcesses(home); len(procs) != 2 {
		t.Fatalf("following %+v, want both agents' processes", procs)
	}
	if _, _, err := executeRoot(t, "unshare", "--all-agents"); err != nil {
		t.Fatal(err)
	}
	if procs, _ := local.LoadProcesses(home); len(procs) != 0 {
		t.Fatalf("following %+v after unshare --all-agents", procs)
	}
}

// forkOf gives a Claude Code session the record Claude Code writes in a fork's transcript.
func (f *fakeMachine) forkOf(t *testing.T, native, parent, cwd string) {
	t.Helper()
	slug := strings.NewReplacer("/", "-", ".", "-").Replace(cwd)
	path := f.path(filepath.Join(".claude", "projects", slug, native+".jsonl"))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	record := fmt.Sprintf(`{"type":"mode","sessionId":%q}`+"\n"+
		`{"type":"derived-from","v":1,"sessionId":%q,"sessions":[{"type":"claude_code_session","id":%q,"via":"fork"}]}`+"\n", native, native, parent)
	if err := os.WriteFile(path, []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAForkOfASharedSessionIsSharedUntilSomeoneTakesItOff(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	server, token := orgToJoin(t)
	if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	runDaemon(t)
	org := joinTeammate(t, server, token)

	original := f.claude(t, 50, "11111111-aaaa", "/work/app")
	if _, _, err := executeRoot(t, "share", original); err != nil {
		t.Fatal(err)
	}
	org.lists("laptop", "laptop/"+original)

	// `claude --resume ... --fork-session` in another terminal: a new process and a new session,
	// whose transcript says where it came from. A session beside it that came from nothing stays private.
	f.forkOf(t, "22222222-bbbb", "11111111-aaaa", "/work/app")
	fork := f.claude(t, 60, "22222222-bbbb", "/work/app")
	f.claude(t, 70, "33333333-cccc", "/work/app")
	org.lists("laptop", "laptop/"+original, "laptop/"+fork)

	// Taken off, the fork stays off, though the session it came from is still shared.
	if out, _, err := executeRoot(t, "unshare", fork); err != nil || !strings.HasPrefix(out, "Took "+fork+" ") {
		t.Fatalf("unshare: %q, %v", out, err)
	}
	org.lists("laptop", "laptop/"+original)
	time.Sleep(10 * daemonScanEvery) // several of the daemon's scans
	org.lists("laptop", "laptop/"+original)

	// Added again by hand, it is back.
	if _, _, err := executeRoot(t, "share", fork); err != nil {
		t.Fatal(err)
	}
	org.lists("laptop", "laptop/"+original, "laptop/"+fork)
}

// Each session is shared on its own. Taking off the one an agent has left (before a /clear) leaves the
// one it is on shared, and the next one it moves to.
func TestUnsharingASessionTheAgentLeftLeavesTheOneItIsOn(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	server, token := orgToJoin(t)
	if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	runDaemon(t)
	org := joinTeammate(t, server, token)

	first := f.claude(t, 50, "11111111-aaaa", "/work/app")
	if _, _, err := executeRoot(t, "share", first); err != nil {
		t.Fatal(err)
	}
	org.lists("laptop", "laptop/"+first)
	second := f.claude(t, 50, "22222222-bbbb", "/work/app") // /clear
	org.lists("laptop", "laptop/"+second)

	out, _, err := executeRoot(t, "unshare", first)
	if err != nil || out != "Took "+first+" off acme's network.\n" {
		t.Fatalf("unshare of the session it left: %q, %v", out, err)
	}
	time.Sleep(10 * daemonScanEvery) // several of the daemon's scans
	org.lists("laptop", "laptop/"+second)
	third := f.claude(t, 50, "33333333-cccc", "/work/app") // and /clear again
	org.lists("laptop", "laptop/"+third)
}

// Taking off the session an agent is on takes that one alone, and the agent's next session is not
// shared. The session before it, and a fork of it, are sessions of their own and stay as they were.
func TestUnsharingTheSessionAnAgentIsOnLeavesTheOthers(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	server, token := orgToJoin(t)
	if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	runDaemon(t)
	org := joinTeammate(t, server, token)
	home := filepath.Join(f.home, ".context-drop")

	first := f.claude(t, 50, "11111111-aaaa", "/work/app")
	if _, _, err := executeRoot(t, "share", first); err != nil {
		t.Fatal(err)
	}
	org.lists("laptop", "laptop/"+first)
	second := f.claude(t, 50, "22222222-bbbb", "/work/app") // /clear
	org.lists("laptop", "laptop/"+second)
	f.forkOf(t, "33333333-cccc", "22222222-bbbb", "/work/app")
	fork := f.claude(t, 60, "33333333-cccc", "/work/app")
	org.lists("laptop", "laptop/"+second, "laptop/"+fork)

	out, _, err := executeRoot(t, "unshare", second)
	if err != nil || out != "Took "+second+" (claude, /work/app) off acme's network.\n" {
		t.Fatalf("unshare of the session it is on: %q, %v", out, err)
	}
	org.lists("laptop", "laptop/"+fork)
	if got := local.AddedIDs(home)(); !slices.Contains(got, first) || slices.Contains(got, second) {
		t.Fatalf("added = %v, want the first session still added and the second not", got)
	}

	// Its next session is not shared: the process is no longer followed.
	f.claude(t, 50, "44444444-dddd", "/work/app") // /clear
	time.Sleep(10 * daemonScanEvery)              // several of the daemon's scans
	org.lists("laptop", "laptop/"+fork)

	// The first session was never taken off: resumed later, it is shared as it was.
	f.claude(t, 70, "11111111-aaaa", "/work/app")
	org.lists("laptop", "laptop/"+first, "laptop/"+fork)
}
