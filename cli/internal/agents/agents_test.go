package agents

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fakeHost is a home directory plus a scripted process table and command runner.
type fakeHost struct {
	mu       sync.Mutex
	t        *testing.T
	home     string
	procs    map[int]Process
	open     map[string][]int
	cwds     map[int]string
	commands [][]string
	extraEnv [][]string
	stdin    []string
	respond  func(args []string) ([]byte, error)
	vars     map[string]string
}

func newFakeHost(t *testing.T) *fakeHost {
	t.Helper()
	return &fakeHost{t: t, home: t.TempDir(), procs: map[int]Process{}, open: map[string][]int{}, cwds: map[int]string{}}
}

func (h *fakeHost) env() *Env {
	run := func(_ context.Context, extra []string, stdin []byte, name string, args ...string) ([]byte, error) {
		h.mu.Lock() // Locate reads the multiplexers concurrently
		defer h.mu.Unlock()
		h.commands = append(h.commands, append([]string{name}, args...))
		h.extraEnv = append(h.extraEnv, extra)
		h.stdin = append(h.stdin, string(stdin))
		if h.respond != nil {
			return h.respond(append([]string{name}, args...))
		}
		return nil, nil
	}
	return &Env{
		Home:     h.home,
		Hostname: "testhost",
		Run: func(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
			return run(ctx, nil, stdin, name, args...)
		},
		RunEnv:    run,
		Processes: func(context.Context) (map[int]Process, error) { return h.procs, nil },
		OpenFiles: func(_ context.Context, paths []string) (map[string][]int, error) {
			out := map[string][]int{}
			for _, p := range paths {
				if pids, ok := h.open[p]; ok {
					out[p] = pids
				}
			}
			return out, nil
		},
		Cwds: func(context.Context, []int) (map[int]string, error) { return h.cwds, nil },
		Getenv: func(key string) string {
			if key == "CONTEXT_DROP_HOME" {
				return filepath.Join(h.home, ".context-drop")
			}
			return h.vars[key]
		},
	}
}

func (h *fakeHost) write(rel string, content string) string {
	h.t.Helper()
	path := filepath.Join(h.home, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		h.t.Fatal(err)
	}
	return path
}

func jsonl(rows ...any) string {
	var b strings.Builder
	for _, r := range rows {
		data, _ := json.Marshal(r)
		b.Write(data)
		b.WriteByte('\n')
	}
	return b.String()
}

// renderMessages writes each message as role:text, a compaction as compacted(trigger):summary, or a tool
// call as tool:name|input|result|failed.
func renderMessages(msgs []Message) []string {
	var out []string
	for _, m := range msgs {
		if m.Tool != nil {
			out = append(out, fmt.Sprintf("tool:%s|%s|%s|%t", m.Tool.Name, m.Tool.Input, m.Tool.Result, m.Tool.Failed))
			continue
		}
		if m.Role == "compacted" {
			out = append(out, "compacted("+m.Trigger+"):"+m.Text)
			continue
		}
		out = append(out, m.Role+":"+m.Text)
	}
	return out
}

// shortSocketDir returns a directory short enough for a unix socket path.
func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "cdt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// serveOnce accepts one connection, records every line, and optionally replies.
func serveOnce(t *testing.T, path, reply string) <-chan []string {
	t.Helper()
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan []string, 1)
	go func() {
		conn, err := ln.Accept()
		ln.Close() // release the path before reporting, so a follow-up listener can bind it
		if err != nil {
			got <- nil
			return
		}
		defer conn.Close()
		var lines []string
		reader := bufio.NewReader(conn)
		for {
			line, err := reader.ReadString('\n')
			if strings.TrimSpace(line) != "" {
				lines = append(lines, strings.TrimSpace(line))
				if reply != "" {
					conn.Write([]byte(reply + "\n"))
				}
			}
			if err != nil || reply != "" {
				break
			}
		}
		got <- lines
	}()
	return got
}

func TestMakeIDIsStableAndAgentScoped(t *testing.T) {
	a := MakeID(Claude, "a1a82499-7882-4527-ab39-ff9522739499")
	if a != MakeID(Claude, "a1a82499-7882-4527-ab39-ff9522739499") {
		t.Fatal("same session produced different IDs")
	}
	if !strings.HasPrefix(a, "cc-") || len(a) != len("cc-")+8 {
		t.Fatalf("id = %q", a)
	}
	if a == MakeID(Codex, "a1a82499-7882-4527-ab39-ff9522739499") {
		t.Fatal("different agents must not share IDs")
	}
}

