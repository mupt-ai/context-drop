package agents

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core/agentapi"
)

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
	if s.ID != agentapi.MakeID(agentapi.Pi, "pi-sess") || s.Status != agentapi.StatusWorking || s.Title != "rename it" {
		t.Fatalf("session = %+v", s)
	}
	msgs, _ := piProvider{}.Transcript(context.Background(), env, s)
	want := []string{"user:rename it", "assistant:Checking.", "tool:bash|rg -n oldName|a.go:3: oldName() ⏎ b.go:9: oldName()|false",
		"tool:edit|/work/p/a.go||false", "assistant:Renamed."}
	if got := renderMessages(msgs); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("transcript =\n%s", strings.Join(got, "\n"))
	}

	got := serveOnce(t, socket, `{"ok":true}`)
	if _, _, err := Send(context.Background(), env, Providers(), idx, s, "also the tests", SendOptions{}); err != nil {
		t.Fatal(err)
	}
	if lines := <-got; len(lines) != 1 || lines[0] != `{"text":"also the tests","type":"user"}` {
		t.Fatalf("frames = %q", lines)
	}

	got = serveOnce(t, socket, `{"ok":false,"error":"busy"}`)
	if _, _, err := Send(context.Background(), env, Providers(), idx, s, "again", SendOptions{}); err == nil || !strings.Contains(err.Error(), "busy") {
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

func TestPiIgnoresRegistryOfReusedPID(t *testing.T) {
	h := newFakeHost(t)
	h.procs[555] = Process{PID: 555, Command: "/usr/sbin/cron", Start: time.Now()}
	reg, _ := json.Marshal(piRegistry{PID: 555, SessionID: "stale", Socket: "/tmp/none.sock", UpdatedAt: time.Now().Add(-24 * time.Hour).UnixMilli()})
	h.write(".context-drop/pi/555.json", string(reg))
	if idx := Discover(context.Background(), h.env(), []Provider{piProvider{}}); len(idx.Sessions) != 0 {
		t.Fatalf("sessions = %+v", idx.Sessions)
	}
}

func TestPiOwnerDecision(t *testing.T) {
	h := newFakeHost(t)
	socket := filepath.Join(shortSocketDir(t), "pi.sock")
	h.procs[123] = Process{PID: 123, Command: "pi"}
	reg, _ := json.Marshal(piRegistry{PID: 123, Socket: socket, SessionID: "session", Status: "blocked", UpdatedAt: time.Now().UnixMilli(), Decision: &Approval{ID: "new", Prompt: "Continue?"}})
	h.write(".context-drop/pi/123.json", string(reg))
	env := h.env()
	s := Discover(t.Context(), env, []Provider{piProvider{}}).Sessions[0]
	a, err := PendingApproval(t.Context(), env, s)
	if err != nil || s.Status != agentapi.StatusBlocked || a == nil || a.Prompt != "Continue?" {
		t.Fatal(a, err, s.Status)
	}
	if err := Decide(t.Context(), env, s, "old", true, ""); err != ErrNotAsking {
		t.Fatal(err)
	}
	got := serveOnce(t, socket, `{"ok":true}`)
	if err := Decide(t.Context(), env, s, "new", false, "wait"); err != nil {
		t.Fatal(err)
	}
	if lines := <-got; len(lines) != 1 || lines[0] != `{"allow":false,"id":"new","reason":"wait","session":"session","type":"decision"}` {
		t.Fatal(lines)
	}
	got = serveOnce(t, socket, `{"ok":false,"stale":true}`)
	if err := Decide(t.Context(), env, s, "new", true, ""); err != ErrNotAsking {
		t.Fatal(err)
	}
	<-got
}
