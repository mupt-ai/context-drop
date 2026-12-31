package agents

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

func TestCodexDiscoverLivenessAndSend(t *testing.T) {
	h := newFakeHost(t)
	now := time.Now()
	locks := filepath.Join(h.home, ".codex", "thread-writer-locks")
	rollout := func(id string, meta map[string]any, extra ...any) {
		meta["id"] = id
		rows := append([]any{map[string]any{"type": "session_meta", "payload": meta}}, extra...)
		h.write(fmt.Sprintf(".codex/sessions/2026/11/02/rollout-2026-11-02T21-00-00-%s.jsonl", id), jsonl(rows...))
		h.write(".codex/thread-writer-locks/"+id+".lock", "")
	}
	// A thread in a private app-server (dari codex) with a websocket token.
	tokenFile := h.write("token", "s3cret\n")
	h.procs[200] = Process{PID: 200, Command: "codex app-server --listen ws://127.0.0.1:59770 --ws-auth capability-token --ws-token-file " + tokenFile}
	rollout("private", map[string]any{"cwd": "/work/a"},
		map[string]any{"type": "response_item", "timestamp": "2026-11-03T05:00:00Z", "payload": map[string]any{"type": "message", "role": "user",
			"content": []any{map[string]any{"type": "input_text", "text": "# AGENTS.md instructions\n..."}}}},
		map[string]any{"type": "response_item", "timestamp": "2026-11-03T05:00:01Z", "payload": map[string]any{"type": "message", "role": "user",
			"content": []any{map[string]any{"type": "input_text", "text": "add a flag"}}}},
		map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_started"}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "function_call", "name": "exec_command", "call_id": "call_a|fc_1",
			"arguments": `{"cmd":"go test ./...","yield_time_ms":1000}`}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "function_call_output", "call_id": "call_a|fc_1",
			"output": "Chunk ID: 2e79f3\nWall time: 0.7 seconds\nProcess exited with code 1\nOriginal token count: 9\nOutput:\nFAIL ./flags\n"}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "custom_tool_call", "name": "apply_patch", "call_id": "call_b",
			"input": "*** Begin Patch\n*** Update File: /work/a/flags.go\n@@\n-old\n+new\n*** End Patch\n"}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "custom_tool_call_output", "call_id": "call_b",
			"output": "Exit code: 0\nWall time: 0 seconds\nOutput:\nSuccess. Updated the following files:\nM /work/a/flags.go\n"}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "function_call", "name": "exec_command", "call_id": "call_c",
			"arguments": `{"cmd":"go test ./flags"}`}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "function_call_output", "call_id": "call_c",
			"output": "Chunk ID: 2e79f4\nWall time: 1.0 seconds\nProcess running with session ID 9503\nOriginal token count: 0\nOutput:\n"}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "assistant",
			"content": []any{map[string]any{"type": "output_text", "text": "Done."}}}},
		map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_complete"}},
	)
	h.open[filepath.Join(locks, "private.lock")] = []int{200}
	// Threads loaded in the shared daemon: one with an open client in its directory, one without.
	h.procs[300] = Process{PID: 300, Command: "codex app-server --listen unix:// --managed-daemon"}
	h.procs[301] = Process{PID: 301, TTY: "/dev/ttys009", Command: "codex", Start: now.Add(-time.Minute)}
	h.cwds[301] = "/work/b"
	rollout("open", map[string]any{"cwd": "/work/b"})
	rollout("closed", map[string]any{"cwd": "/work/gone"})
	rollout("child", map[string]any{"cwd": "/work/b", "source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]any{"parent_thread_id": "open"}}}, "agent_nickname": "Zeno"})
	for _, id := range []string{"open", "closed", "child"} {
		h.open[filepath.Join(locks, id+".lock")] = []int{300}
	}
	// An unlocked thread is not running anywhere.
	rollout("idle", map[string]any{"cwd": "/work/b"})

	env := h.env()
	idx := Discover(context.Background(), env, []Provider{codexProvider{}})
	var ids []string
	for _, s := range idx.Sessions {
		ids = append(ids, s.NativeID)
	}
	if strings.Join(ids, ",") != "open,child,private" {
		t.Fatalf("live threads = %v", ids)
	}
	child, _ := idx.Resolve("child")
	if !child.Subagent || child.ParentID != agentapi.MakeID(agentapi.Codex, "open") || child.Name != "Zeno" {
		t.Fatalf("child = %+v", child)
	}
	private, _ := idx.Resolve("private")
	if private.Status != agentapi.StatusIdle || private.Cwd != "/work/a" {
		t.Fatalf("private = %+v", private)
	}
	msgs, _ := codexProvider{}.Transcript(context.Background(), env, private)
	want := []string{"user:add a flag", "tool:exec_command|go test ./...|FAIL ./flags|true",
		"tool:apply_patch|Update /work/a/flags.go||false", "tool:exec_command|go test ./flags|(still running)|false", "assistant:Done."}
	if got := renderMessages(msgs); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("transcript =\n%s", strings.Join(got, "\n"))
	}

	if _, _, err := Send(context.Background(), env, Providers(), idx, private, "and docs", SendOptions{}); err != nil {
		t.Fatal(err)
	}
	cmd := strings.Join(h.commands[len(h.commands)-1], " ")
	if cmd != "codex queue --thread private --message and docs --remote ws://127.0.0.1:59770 --remote-auth-token-env "+codexTokenEnv {
		t.Fatalf("command = %q", cmd)
	}
	if fmt.Sprint(h.extraEnv[len(h.extraEnv)-1]) != "["+codexTokenEnv+"=s3cret]" {
		t.Fatalf("env = %v", h.extraEnv[len(h.extraEnv)-1])
	}
	if _, _, err := Send(context.Background(), env, Providers(), idx, child, "hi", SendOptions{}); err != nil {
		t.Fatal(err)
	}
	if cmd := strings.Join(h.commands[len(h.commands)-1], " "); cmd != "codex queue --thread child --message hi" {
		t.Fatalf("daemon command = %q", cmd)
	}
}

