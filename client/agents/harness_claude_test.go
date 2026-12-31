package agents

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

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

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
		map[string]any{"type": "user", "sessionId": "sess-1", "timestamp": "2026-11-03T05:20:00Z", "message": map[string]any{"content": "start the parser"}},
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
		map[string]any{"type": "assistant", "message": map[string]any{"id": "msg_1", "content": []any{
			map[string]any{"type": "text", "text": "Running them now."},
			map[string]any{"type": "tool_use", "id": "toolu_1", "name": "Bash", "input": map[string]any{"command": "GH_TOKEN=ghp_0123456789abcdefghijABCDEFGHIJ go test ./...", "description": "Run tests"}},
		}}},
		map[string]any{"type": "user", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "is_error": true, "content": "Exit code 1\n--- FAIL: TestParse\n\n(more)"},
		}}},
		map[string]any{"type": "assistant", "message": map[string]any{"id": "msg_2", "content": []any{
			map[string]any{"type": "tool_use", "id": "toolu_2", "name": "Read", "input": map[string]any{"file_path": "/work/app/.env"}},
		}}},
		map[string]any{"type": "user", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "toolu_2", "content": []any{map[string]any{"type": "text", "text": "API_KEY=abc"}}},
		}}},
		map[string]any{"type": "assistant", "message": map[string]any{"id": "msg_3", "content": []any{
			map[string]any{"type": "tool_use", "id": "toolu_3", "name": "Bash", "input": map[string]any{"command": "env"}},
		}}},
		map[string]any{"type": "user", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "toolu_3", "content": "HOME=/home/x\nPATH=/bin\nOPENAI_API_KEY=sk-live"},
		}}},
		map[string]any{"type": "assistant", "message": map[string]any{"id": "msg_4", "content": []any{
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
	if main.ID != agentapi.MakeID(agentapi.Claude, "sess-1") || main.Status != agentapi.StatusWorking || main.Cwd != "/work/app" || main.Subagent || main.App != AppClaudeDesktop {
		t.Fatalf("main = %+v", main)
	}
	if !sub.Subagent || sub.ParentID != main.ID || sub.NativeID != "sess-1/a17" || sub.Name != "scan repo" || sub.Status != agentapi.StatusIdle || sub.App != AppClaudeDesktop {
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
	recipient, sent, err := Send(context.Background(), env, Providers(), idx, sub, "look at auth too", SendOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if recipient.ID != main.ID || sent.Method != agentapi.DeliveryClaudePeerSocket || sent.FallbackReason != "" {
		t.Fatalf("recipient = %s via %+v", recipient.ID, sent)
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

// A teammate in an agent team is never marked finished, so whether it works comes from how its transcript
// ends: it waits for a message once a reply ended its turn.
func TestClaudeTeammateIsIdleOnceItsTurnEnds(t *testing.T) {
	row := func(typ, stop string, blocks ...any) map[string]any {
		msg := map[string]any{"content": blocks}
		if stop != "" {
			msg["stop_reason"] = stop
		}
		return map[string]any{"type": typ, "message": msg}
	}
	text := func(s string) any { return map[string]any{"type": "text", "text": s} }
	prompt := row("user", "", text("build the scenes"))
	call := row("assistant", "tool_use", map[string]any{"type": "tool_use", "id": "t1", "name": "Bash"})
	result := row("user", "", map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": "ok"})
	done := row("assistant", "end_turn", text("Done."))
	request := map[string]any{"type": "api-request"}
	for name, c := range map[string]struct {
		rows []any
		want string
	}{
		"just started":             {[]any{prompt}, agentapi.StatusWorking},
		"running a tool":           {[]any{prompt, call}, agentapi.StatusWorking},
		"thinking after a tool":    {[]any{prompt, call, result, request}, agentapi.StatusWorking},
		"turn over":                {[]any{prompt, call, result, request, done}, agentapi.StatusIdle},
		"turn over, then a record": {[]any{prompt, done, map[string]any{"type": "system"}}, agentapi.StatusIdle},
		"given more to do":         {[]any{prompt, done, prompt}, agentapi.StatusWorking},
		"stopped by an API error":  {[]any{prompt, row("assistant", "stop_sequence", text("API Error: 500"))}, agentapi.StatusIdle},
		"interrupted":              {[]any{prompt, call, row("user", "", text("[Request interrupted by user for tool use]"))}, agentapi.StatusIdle},
		"mid-turn, ending in a request longer than the tail": {[]any{prompt, done, prompt,
			map[string]any{"type": "api-request-blob", "body": strings.Repeat("x", claudeTurnTail)}}, agentapi.StatusWorking},
	} {
		t.Run(name, func(t *testing.T) {
			h := newFakeHost(t)
			h.procs[41] = Process{PID: 41, Command: "claude"}
			h.write(".claude/sessions/41.json", `{"pid":41,"sessionId":"lead","cwd":"/work/app","status":"idle"}`)
			h.write(".claude/projects/-work-app/lead.jsonl", jsonl(prompt))
			h.write(".claude/projects/-work-app/lead/subagents/agent-atry-1.meta.json", `{"agentType":"try","taskKind":"in_process_teammate"}`)
			h.write(".claude/projects/-work-app/lead/subagents/agent-atry-1.jsonl", jsonl(c.rows...))
			idx := Discover(context.Background(), h.env(), []Provider{claudeProvider{}})
			if len(idx.Sessions) != 2 || !idx.Sessions[1].Subagent {
				t.Fatalf("sessions = %+v", idx.Sessions)
			}
			if got := idx.Sessions[1].Status; got != c.want {
				t.Fatalf("status = %s, want %s", got, c.want)
			}
		})
	}
}

// A reader has to see why an agent stopped: an API error, or a person interrupting it.
func TestClaudeTranscriptShowsWhyItStopped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	lines := `{"type":"user","sessionId":"s","origin":{"kind":"human"},"message":{"role":"user","content":"go"}}
{"type":"assistant","sessionId":"s","isApiErrorMessage":true,"message":{"model":"<synthetic>","role":"assistant","content":[{"type":"text","text":"You've hit your limit"}]}}
{"type":"user","sessionId":"s","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]}}
`
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	msgs, err := claudeProvider{}.Transcript(context.Background(), nil, Session{Agent: agentapi.Claude, Transcript: path})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range msgs {
		got = append(got, m.Role+": "+m.Text)
	}
	want := []string{"user: go", "assistant: You've hit your limit", "user: [Request interrupted by user]"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// A long turn must not push what was asked out of reach of whoever is waiting for the answer.
func TestTranscriptSinceReachesPastALongTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	line := func(at int, kind, content string) string {
		stamp := ""
		if at == 1 { // only the prompt says when: an untimed event must not end the search
			stamp = since.Add(time.Second).Format(time.RFC3339)
		}
		return fmt.Sprintf(`{"type":%q,"sessionId":"s","timestamp":%q,"origin":{"kind":"human"},"message":{"id":"m%d","model":"claude","role":%q,"content":%s}}`+"\n",
			kind, stamp, at, kind, content)
	}
	lines := line(1, "user", `"count"`)
	for i := range transcriptTail + 5 {
		lines += line(i+2, "assistant", `[{"type":"text","text":"one more"}]`)
	}
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	s := Session{Agent: agentapi.Claude, Transcript: path}
	msgs, err := TranscriptSince(context.Background(), nil, claudeProvider{}, s, since)
	if err != nil {
		t.Fatal(err)
	}
	if SentMatches(msgs, "count", since) != 1 {
		t.Fatalf("the prompt is not among the %d messages read since it was sent", len(msgs))
	}
}
