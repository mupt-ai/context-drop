package devin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestMain makes the test binary stand in for `devin acp --cloud`: with FAKE_DEVIN_ACP set it speaks the
// parts of ACP the CLI backend uses, keeping its sessions in the folder FAKE_DEVIN_DIR so that separate
// runs share them, as separate runs share Devin's cloud.
func TestMain(m *testing.M) {
	if dir := os.Getenv("FAKE_DEVIN_ACP"); dir != "" {
		fakeACP(dir)
		return
	}
	os.Exit(m.Run())
}

type fakeSession struct {
	Msgs      [][2]string `json:"msgs"` // source, text
	Cancelled bool        `json:"cancelled"`
}

func fakeACP(dir string) {
	path := filepath.Join(dir, "sessions.json")
	load := func() map[string]*fakeSession {
		s := map[string]*fakeSession{}
		if data, err := os.ReadFile(path); err == nil {
			_ = json.Unmarshal(data, &s)
		}
		return s
	}
	save := func(s map[string]*fakeSession) {
		data, _ := json.Marshal(s)
		_ = os.WriteFile(path, data, 0o600)
	}
	out := bufio.NewWriter(os.Stdout)
	send := func(v any) {
		data, _ := json.Marshal(v)
		out.Write(append(data, '\n'))
		out.Flush()
	}
	update := func(id, kind, text string, n int) {
		send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": id,
			"update": map[string]any{"sessionUpdate": kind, "content": map[string]any{"type": "text", "text": text},
				"_meta": map[string]any{"cognition.ai/eventId": fmt.Sprintf("event-%d", n), "cognition.ai/createdAtMs": 1796706965200 + n,
					"cognition.ai/sender": map[string]any{"name": "avyay"}}}}})
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				SessionID string `json:"sessionId"`
				Prompt    []struct {
					Text string `json:"text"`
				} `json:"prompt"`
			} `json:"params"`
		}
		_ = json.Unmarshal(sc.Bytes(), &req)
		reply := func(result any) {
			send(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(req.ID), "result": result})
		}
		sessions := load()
		id := req.Params.SessionID
		switch req.Method {
		case "initialize":
			reply(map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{"loadSession": true}})
		case "session/new":
			id = fmt.Sprintf("devin-%d", len(sessions)+1)
			sessions[id] = &fakeSession{}
			save(sessions)
			reply(map[string]any{"sessionId": id, "_meta": map[string]any{"cognition.ai/orgId": "org-fake"}})
		case "session/load":
			s := sessions[id]
			if s == nil {
				send(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(req.ID), "error": map[string]any{"code": -32602, "message": "no such session"}})
				continue
			}
			for i, m := range s.Msgs {
				kind := "agent_message_chunk"
				if m[0] == "user" {
					kind = "user_message_chunk"
				}
				update(id, kind, m[1], i)
			}
			reply(map[string]any{})
		case "session/prompt":
			s := sessions[id]
			text := req.Params.Prompt[0].Text
			s.Msgs = append(s.Msgs, [2]string{"user", text}, [2]string{"devin", "done: " + text})
			save(sessions)
			update(id, "user_message_chunk", text, len(s.Msgs)-2)
			time.Sleep(100 * time.Millisecond)
			update(id, "agent_message_chunk", "done: "+text, len(s.Msgs)-1)
			reply(map[string]any{"stopReason": "end_turn"})
		case "session/cancel":
			if s := sessions[id]; s != nil {
				s.Cancelled = true
				save(sessions)
			}
		case "session/list":
			var list []any
			for sid, s := range sessions {
				enum := "blocked"
				if s.Cancelled {
					enum = "working"
				}
				list = append(list, map[string]any{"sessionId": sid, "title": "t-" + sid, "updatedAt": "2026-12-08T05:15:18.269580+00:00",
					"_meta": map[string]any{"cognition.ai/sessionStatus": "running", "cognition.ai/statusEnum": enum, "cognition.ai/isArchived": false}})
			}
			reply(map[string]any{"sessions": list})
		default:
			send(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(req.ID), "error": map[string]any{"code": -32601, "message": "Method not found: " + req.Method}})
		}
	}
}

func fakeCLI(t *testing.T) (*CLI, string) {
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return &CLI{Bin: exe, Env: []string{"FAKE_DEVIN_ACP=" + dir}, Grace: 20 * time.Millisecond}, dir
}

// A session is started, listed, read, messaged, and stopped through the CLI's ACP relay, one short-lived
// process per call.
func TestCLIBackendLifecycle(t *testing.T) {
	cli, dir := fakeCLI(t)
	ctx := context.Background()
	s, err := cli.Create(ctx, CreateRequest{Prompt: "fix CI"})
	if err != nil {
		t.Fatal(err)
	}
	if s.ID != "devin-1" || s.OrgID != "org-fake" || s.URL != "https://app.devin.ai/sessions/1" {
		t.Fatalf("created %+v", s)
	}
	got, err := cli.Statuses(ctx, []string{"devin-1", "devin-9"})
	if err != nil {
		t.Fatal(err)
	}
	if l, ok := got["devin-1"]; !ok || l.Session.Status != StatusRunning || l.Session.StatusDetail != DetailWaitingForUser || l.Session.Title != "t-devin-1" {
		t.Fatalf("statuses = %+v", got)
	}
	if _, ok := got["devin-9"]; ok {
		t.Fatal("a session Devin does not list was reported")
	}
	if err := cli.Send(ctx, "devin-1", "add a test"); err != nil {
		t.Fatal(err)
	}
	msgs, err := cli.Messages(ctx, "devin-1")
	if err != nil {
		t.Fatal(err)
	}
	want := [][2]string{{"user", "fix CI"}, {"devin", "done: fix CI"}, {"user", "add a test"}, {"devin", "done: add a test"}}
	if len(msgs) != len(want) {
		t.Fatalf("messages = %+v", msgs)
	}
	for i, w := range want {
		if msgs[i].Source != w[0] || msgs[i].Text != w[1] || Time(msgs[i].CreatedAt).IsZero() || msgs[i].EventID == "" {
			t.Fatalf("message %d = %+v, want %v", i, msgs[i], w)
		}
	}
	if _, err := cli.Stop(ctx, "devin-1"); err != nil {
		t.Fatal(err)
	}
	var kept map[string]fakeSession
	data, _ := os.ReadFile(filepath.Join(dir, "sessions.json"))
	_ = json.Unmarshal(data, &kept)
	if !kept["devin-1"].Cancelled {
		t.Fatal("stop did not cancel the turn")
	}
}

func TestCLIBackendWithoutTheCLI(t *testing.T) {
	_, err := (&CLI{Bin: filepath.Join(t.TempDir(), "no-devin")}).Create(context.Background(), CreateRequest{Prompt: "x"})
	if !errors.Is(err, ErrNoCLI) {
		t.Fatalf("err = %v", err)
	}
}

func TestCLIBackendRefusesSessionsDevinDoesNotHave(t *testing.T) {
	cli, _ := fakeCLI(t)
	if _, err := cli.Messages(context.Background(), "devin-404"); err == nil {
		t.Fatal("loaded a session that does not exist")
	}
}