func TestCodexManagedDaemonAttributesTUIClientAndIdleResume(t *testing.T) {
	h := newFakeHost(t)
	now := time.Now()
	locks := filepath.Join(h.home, ".codex", "thread-writer-locks")
	writeThread := func(id, cwd string, created, mod time.Time, extra ...any) {
		meta := map[string]any{"id": id, "cwd": cwd, "timestamp": created.UTC().Format(time.RFC3339)}
		rows := append([]any{map[string]any{"type": "session_meta", "payload": meta}}, extra...)
		path := h.write(fmt.Sprintf(".codex/sessions/2026/12/01/rollout-2026-12-01T10-00-00-%s.jsonl", id), jsonl(rows...))
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatal(err)
		}
		lock := h.write(".codex/thread-writer-locks/"+id+".lock", "")
		h.open[lock] = []int{300}
	}
	h.procs[300] = Process{PID: 300, PPID: 1, Command: "/Users/u/.codex/bin/codex app-server --listen unix:// --managed-daemon", Start: now.Add(-24 * time.Hour)}

	// 1. Idle thread resumed explicitly from a DIFFERENT cwd with --yolo after resume.
	writeThread("resumed-explicit", "/work/other", now.Add(-2*time.Hour), now.Add(-2*time.Hour))
	h.procs[310] = Process{PID: 310, PPID: 900, TTY: "/dev/ttys010", Command: "/opt/homebrew/bin/codex resume resumed-explicit --yolo", Start: now.Add(-10 * time.Second)}
	h.cwds[310] = "/work/home"

	// 2. Idle thread resumed with --yolo BEFORE resume, plus a bare codex in the same cwd, plus an old dormant thread.
	writeThread("resumed-yolo-first", "/work/shared", now.Add(-4*time.Hour), now.Add(-4*time.Hour))
	writeThread("fresh-bare", "/work/shared", now.Add(-30*time.Second), now.Add(-5*time.Second))
	writeThread("dormant-old", "/work/shared", now.Add(-48*time.Hour), now.Add(-48*time.Hour))
	h.procs[311] = Process{PID: 311, PPID: 1, TTY: "/dev/ttys011", Command: "codex --yolo resume resumed-yolo-first", Start: now.Add(-3 * time.Hour)}
	h.cwds[311] = "/work/shared"
	h.procs[312] = Process{PID: 312, PPID: 901, TTY: "/dev/ttys012", Command: "codex", Start: now.Add(-time.Minute)}
	h.cwds[312] = "/work/shared"

	// 3. Idle thread resumed via `codex resume --last`: rollout mtime is old, but Codex touched its TUI reference file.
	writeThread("resumed-last", "/work/last", now.Add(-5*time.Hour), now.Add(-5*time.Hour))
	refPath := h.write(".codex/tui-thread-reference-capabilities/resumed-last", "")
	if err := os.Chtimes(refPath, now.Add(-2*time.Second), now.Add(-2*time.Second)); err != nil {
		t.Fatal(err)
	}
	h.procs[313] = Process{PID: 313, PPID: 902, TTY: "/dev/ttys013", Command: "codex resume --last", Start: now.Add(-5 * time.Second)}
	h.cwds[313] = "/work/last"

	// 4. Two ambiguous bare clients in the same dir: both threads are open, but neither is attributed to a client PID.
	writeThread("ambig-a", "/work/ambig", now.Add(-20*time.Second), now.Add(-2*time.Second))
	writeThread("ambig-b", "/work/ambig", now.Add(-15*time.Second), now.Add(-1*time.Second))
	h.procs[314] = Process{PID: 314, PPID: 1, TTY: "/dev/ttys014", Command: "codex", Start: now.Add(-time.Minute)}
	h.cwds[314] = "/work/ambig"
	h.procs[315] = Process{PID: 315, PPID: 1, TTY: "/dev/ttys015", Command: "codex", Start: now.Add(-50 * time.Second)}
	h.cwds[315] = "/work/ambig"

	// 5. Subagent and nested grandchild of an attributed thread inherit its TUI client PID/TTY.
	writeThread("sub-of-explicit", "/work/other", now.Add(-5*time.Second), now.Add(-1*time.Second))
	h.write(".codex/sessions/2026/12/01/rollout-2026-12-01T10-00-00-sub-of-explicit.jsonl", jsonl(
		map[string]any{"type": "session_meta", "payload": map[string]any{
			"id": "sub-of-explicit", "cwd": "/work/other", "agent_nickname": "Scout",
			"source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]any{"parent_thread_id": "resumed-explicit"}}},
		}},
	))
	h.open[filepath.Join(locks, "sub-of-explicit.lock")] = []int{300}
	writeThread("grandchild-of-explicit", "/work/other", now.Add(-3*time.Second), now.Add(-1*time.Second))
	h.write(".codex/sessions/2026/12/01/rollout-2026-12-01T10-00-00-grandchild-of-explicit.jsonl", jsonl(
		map[string]any{"type": "session_meta", "payload": map[string]any{
			"id": "grandchild-of-explicit", "cwd": "/work/other", "agent_nickname": "Leaf",
			"source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]any{"parent_thread_id": "sub-of-explicit"}}},
		}},
	))
	h.open[filepath.Join(locks, "grandchild-of-explicit.lock")] = []int{300}

	// 6. A closed private thread in the same repo as a surviving client must NOT be attributed to that client.
	writeThread("surviving-thread", "/work/closed-sibling", now.Add(-20*time.Second), now.Add(-2*time.Second))
	writeThread("closed-private", "/work/closed-sibling", now.Add(-10*time.Second), now.Add(-1*time.Second))
	h.procs[317] = Process{PID: 317, PPID: 903, TTY: "/dev/ttys017", Command: "codex", Start: now.Add(-time.Minute)}
	h.cwds[317] = "/work/closed-sibling"

	// 7. --remote and --no-daemon clients must NOT claim local managed-daemon threads.
	writeThread("local-only", "/work/remote-test", now.Add(-2*time.Hour), now.Add(-2*time.Hour))
	h.procs[318] = Process{PID: 318, PPID: 1, TTY: "/dev/ttys018", Command: "codex --remote ws://other:1234 resume local-only", Start: now.Add(-5 * time.Second)}
	h.cwds[318] = "/work/remote-test"
	h.procs[319] = Process{PID: 319, PPID: 1, TTY: "/dev/ttys019", Command: "codex --no-daemon resume local-only", Start: now.Add(-5 * time.Second)}
	h.cwds[319] = "/work/remote-test"

	// Non-TUI subcommands like `codex queue` must not be mistaken for TUI clients.
	h.procs[316] = Process{PID: 316, PPID: 1, TTY: "/dev/ttys016", Command: "codex queue --thread dormant-old --message hi", Start: now.Add(-time.Second)}
	h.cwds[316] = "/work/shared"

	env := h.env()
	idx := Discover(context.Background(), env, []Provider{codexProvider{}})

	got := map[string]Session{}
	for _, s := range idx.Sessions {
		got[s.NativeID] = s
	}
	if _, found := got["dormant-old"]; found {
		t.Fatalf("dormant-old should not be discovered as open: %+v", got["dormant-old"])
	}
	if _, found := got["local-only"]; found {
		t.Fatalf("local-only should not be claimed by --remote/--no-daemon clients: %+v", got["local-only"])
	}
	wantPID := map[string]int{
		"resumed-explicit":       310,
		"sub-of-explicit":        310,
		"grandchild-of-explicit": 310,
		"resumed-yolo-first":     311,
		"fresh-bare":             312,
		"resumed-last":           313,
		"ambig-a":                300,
		"ambig-b":                300,
		"surviving-thread":       300,
		"closed-private":         300,
	}
	for id, pid := range wantPID {
		s, ok := got[id]
		if !ok {
			t.Errorf("missing expected open thread %q", id)
			continue
		}
		if s.PID != pid {
			t.Errorf("%s: PID = %d, want %d", id, s.PID, pid)
		}
	}
	if got["resumed-explicit"].TTY != "/dev/ttys010" || got["grandchild-of-explicit"].TTY != "/dev/ttys010" {
		t.Errorf("TTY not propagated: parent=%q grandchild=%q", got["resumed-explicit"].TTY, got["grandchild-of-explicit"].TTY)
	}

	// Send, Holder, and Stop on a managed-daemon thread attributed to a TUI client never parse
	// the client's prompt/argv as a shared or private app-server.
	h.procs[312] = Process{PID: 312, PPID: 901, TTY: "/dev/ttys012", Command: "codex explain app-server --listen ws://evil:9 --ws-token-file /etc/passwd", Start: now.Add(-time.Minute)}
	if _, _, err := Send(context.Background(), h.env(), Providers(), idx, got["fresh-bare"], "ping", SendOptions{}); err != nil {
		t.Fatalf("Send on managed-daemon thread: %v", err)
	}
	if cmd := strings.Join(h.commands[len(h.commands)-1], " "); cmd != "codex queue --thread fresh-bare --message ping" {
		t.Fatalf("Send command = %q, must not inject --remote from TUI argv", cmd)
	}
	if holder, ok := Holder(context.Background(), h.env(), idx, got["fresh-bare"]); !ok || holder.PID != 312 {
		t.Fatalf("Holder on TUI client with app-server in prompt = (%+v, %v), want pid 312", holder, ok)
	}
	var signaledPID int
	stopEnv := h.env()
	stopEnv.Signal = func(pid int, _ syscall.Signal) error { signaledPID = pid; return nil }
	if _, err := Stop(context.Background(), stopEnv, got["fresh-bare"], StopOptions{}); err != nil || signaledPID != 312 {
		t.Fatalf("Stop on TUI client with app-server in prompt = (pid %d, %v), want pid 312", signaledPID, err)
	}

	// A shell command spawned by the managed daemon (PID 300) still resolves via SelfCandidates.
	h.procs[500] = Process{PID: 500, PPID: 300, Command: "cdrop list"}
	cands, err := SelfCandidates(context.Background(), h.env(), idx, 500)
	if err != nil || len(cands) != 8 {
		t.Fatalf("SelfCandidates under daemon = %d (%v), want 8 top-level sessions", len(cands), err)
	}
}