func TestResolve(t *testing.T) {
	idx := Index{Sessions: []Session{
		{ID: "cc-11111111", Agent: Claude, NativeID: "abc-1", Name: "alpha"},
		{ID: "cc-11112222", Agent: Claude, NativeID: "abd-2"},
		{ID: "cx-33333333", Agent: Codex, NativeID: "zzz/child-9", Subagent: true},
	}}
	cases := map[string]string{
		"cc-11111111": "cc-11111111", // exact ID
		"abd-2":       "cc-11112222", // exact native ID
		"cx-3":        "cx-33333333", // ID prefix
		"child-9":     "cx-33333333", // subagent's own native ID
		"ALPHA":       "cc-11111111", // name
	}
	for target, want := range cases {
		got, err := idx.Resolve(target)
		if err != nil || got.ID != want {
			t.Errorf("Resolve(%q) = %q, %v; want %q", target, got.ID, err, want)
		}
	}
	if _, err := idx.Resolve("cc-1111"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("ambiguous prefix err = %v", err)
	}
	if _, err := idx.Resolve("nope"); err == nil {
		t.Fatal("unknown target resolved")
	}
}

func TestParsePSAndLsof(t *testing.T) {
	procs := parsePS([]byte("  40825 32970 ttys012  Tue Nov  3 05:23:28 2026     claude --model x\n" +
		"55276     1 ??       Mon Nov  2 21:20:01 2026     codex app-server --managed-daemon\n"))
	p := procs[40825]
	if p.PPID != 32970 || p.TTY != "/dev/ttys012" || p.Command != "claude --model x" || p.Start.Day() != 3 {
		t.Fatalf("proc = %+v", p)
	}
	if procs[55276].TTY != "" {
		t.Fatalf("daemon tty = %q", procs[55276].TTY)
	}
	files := parseLsof([]byte("p55276\nf39\nn/x/a.lock\np91197\nf12\nn/x/b.lock\nn/x/a.lock\n"))
	if fmt.Sprint(files["/x/a.lock"]) != "[55276 91197]" || fmt.Sprint(files["/x/b.lock"]) != "[91197]" {
		t.Fatalf("lsof = %v", files)
	}
}

