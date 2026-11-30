package agents

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// museRow is one transcript line in Muse Code's format: a run event.
func museRow(ts int64, payloadType string, payload map[string]any) map[string]any {
	return map[string]any{"payload_type": payloadType, "recorded_at": float64(ts), "payload": payload}
}

func museRun(ev map[string]any) map[string]any {
	return map[string]any{"kind": "run", "run_id": "r1", "event": ev}
}

// museTranscriptFile writes rows as a session.jsonl where Muse keeps them.
func museTranscriptFile(t *testing.T, home, id string, rows []map[string]any) string {
	t.Helper()
	dir := filepath.Join(home, ".local", "share", "muse", "sessions", "2026", "11", "30", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, r := range rows {
		line, _ := json.Marshal(r)
		b.Write(line)
		b.WriteByte('\n')
	}
	path := filepath.Join(dir, "session.jsonl")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func museRows() []map[string]any {
	return []map[string]any{
		museRow(1796076386000000, "runtime.session.metadata", map[string]any{"kind": "metadata", "record": map[string]any{"workspace_root": "/work/repo"}}),
		museRow(1796076386061006, "runtime.session", museRun(map[string]any{"kind": "started", "prompt": "list the files"})),
		museRow(1796076386070000, "runtime.session", museRun(map[string]any{"kind": "assistant_tool_calls_committed", "tool_calls": []any{
			map[string]any{"id": "fc_1", "call_id": "call_1", "name": "bash", "args": `{"command":"ls","description":"list"}`},
		}})),
		museRow(1796076386080000, "runtime.session", museRun(map[string]any{"kind": "tool_result_batch_committed", "results": []any{
			map[string]any{"tool_call_id": "call_1", "text": `{"command":"ls","exit_code":0,"terminal_status":"completed","output":"a.txt\nb.txt\n"}`},
		}})),
		museRow(1796076386090000, "runtime.session", museRun(map[string]any{"kind": "assistant_message_committed", "text": "a.txt and b.txt"})),
		museRow(1796076386100000, "runtime.session", museRun(map[string]any{"kind": "terminal", "terminal": "completed"})),
	}
}

func TestMuseInspectReadsTitleDirectoryAndStatus(t *testing.T) {
	rows := museRows()
	info := museInspect(rows)
	if info.cwd != "/work/repo" || info.title != "list the files" || info.status != StatusIdle {
		t.Fatalf("info = %+v", info)
	}
	// A started run with no terminal event yet is working.
	working := museInspect(rows[:2])
	if working.status != StatusWorking {
		t.Fatalf("status while running = %q", working.status)
	}
}

func TestMuseTranscriptKeepsPromptsRepliesAndToolResults(t *testing.T) {
	msgs, err := museProvider{}.Transcript(context.Background(), nil, Session{Transcript: museTranscriptFile(t, t.TempDir(), "s1", museRows())})
	if err != nil {
		t.Fatal(err)
	}
	var roles []string
	for _, m := range msgs {
		roles = append(roles, m.Role)
	}
	if strings.Join(roles, ",") != "user,tool,assistant" {
		t.Fatalf("roles = %v", roles)
	}
	tool := msgs[1].Tool
	if tool.Name != "bash" || tool.Input != "ls" || tool.Result != "a.txt ⏎ b.txt" || tool.Failed {
		t.Fatalf("tool = %+v", tool)
	}
	if msgs[2].Text != "a.txt and b.txt" {
		t.Fatalf("reply = %q", msgs[2].Text)
	}
}

func TestMuseTranscriptReadsFramedRecords(t *testing.T) {
	inner := museRow(1796076386061006, "runtime.session", museRun(map[string]any{"kind": "started", "prompt": "framed"}))
	line, _ := json.Marshal(inner)
	frame := map[string]any{"retained_frame": "session_permission_transaction", "children": []any{
		map[string]any{"child_index": 0, "record_json": string(line)},
	}}
	rows := museRecords([]map[string]any{frame})
	if len(rows) != 1 || str(obj(rows[0], "payload", "event"), "prompt") != "framed" {
		t.Fatalf("records = %v", rows)
	}
}

func TestMuseToolOutputFailure(t *testing.T) {
	out, failed := museToolOutput(`{"exit_code":2,"output":"boom"}`)
	if out != "boom" || !failed {
		t.Fatalf("out=%q failed=%v", out, failed)
	}
	raw, failed := museToolOutput("plain text")
	if raw != "plain text" || failed {
		t.Fatalf("raw=%q failed=%v", raw, failed)
	}
}

func TestMuseDiscoverListsLiveSessions(t *testing.T) {
	home := t.TempDir()
	id := "01a22e8f-655a-7ec2-82f2-ed216124f95e"
	museTranscriptFile(t, home, id, museRows())
	procs := map[int]Process{}
	env := &Env{
		Home: home,
		// A fake binary, so the test does not depend on Muse being installed.
		Getenv: func(k string) string {
			if k == "CONTEXT_DROP_MUSE_BIN" {
				return "/fake/bin/muse"
			}
			return ""
		},
		Processes: func(context.Context) (map[int]Process, error) { return procs, nil },
		Run: func(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
			if !strings.HasSuffix(name, "muse") {
				return nil, errors.New("no multiplexer in tests")
			}
			return []byte(`{"sessions":[{"sessionId":"` + id + `","name":"indigo-nova","workspaceLabel":"repo"}]}`), nil
		},
	}
	// The registry's PID now belongs to an unrelated process: it must not be used.
	if err := os.MkdirAll(filepath.Join(home, ".local", "share", "muse", "runtime", "muse", "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	reg := filepath.Join(home, ".local", "share", "muse", "runtime", "muse", "sessions", id+".json")
	if err := os.WriteFile(reg, []byte(`{"process_generation_hint":"pid=4242"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	procs[4242] = Process{PID: 4242, Command: "/usr/bin/some-other-tool"}
	sessions, err := museProvider{}.Discover(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("sessions = %+v", sessions)
	}
	if sessions[0].PID != 0 {
		t.Fatalf("reused PID accepted: %+v", sessions[0])
	}
	// And once the PID belongs to Muse, it is used.
	procs[4242] = Process{PID: 4242, Command: "/Users/x/.local/bin/muse-bin-1.4.25 --provider meta"}
	sessions, err = museProvider{}.Discover(context.Background(), env)
	if err != nil || len(sessions) != 1 || sessions[0].PID != 4242 {
		t.Fatalf("live muse PID not used: %+v, %v", sessions, err)
	}
	s := sessions[0]
	if s.Agent != Muse || s.NativeID != id || s.Name != "indigo-nova" || s.Cwd != "/work/repo" || s.Status != StatusIdle {
		t.Fatalf("session = %+v", s)
	}
	if s.ID != MakeID(Muse, id) || !strings.HasPrefix(s.ID, "mu-") {
		t.Fatalf("id = %q", s.ID)
	}
	if KindOf(s.ID) != Muse {
		t.Fatalf("KindOf(%q) = %q", s.ID, KindOf(s.ID))
	}
}

func TestMuseSendNeedsAPane(t *testing.T) {
	err := museProvider{}.Send(context.Background(), &Env{}, Session{ID: "mu-1"}, "hi", SendOptions{})
	if err == nil || !strings.Contains(err.Error(), "own terminal") {
		t.Fatalf("err = %v", err)
	}
}