// A client that resumes a named thread is never paired with another thread in its directory: not when
// the thread it names is not open here, and not when another client already holds it.
func TestCodexResumeClientsAreNotPairedWithOtherThreads(t *testing.T) {
	h := newFakeHost(t)
	now := time.Now()
	writeThread := func(id, cwd string, created, mod time.Time) {
		meta := map[string]any{"id": id, "cwd": cwd, "timestamp": created.UTC().Format(time.RFC3339)}
		path := h.write(fmt.Sprintf(".codex/sessions/2026/12/01/rollout-2026-12-01T10-00-00-%s.jsonl", id), jsonl(map[string]any{"type": "session_meta", "payload": meta}))
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatal(err)
		}
		lock := h.write(".codex/thread-writer-locks/"+id+".lock", "")
		h.open[lock] = []int{300}
	}
	h.procs[300] = Process{PID: 300, PPID: 1, Command: "codex app-server --listen unix:// --managed-daemon", Start: now.Add(-24 * time.Hour)}

	// Names a thread that is not here; another thread in its directory is active.
	writeThread("bystander", "/work/c", now.Add(-time.Minute), now.Add(-time.Second))
	h.procs[320] = Process{PID: 320, PPID: 1, TTY: "/dev/ttys020", Command: "codex resume not-here", Start: now.Add(-30 * time.Second)}
	h.cwds[320] = "/work/c"

	// Two clients name the same thread: the second is not given the other thread in the directory.
	writeThread("held", "/work/d", now.Add(-time.Hour), now.Add(-time.Second))
	writeThread("neighbour", "/work/d", now.Add(-time.Minute), now.Add(-time.Second))
	h.procs[321] = Process{PID: 321, PPID: 1, TTY: "/dev/ttys021", Command: "codex resume held", Start: now.Add(-40 * time.Second)}
	h.cwds[321] = "/work/d"
	h.procs[322] = Process{PID: 322, PPID: 1, TTY: "/dev/ttys022", Command: "codex resume held", Start: now.Add(-30 * time.Second)}
	h.cwds[322] = "/work/d"

	got := map[string]Session{}
	for _, s := range Discover(context.Background(), h.env(), []Provider{codexProvider{}}).Sessions {
		got[s.NativeID] = s
	}
	if p := got["held"].PID; p != 321 && p != 322 {
		t.Errorf("held: PID = %d, want one of the clients that resumed it", p)
	}
	want := map[string]int{"bystander": 300, "neighbour": 300}
	for id, pid := range want {
		if s, ok := got[id]; !ok || s.PID != pid {
			t.Errorf("%s: PID = %d (found %v), want %d", id, s.PID, ok, pid)
		}
	}
}