func TestClaudeDiscoverReadAndSend(t *testing.T) {
	h := newFakeHost(t)
	sockDir := shortSocketDir(t)
	socket := filepath.Join(sockDir, "40825.sock")
	h.procs[40825] = Process{PID: 40825, TTY: "/dev/ttys012", Command: "/opt/homebrew/bin/claude", Start: time.Now().Add(-time.Hour)}
	started := time.Now().Add(-time.Hour)
	h.write(".claude/sessions/40825.json", fmt.Sprintf(`{"pid":40825,"sessionId":"sess-1","cwd":"/work/app","startedAt":%d,"status":"busy","name":"app-1","entrypoint":"claude-desktop-3p","messagingSocketPath":%q}`, started.UnixMilli(), socket))
	h.write(".claude/sessions/40825.deadbeef.key", `{"peerToken":"0123456789abcdef0123456789abcdef"}`)
	// A registry entry whose process is gone must not be listed.
	h.write(".claude/sessions/999.json", `{"pid":999,"sessionId":"dead","cwd":"/work/old"}`)
	h.write(".claude/projects/-work-app/sess-1.jsonl", jsonl(
		map[string]any{"type": "user", "timestamp": "2026-11-03T05:20:00Z", "message": map[string]any{"content": "start the parser"}},
		map[string]any{"type": "system", "subtype": "compact_boundary", "content": "Conversation compacted", "timestamp": "2026-11-03T05:23:00Z",
			"compactMetadata": map[string]any{"trigger": "manual", "preTokens": 230802}},
		map[string]any{"type": "user", "isCompactSummary": true, "isVisibleInTranscriptOnly": true, "timestamp": "2026-11-03T05:22:59Z",
			"message": map[string]any{"role": "user", "content": "This session is being continued from a previous conversation.\nSummary: the parser is started."}},
		map[string]any{"type": "user", "timestamp": "2026-11-03T05:24:00Z", "message": map[string]any{"content": "fix the tests"}},
		map[string]any{"type": "user", "isMeta": true, "message": map[string]any{"content": "<system-reminder>ignored</system-reminder>"}},
		map[string]any{"type": "user", "isMeta": true, "origin": map[string]any{"kind": "peer", "from": "context-drop"},
			"message": map[string]any{"content": "Another Claude session sent a message:\nship it\n\nThis came from another Claude session — not typed by your user."}},
		// A message sent mid-turn is queued, then taken in at the next tool call, in a row that keeps the
		// time it was queued.
		map[string]any{"type": "queue-operation", "operation": "enqueue", "timestamp": "2026-11-03T05:24:30Z", "content": "and the docs"},
		map[string]any{"type": "queue-operation", "operation": "remove", "timestamp": "2026-11-03T05:26:00Z", "content": "and the docs"},
		map[string]any{"type": "attachment", "timestamp": "2026-11-03T05:24:30Z", "attachment": map[string]any{"type": "queued_command",
			"prompt": "and the docs", "commandMode": "prompt", "origin": map[string]any{"kind": "peer", "from": "cc-1"}, "isMeta": true}},
		map[string]any{"type": "assistant", "message": map[string]any{"content": []any{
			map[string]any{"type": "text", "text": "Running them now."},
			map[string]any{"type": "tool_use", "id": "toolu_1", "name": "Bash", "input": map[string]any{"command": "GH_TOKEN=ghp_0123456789abcdefghijABCDEFGHIJ go test ./...", "description": "Run tests"}},
		}}},
		map[string]any{"type": "user", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "is_error": true, "content": "Exit code 1\n--- FAIL: TestParse\n\n(more)"},
		}}},
		map[string]any{"type": "assistant", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_use", "id": "toolu_2", "name": "Read", "input": map[string]any{"file_path": "/work/app/.env"}},
		}}},
		map[string]any{"type": "user", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "toolu_2", "content": []any{map[string]any{"type": "text", "text": "API_KEY=abc"}}},
		}}},
		map[string]any{"type": "assistant", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_use", "id": "toolu_3", "name": "Bash", "input": map[string]any{"command": "env"}},
		}}},
		map[string]any{"type": "user", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "toolu_3", "content": "HOME=/home/x\nPATH=/bin\nOPENAI_API_KEY=sk-live"},
		}}},
		map[string]any{"type": "assistant", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_use", "id": "toolu_4", "name": "Bash", "input": map[string]any{"command": "grep DATABASE .env"}},
		}}},
		map[string]any{"type": "user", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "toolu_4", "content": "DATABASE_URL=postgres://admin:hunter2@db/prod"},
		}}},
	))
	h.write(".claude/projects/-work-app/sess-1/subagents/agent-a17.meta.json", `{"agentType":"Explore","description":"scan repo","finished":true}`)
	h.write(".claude/projects/-work-app/sess-1/subagents/agent-a17.jsonl", jsonl(map[string]any{"type": "user", "message": map[string]any{"content": "scan"}}))

	env := h.env()
	idx := Discover(context.Background(), env, []Provider{claudeProvider{}})
	if len(idx.Sessions) != 2 {
		t.Fatalf("sessions = %+v", idx.Sessions)
	}
	main, sub := idx.Sessions[0], idx.Sessions[1]
	if main.ID != MakeID(Claude, "sess-1") || main.Status != StatusWorking || main.Cwd != "/work/app" || main.Subagent || main.App != AppClaudeDesktop {
		t.Fatalf("main = %+v", main)
	}
	if !sub.Subagent || sub.ParentID != main.ID || sub.NativeID != "sess-1/a17" || sub.Name != "scan repo" || sub.Status != StatusIdle || sub.App != AppClaudeDesktop {
		t.Fatalf("sub = %+v", sub)
	}

	msgs, err := claudeProvider{}.Transcript(context.Background(), env, main)
	if err != nil {
		t.Fatal(err)
	}
	// Secrets stay out: a token in a command, a file tool's content, and an environment dump.
	// The compaction summary is a compaction, not a prompt.
	want := []string{"user:start the parser", "compacted(manual):This session is being continued from a previous conversation.\nSummary: the parser is started.",
		"user:fix the tests", "user:[from context-drop] ship it", "user:[from cc-1] and the docs", "assistant:Running them now.",
		"tool:Bash|GH_TOKEN=… go test ./...|Exit code 1 ⏎ --- FAIL: TestParse|true",
		"tool:Read|/work/app/.env||false",
		"tool:Bash|env||false",
		"tool:Bash|grep DATABASE .env|DATABASE_URL=postgres://…@db/prod|false"}
	if got := renderMessages(msgs); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("transcript =\n%s", strings.Join(got, "\n"))
	}
	if got := msgs[4].Time.Format(time.RFC3339); got != "2026-11-03T05:26:00Z" {
		t.Fatalf("the queued message reads as taken in at %s, want when it left the queue", got)
	}

	// A subagent message goes to the parent's socket with forwarding instructions.
	got := serveOnce(t, socket, "")
	recipient, err := Send(context.Background(), env, Providers(), idx, sub, "look at auth too", SendOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if recipient.ID != main.ID {
		t.Fatalf("recipient = %s", recipient.ID)
	}
	lines := <-got
	if len(lines) != 2 {
		t.Fatalf("frames = %q", lines)
	}
	var auth, user map[string]any
	json.Unmarshal([]byte(lines[0]), &auth)
	json.Unmarshal([]byte(lines[1]), &user)
	if auth["type"] != "auth" || auth["token"] != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("auth frame = %v", auth)
	}
	content := str(user, "message", "content")
	if user["type"] != "user" || user["session_id"] != "sess-1" || user["from"] != "context-drop" ||
		!strings.Contains(content, `SendMessage tool (to: "a17")`) || !strings.HasSuffix(content, "look at auth too") {
		t.Fatalf("user frame = %v", user)
	}
}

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
	if !child.Subagent || child.ParentID != MakeID(Codex, "open") || child.Name != "Zeno" {
		t.Fatalf("child = %+v", child)
	}
	private, _ := idx.Resolve("private")
	if private.Status != StatusIdle || private.Cwd != "/work/a" {
		t.Fatalf("private = %+v", private)
	}
	msgs, _ := codexProvider{}.Transcript(context.Background(), env, private)
	want := []string{"user:add a flag", "tool:exec_command|go test ./...|FAIL ./flags|true",
		"tool:apply_patch|Update /work/a/flags.go||false", "tool:exec_command|go test ./flags|(still running)|false", "assistant:Done."}
	if got := renderMessages(msgs); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("transcript =\n%s", strings.Join(got, "\n"))
	}

	if _, err := Send(context.Background(), env, Providers(), idx, private, "and docs", SendOptions{}); err != nil {
		t.Fatal(err)
	}
	cmd := strings.Join(h.commands[len(h.commands)-1], " ")
	if cmd != "codex queue --thread private --message and docs --remote ws://127.0.0.1:59770 --remote-auth-token-env "+codexTokenEnv {
		t.Fatalf("command = %q", cmd)
	}
	if fmt.Sprint(h.extraEnv[len(h.extraEnv)-1]) != "["+codexTokenEnv+"=s3cret]" {
		t.Fatalf("env = %v", h.extraEnv[len(h.extraEnv)-1])
	}
	if _, err := Send(context.Background(), env, Providers(), idx, child, "hi", SendOptions{}); err != nil {
		t.Fatal(err)
	}
	if cmd := strings.Join(h.commands[len(h.commands)-1], " "); cmd != "codex queue --thread child --message hi" {
		t.Fatalf("daemon command = %q", cmd)
	}
}

func TestPiExtensionRegistryAndSend(t *testing.T) {
	h := newFakeHost(t)
	socket := filepath.Join(shortSocketDir(t), "pi.sock")
	h.procs[98150] = Process{PID: 98150, Command: "node /opt/homebrew/bin/pi"}
	file := h.write(".pi/agent/sessions/--work-p--/s.jsonl", jsonl(
		map[string]any{"type": "session", "id": "pi-sess", "cwd": "/work/p"},
		map[string]any{"type": "message", "timestamp": "2026-11-03T05:43:00Z", "message": map[string]any{"role": "user", "content": "rename it"}},
		map[string]any{"type": "message", "message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "text", "text": "Checking."},
			map[string]any{"type": "toolCall", "id": "call_1", "name": "bash", "arguments": map[string]any{"command": "rg -n oldName", "timeout": 60}},
			map[string]any{"type": "toolCall", "id": "call_2", "name": "edit", "arguments": map[string]any{"path": "/work/p/a.go", "edits": []any{}}},
		}}},
		map[string]any{"type": "message", "message": map[string]any{"role": "toolResult", "toolCallId": "call_1", "isError": false,
			"content": []any{map[string]any{"type": "text", "text": "a.go:3: oldName()\nb.go:9: oldName()\nc.go:1: oldName()"}}}},
		map[string]any{"type": "message", "message": map[string]any{"role": "toolResult", "toolCallId": "call_2", "isError": false,
			"content": []any{map[string]any{"type": "text", "text": "Successfully replaced text"}}}},
		map[string]any{"type": "message", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "Renamed."}}}},
	))
	reg, _ := json.Marshal(piRegistry{PID: 98150, SessionID: "pi-sess", SessionFile: file, Cwd: "/work/p", Socket: socket, Status: "working", UpdatedAt: time.Now().UnixMilli()})
	h.write(".context-drop/pi/98150.json", string(reg))

	env := h.env()
	idx := Discover(context.Background(), env, []Provider{piProvider{}})
	if len(idx.Sessions) != 1 {
		t.Fatalf("sessions = %+v", idx.Sessions)
	}
	s := idx.Sessions[0]
	if s.ID != MakeID(Pi, "pi-sess") || s.Status != StatusWorking || s.Title != "rename it" {
		t.Fatalf("session = %+v", s)
	}
	msgs, _ := piProvider{}.Transcript(context.Background(), env, s)
	want := []string{"user:rename it", "assistant:Checking.", "tool:bash|rg -n oldName|a.go:3: oldName() ⏎ b.go:9: oldName()|false",
		"tool:edit|/work/p/a.go||false", "assistant:Renamed."}
	if got := renderMessages(msgs); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("transcript =\n%s", strings.Join(got, "\n"))
	}

	got := serveOnce(t, socket, `{"ok":true}`)
	if _, err := Send(context.Background(), env, Providers(), idx, s, "also the tests", SendOptions{}); err != nil {
		t.Fatal(err)
	}
	if lines := <-got; len(lines) != 1 || lines[0] != `{"text":"also the tests","type":"user"}` {
		t.Fatalf("frames = %q", lines)
	}

	got = serveOnce(t, socket, `{"ok":false,"error":"busy"}`)
	if _, err := Send(context.Background(), env, Providers(), idx, s, "again", SendOptions{}); err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("refusal err = %v", err)
	}
	<-got
}