func TestCodexTUIClientParsesFlagsAndSubcommands(t *testing.T) {
	for _, tc := range []struct {
		cmd        string
		ok         bool
		resumed    string
		resumedOne bool
		cdDir      string
	}{
		{"codex", true, "", false, ""},
		{"/opt/homebrew/bin/codex --yolo", true, "", false, ""},
		{"codex --yolo resume 01a23863-7edc", true, "01a23863-7edc", true, ""},
		{"/opt/homebrew/bin/codex resume 01a23863-7edc --yolo", true, "01a23863-7edc", true, ""},
		{"codex -m gpt-6.2 -C /work/app resume --all 01a23863-7edc", true, "01a23863-7edc", true, "/work/app"},
		{"codex -C/work/attached resume my-thread", true, "my-thread", true, "/work/attached"},
		{"codex resume release notes", true, "release", false, ""},
		{"codex resume --last", true, "", false, ""},
		{"codex fork -C /work/forked", true, "", false, "/work/forked"},
		{"codex fix the build --cd=/work/late", true, "", false, "/work/late"},
		{"codex -C /work/early fork --cd /work/late", true, "", false, "/work/late"},
		{"codex --remote ws://127.0.0.1:9999 resume 01a23863-7edc", false, "", false, ""},
		{"codex --no-daemon resume 01a23863-7edc", false, "", false, ""},
		{"codex app-server --listen unix:// --managed-daemon", false, "", false, ""},
		{"codex exec 'run tests'", false, "", false, ""},
		{"codex queue --thread 01a23863-7edc --message hi", false, "", false, ""},
		{"claude --resume abc", false, "", false, ""},
	} {
		ok, resumed, resumedOne, cdDir := codexTUIClient(tc.cmd)
		if ok != tc.ok || resumed != tc.resumed || resumedOne != tc.resumedOne || cdDir != tc.cdDir {
			t.Errorf("codexTUIClient(%q) = (%v, %q, %v, %q), want (%v, %q, %v, %q)",
				tc.cmd, ok, resumed, resumedOne, cdDir, tc.ok, tc.resumed, tc.resumedOne, tc.cdDir)
		}
	}
}