func TestPiWithoutExtensionUsesNewestSessionFile(t *testing.T) {
	h := newFakeHost(t)
	start := time.Now().Add(-time.Minute)
	h.procs[700] = Process{PID: 700, Command: "pi", Start: start}
	h.cwds[700] = "/work/q"
	old := h.write(".pi/agent/sessions/--work-q--/old.jsonl", jsonl(map[string]any{"type": "session", "id": "old"}))
	os.Chtimes(old, start.Add(-time.Hour), start.Add(-time.Hour))
	h.write(".pi/agent/sessions/--work-q--/new.jsonl", jsonl(map[string]any{"type": "session", "id": "new"}))

	idx := Discover(context.Background(), h.env(), []Provider{piProvider{}})
	if len(idx.Sessions) != 1 || idx.Sessions[0].NativeID != "new" || !strings.HasPrefix(idx.Sessions[0].Delivery, "unavailable") {
		t.Fatalf("sessions = %+v", idx.Sessions)
	}
}

func TestOpenCodeLiveRuleAndSend(t *testing.T) {
	h := newFakeHost(t)
	clientStart := time.Now().Add(-10 * time.Minute)
	h.procs[1] = Process{PID: 1, Command: "/Users/x/.opencode/bin/opencode serve --service"}
	h.procs[2] = Process{PID: 2, TTY: "/dev/ttys013", Command: "opencode", Start: clientStart}
	dir := t.TempDir()
	h.cwds[2] = dir
	ms := func(t time.Time) int64 { return t.UnixMilli() }
	h.respond = func(args []string) ([]byte, error) {
		path := args[3]
		switch {
		case path == "/api/session/active":
			return []byte(`{"data":{"ses_busy":{"type":"running"}}}`), nil
		case strings.HasPrefix(path, "/api/session?") && strings.Contains(path, "parentID=ses_viewed"):
			return []byte(fmt.Sprintf(`{"data":[{"id":"ses_child","parentID":"ses_viewed","time":{"created":%d,"updated":%d},"location":{"directory":%q}}]}`,
				ms(clientStart), ms(time.Now()), dir)), nil
		case strings.HasPrefix(path, "/api/session?") && strings.Contains(path, "parentID="):
			return []byte(`{"data":[]}`), nil
		case strings.HasPrefix(path, "/api/session?"):
			return []byte(fmt.Sprintf(`{"data":[
				{"id":"ses_viewed","title":"Viewed","time":{"created":1,"updated":%[1]d,"viewed":%[1]d},"location":{"directory":%[3]q}},
				{"id":"ses_stale","time":{"created":1,"updated":%[2]d,"viewed":%[2]d},"location":{"directory":%[3]q}},
				{"id":"ses_busy","time":{"created":1,"updated":1},"location":{"directory":"/elsewhere"}}
			]}`, ms(time.Now()), ms(clientStart.Add(-time.Hour)), dir)), nil
		case strings.HasSuffix(path, "/prompt"):
			return []byte(`{"data":{}}`), nil
		case strings.HasPrefix(path, "/api/session/ses_viewed/message"): // newest first
			return []byte(`{"data":[
				{"type":"assistant","time":{"created":3},"content":[
					{"type":"text","text":"Looking."},
					{"type":"tool","name":"read","state":{"status":"error","input":{"path":"app/v1.py"},"error":{"message":"File not found: app/v1.py"}}},
					{"type":"tool","name":"glob","state":{"status":"completed","input":{"pattern":"**/Dockerfile*","path":"/w"},"content":[{"type":"text","text":"/w/Dockerfile"}]}},
					{"type":"tool","name":"bash","state":{"status":"running","input":{"command":"make build"}}},
					{"type":"reasoning","text":"thinking"}]},
				{"type":"idle","time":{"created":2}},
				{"type":"user","time":{"created":1},"text":"where is the API built?"}]}`), nil
		}
		return nil, fmt.Errorf("unexpected %v", args)
	}
	env := h.env()
	env.Getenv = func(key string) string {
		if key == "CONTEXT_DROP_OPENCODE_BIN" {
			return "opencode-test"
		}
		return ""
	}
	idx := Discover(context.Background(), env, []Provider{openCodeProvider{}})
	if len(idx.Warnings) > 0 {
		t.Fatal(idx.Warnings)
	}
	var ids []string
	for _, s := range idx.Sessions {
		ids = append(ids, s.NativeID+":"+s.Status)
	}
	if strings.Join(ids, ",") != "ses_busy:working,ses_viewed:idle,ses_child:idle" {
		t.Fatalf("live = %v", ids)
	}
	viewed, _ := idx.Resolve("ses_viewed")
	msgs, err := openCodeProvider{}.Transcript(context.Background(), env, viewed)
	want := []string{"user:where is the API built?", "assistant:Looking.", "tool:read|app/v1.py|File not found: app/v1.py|true",
		"tool:glob|**/Dockerfile*|/w/Dockerfile|false", "tool:bash|make build||false"}
	if got := renderMessages(msgs); err != nil || strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("transcript (%v) =\n%s", err, strings.Join(got, "\n"))
	}
	// Every message steers. ses_viewed's newest message is a turn still under way
	// although the service runs nothing: a standalone OpenCode is running it, so
	// the service must leave the message for that turn to take, not run it itself.
	for id, want := range map[string]string{
		"ses_child":  `{"delivery":"steer","text":"check logs"}`,
		"ses_busy":   `{"delivery":"steer","text":"check logs"}`,
		"ses_viewed": `{"delivery":"steer","resume":false,"text":"check logs"}`,
	} {
		s, _ := idx.Resolve(id)
		if _, err := Send(context.Background(), env, Providers(), idx, s, "check logs", SendOptions{}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(h.commands[len(h.commands)-1], " "); got != "opencode-test api POST /api/session/"+id+"/prompt -d "+want {
			t.Errorf("prompt = %q", got)
		}
	}
}

// The daemon runs with the PATH it was installed with, which often lacks ~/.opencode/bin, where
// OpenCode's installer puts the command. It runs the service's own executable then, or the installer's.
func TestOpenCodeIsFoundOffThePath(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	sessions := func(h *fakeHost) []string {
		h.respond = func(args []string) ([]byte, error) {
			switch path := args[3]; {
			case path == "/api/session/active":
				return []byte(`{"data":{"ses_busy":{"type":"running"}}}`), nil
			case strings.Contains(path, "parentID="):
				return []byte(`{"data":[]}`), nil
			case strings.HasPrefix(path, "/api/session?"):
				return []byte(`{"data":[{"id":"ses_busy","time":{"created":1,"updated":1},"location":{"directory":"/w"}}]}`), nil
			}
			return nil, fmt.Errorf("unexpected %v", args)
		}
		var ids []string
		for _, s := range Discover(context.Background(), h.env(), []Provider{openCodeProvider{}}).Sessions {
			ids = append(ids, s.NativeID)
		}
		return ids
	}

	h := newFakeHost(t)
	h.procs[1] = Process{PID: 1, Command: "/Users/x/.opencode/bin/opencode serve --service"}
	if got := sessions(h); strings.Join(got, ",") != "ses_busy" {
		t.Fatalf("sessions = %v", got)
	}
	if got := h.commands[0][0]; got != "/Users/x/.opencode/bin/opencode" {
		t.Fatalf("ran %q", got)
	}

	// A service started by name: the installer's command.
	h = newFakeHost(t)
	h.procs[1] = Process{PID: 1, Command: "opencode serve --service"}
	installed := filepath.Join(h.home, ".opencode", "bin", "opencode")
	os.MkdirAll(filepath.Dir(installed), 0o755)
	os.WriteFile(installed, []byte("#!/bin/sh\n"), 0o755)
	if got := sessions(h); strings.Join(got, ",") != "ses_busy" || h.commands[0][0] != installed {
		t.Fatalf("sessions = %v, ran %v", got, h.commands)
	}

	// Neither: nothing is run.
	h = newFakeHost(t)
	h.procs[1] = Process{PID: 1, Command: "opencode serve --service"}
	if got := sessions(h); len(got) != 0 || len(h.commands) != 0 {
		t.Fatalf("sessions = %v, ran %v", got, h.commands)
	}
}