// Codex names a thread itself the moment it is first asked something: the prompt cut short, or a title
// of its own. Context Drop may rename those; a name given before the first prompt (`start --name`) or
// after it (Codex's /rename) is the user's, and stays.
func TestCodexNamesTheUserGaveAreKept(t *testing.T) {
	h := newFakeHost(t)
	h.procs[200] = Process{PID: 200, Command: "codex exec"}
	var index []any
	thread := func(id string, names ...string) {
		h.write(".codex/sessions/2026/11/02/rollout-2026-11-02T21-00-00-"+id+".jsonl", jsonl(
			map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "cwd": "/work"}},
			map[string]any{"type": "response_item", "timestamp": "2026-11-03T05:00:00Z", "payload": map[string]any{"type": "message", "role": "user",
				"content": []any{map[string]any{"type": "input_text", "text": "add a flag to the deploy command"}}}}))
		lock := h.write(".codex/thread-writer-locks/"+id+".lock", "")
		h.open[lock] = []int{200}
		for i := 0; i < len(names); i += 2 {
			index = append(index, map[string]any{"id": id, "updated_at": names[i], "thread_name": names[i+1]})
		}
	}
	thread("prompt", "2026-11-03T05:00:01Z", "add a flag to the deploy…")
	thread("titled", "2026-11-03T05:00:01Z", "add a flag to the deploy…", "2026-11-03T05:00:04Z", "Add deploy flag")
	thread("started", "2026-11-03T04:59:00Z", "release checklist")
	thread("unnamed start", "2026-11-03T04:59:00Z", "New thread", "2026-11-03T05:00:02Z", "Add deploy flag")
	thread("renamed", "2026-11-03T05:00:01Z", "add a flag to the deploy…", "2026-11-03T05:40:00Z", "deploy flag")
	h.write(".codex/session_index.jsonl", jsonl(index...))

	got := map[string]bool{}
	for _, s := range Discover(context.Background(), h.env(), []Provider{codexProvider{}}).Sessions {
		got[s.NativeID] = s.unnamed()
	}
	want := map[string]bool{"prompt": true, "titled": true, "started": false, "unnamed start": true, "renamed": false}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("may rename = %v, want %v", got, want)
	}
}