func TestOpenCodeNeverStartsTheService(t *testing.T) {
	h := newFakeHost(t)
	h.procs[2] = Process{PID: 2, Command: "opencode"}
	idx := Discover(context.Background(), h.env(), []Provider{openCodeProvider{}})
	if len(idx.Sessions) != 0 || len(h.commands) != 0 {
		t.Fatalf("sessions = %v commands = %v", idx.Sessions, h.commands)
	}
}

// scriptedProvider returns one transcript per Discover call.
type scriptedProvider struct {
	polls  *int
	frames [][]Message
}

func (p scriptedProvider) Kind() string { return Claude }
func (p scriptedProvider) Discover(context.Context, *Env) ([]Session, error) {
	*p.polls++
	return []Session{{ID: "cc-1", Agent: Claude, NativeID: "1", Status: StatusIdle}}, nil
}
func (p scriptedProvider) Transcript(context.Context, *Env, Session) ([]Message, error) {
	i := *p.polls - 1
	if i >= len(p.frames) {
		i = len(p.frames) - 1
	}
	return p.frames[i], nil
}
func (scriptedProvider) Send(context.Context, *Env, Session, string, SendOptions) error { return nil }

func TestWaitForReplyIgnoresTheTurnTheMessageWasQueuedBehind(t *testing.T) {
	sent := time.Now()
	earlier := []Message{
		{Role: "user", Text: "refactor auth", Time: sent.Add(-time.Minute)},
		{Role: "assistant", Text: "Refactor finished.", Time: sent.Add(time.Second)}, // the busy turn ends after the send
	}
	withReply := append(append([]Message{}, earlier...),
		Message{Role: "user", Text: "[from context-drop] now   run\nthe tests", Time: sent.Add(2 * time.Second)},
		Message{Role: "assistant", Text: "Tests pass.", Time: sent.Add(3 * time.Second)},
	)
	polls := 0
	p := scriptedProvider{polls: &polls, frames: [][]Message{earlier, earlier, withReply}}
	msgs, _, err := WaitForReply(context.Background(), func() (*Env, error) { return &Env{}, nil }, []Provider{p},
		Session{ID: "cc-1", Agent: Claude}, WaitOptions{Sent: "now run the tests", Since: sent.Add(-5 * time.Second), Interval: time.Millisecond, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if polls != 3 || len(msgs) != 2 || msgs[1].Text != "Tests pass." {
		t.Fatalf("polls=%d msgs=%+v", polls, msgs)
	}
}

func TestPiIgnoresRegistryOfReusedPID(t *testing.T) {
	h := newFakeHost(t)
	h.procs[555] = Process{PID: 555, Command: "/usr/sbin/cron", Start: time.Now()}
	reg, _ := json.Marshal(piRegistry{PID: 555, SessionID: "stale", Socket: "/tmp/none.sock", UpdatedAt: time.Now().Add(-24 * time.Hour).UnixMilli()})
	h.write(".context-drop/pi/555.json", string(reg))
	if idx := Discover(context.Background(), h.env(), []Provider{piProvider{}}); len(idx.Sessions) != 0 {
		t.Fatalf("sessions = %+v", idx.Sessions)
	}
}

func TestWaitForReplyIgnoresAnEarlierIdenticalPrompt(t *testing.T) {
	// Transcripts without timestamps cannot be filtered by time, so the
	// pre-send match count is what separates the old "continue" from the new one.
	before := []Message{{Role: "user", Text: "continue"}, {Role: "assistant", Text: "old answer"}}
	after := append(append([]Message{}, before...), Message{Role: "user", Text: "continue"}, Message{Role: "assistant", Text: "new answer"})
	polls := 0
	p := scriptedProvider{polls: &polls, frames: [][]Message{before, before, after}}
	msgs, _, err := WaitForReply(context.Background(), func() (*Env, error) { return &Env{}, nil }, []Provider{p},
		Session{ID: "cc-1", Agent: Claude}, WaitOptions{Sent: "continue", PriorMatches: SentMatches(before, "continue", time.Time{}),
			Interval: time.Millisecond, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if polls != 3 || len(msgs) != 2 || msgs[1].Text != "new answer" {
		t.Fatalf("polls=%d msgs=%+v", polls, msgs)
	}
}

// renamingProvider reports one live process whose session ID changes after the
// first poll, as a Pi session does once it writes its session file.
type renamingProvider struct{ polls *int }

func (p renamingProvider) Kind() string { return Pi }
func (p renamingProvider) Discover(context.Context, *Env) ([]Session, error) {
	*p.polls++
	native := "pid-77-100"
	if *p.polls > 1 {
		native = "file-session"
	}
	return []Session{{ID: MakeID(Pi, native), Agent: Pi, NativeID: native, PID: 77, StartedAt: time.Unix(100, 0), Status: StatusIdle}}, nil
}
func (p renamingProvider) Transcript(context.Context, *Env, Session) ([]Message, error) {
	if *p.polls < 2 {
		return nil, nil
	}
	return []Message{{Role: "user", Text: "hello pi"}, {Role: "assistant", Text: "hi"}}, nil
}
func (renamingProvider) Send(context.Context, *Env, Session, string, SendOptions) error { return nil }

func TestWaitForReplyFollowsAPiSessionWhoseIDChanges(t *testing.T) {
	polls := 0
	start := Session{ID: MakeID(Pi, "pid-77-100"), Agent: Pi, NativeID: "pid-77-100", PID: 77, StartedAt: time.Unix(100, 0)}
	msgs, final, err := WaitForReply(context.Background(), func() (*Env, error) { return &Env{}, nil }, []Provider{renamingProvider{&polls}},
		start, WaitOptions{Sent: "hello pi", Interval: time.Millisecond, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if final.NativeID != "file-session" || len(msgs) != 2 || msgs[1].Text != "hi" {
		t.Fatalf("final=%+v msgs=%+v", final, msgs)
	}
}

func TestSenderLineNamesWhoSentAMessage(t *testing.T) {
	for _, c := range []struct {
		opts SendOptions
		want string
	}{
		{SendOptions{}, ""},
		{SendOptions{From: "laptop"}, "[context-drop] From laptop."},
		{SendOptions{From: "laptop", ReplyTo: "laptop/cc-1a2b3c4d"}, `[context-drop] Agent laptop/cc-1a2b3c4d, not your user. Reply only if you have something it needs (an answer, a result, a question), not to acknowledge: cdrop send laptop/cc-1a2b3c4d "..."`},
	} {
		if got := senderLine(c.opts); got != c.want {
			t.Errorf("senderLine(%+v) = %q, want %q", c.opts, got, c.want)
		}
	}
}

func TestKindOfASessionIDComesFromItsPrefix(t *testing.T) {
	for id, want := range map[string]string{"cc-1b09be6d": Claude, "cx-00000001": Codex, "pi-00000001": Pi, "oc-00000001": OpenCode, "zz-00000001": "", "": ""} {
		if got := KindOf(id); got != want {
			t.Errorf("KindOf(%q) = %q, want %q", id, got, want)
		}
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
	if _, err := Send(context.Background(), h.env(), Providers(), idx, got["fresh-bare"], "ping", SendOptions{}); err != nil {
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
	h.procs[500] = Process{PID: 500, PPID: 300, Command: "context-drop list"}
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

func TestLauncherKindTellsALaunchFromAnotherCommand(t *testing.T) {
	for command, want := range map[string]string{
		"cdrop claude --resume x":            Claude,
		"/opt/bin/cdrop codex":               Codex,
		"context-drop pi -p hi":              Pi,
		"cdrop dari claude --continue":       Claude,
		"/Users/u/.local/bin/cdrop dari agy": Antigravity,
		"cdrop list":                         "",
		"cdrop send claude hello":            "",
		"cdrop start codex --prompt hi":      "",
		"cdrop --json claude":                "",
		"cdrop dari status":                  "",
		"cdrop dari --profile work claude":   "",
		"dari claude":                        "",
		"cdrop":                              "",
	} {
		if got, ok := LauncherKind(command); got != want || ok != (want != "") {
			t.Errorf("LauncherKind(%q) = %q, %v, want %q", command, got, ok, want)
		}
	}
	// An agent whose parent starts it through a program is that launch's agent, not a question's run.
	procs := map[int]Process{
		10: {PID: 10, PPID: 1, Command: "cdrop dari claude"},
		11: {PID: 11, PPID: 10, Command: "claude"},
		20: {PID: 20, PPID: 1, Command: "cdrop mcp"},
		21: {PID: 21, PPID: 20, Command: "claude"},
	}
	if isAskRun(procs, 11) || !isAskRun(procs, 21) {
		t.Fatalf("isAskRun: under a launch through a program %v, under `cdrop mcp` %v", isAskRun(procs, 11), isAskRun(procs, 21))
	}
}
