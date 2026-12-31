package local

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/agents"
)

// claudeLine is a line of a Claude Code transcript, as it writes them.
func claudeLine(n int, typ string, content any) string {
	message := map[string]any{"role": typ, "content": content}
	if typ == "assistant" {
		message["id"], message["model"] = fmt.Sprintf("msg_%d", n), "claude-opus-5-6"
	}
	raw, _ := json.Marshal(map[string]any{"type": typ, "sessionId": "s1", "uuid": fmt.Sprintf("u%d", n), "cwd": "/app",
		"timestamp": time.Date(2026, 12, 24, 10, 0, n, 0, time.UTC).Format(time.RFC3339), "message": message})
	return string(raw) + "\n"
}

func kinds(events []agentapi.Event) string {
	var out []string
	for _, e := range events {
		out = append(out, strings.TrimSuffix(e.Type+":"+cmp.Or(e.State, e.Text), ":"))
	}
	return strings.Join(out, " ")
}

func TestAnAgentsEventsReadBothWaysAndAsTheyHappen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s1.jsonl")
	write := func(lines ...string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(strings.Join(lines, "")); err != nil {
			t.Fatal(err)
		}
	}
	long := strings.Repeat("é", agentapi.EventTextShown)
	write(claudeLine(1, "user", "fix it"),
		claudeLine(2, "assistant", []any{map[string]any{"type": "thinking", "thinking": "hm"}}),
		claudeLine(3, "assistant", []any{map[string]any{"type": "tool_use", "id": "t1", "name": "Bash", "input": map[string]any{"command": "npm test"}}}),
		claudeLine(4, "user", []any{map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": long}}),
		claudeLine(5, "assistant", []any{map[string]any{"type": "text", "text": "fixed"}}))
	m := scanMachine(&scanProvider{sessions: []agents.Session{{ID: "cc-0000000a", Agent: agentapi.Claude, NativeID: "s1", Transcript: path}}})
	read := func(in agentapi.LocalEvents) agentapi.EventsResult {
		t.Helper()
		in.ID = "cc-0000000a"
		out, err := m.Events(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	all := read(agentapi.LocalEvents{})
	if got := kinds(all.Events); got != "message:fix it tool:started tool:done message:fixed" || all.More {
		t.Fatalf("events = %s, more %v", got, all.More)
	}
	call, result := all.Events[1], all.Events[2]
	if call.Name != "Bash" || call.Input != `{"command":"npm test"}` || call.Call != result.Call || all.Events[0].From != "user" || all.Events[3].From != "self" {
		t.Errorf("events = %+v", all.Events)
	}
	if !result.Cut || len(result.Output) > agentapi.EventTextShown || strings.Trim(result.Output, "é") != "" {
		t.Errorf("a long output is %d bytes, cut %v", len(result.Output), result.Cut)
	}
	if got := read(agentapi.LocalEvents{Full: true}).Events[2]; got.Cut || got.Output != long {
		t.Errorf("asked for in full, it is %d bytes", len(got.Output))
	}

	// Backward a page at a time, to the start.
	last := read(agentapi.LocalEvents{Limit: 2})
	if got := kinds(last.Events); got != "tool:done message:fixed" || !last.More {
		t.Errorf("the last page = %s, more %v", got, last.More)
	}
	if first := read(agentapi.LocalEvents{Limit: 2, Before: last.Events[0].Seq}); kinds(first.Events) != "message:fix it tool:started" || first.More {
		t.Errorf("the page before = %s, more %v", kinds(first.Events), first.More)
	}

	// From the start, and on from a place, waiting there for what comes next.
	if got := read(agentapi.LocalEvents{FromStart: true, Limit: 1}); kinds(got.Events) != "message:fix it" {
		t.Errorf("from the start = %s", kinds(got.Events))
	}
	go func() {
		time.Sleep(200 * time.Millisecond)
		write(claudeLine(6, "assistant", []any{map[string]any{"type": "thinking", "thinking": "so"}}))
		time.Sleep(200 * time.Millisecond)
		write(claudeLine(7, "user", "thanks"))
	}()
	next := read(agentapi.LocalEvents{After: all.Next, WaitMS: 5000})
	if kinds(next.Events) != "message:thanks" {
		t.Errorf("next = %s", kinds(next.Events))
	}
	if again := read(agentapi.LocalEvents{After: next.Next}); len(again.Events) != 0 || again.Next != next.Next {
		t.Errorf("read again = %+v", again)
	}
}

// An agent nobody has spoken to has no transcript yet, which is no error.
func TestAnAgentWithNoTranscriptHasNoEvents(t *testing.T) {
	m := scanMachine(&scanProvider{sessions: []agents.Session{{ID: "cc-0000000a", Agent: agentapi.Claude, NativeID: "s1"}}})
	if out, err := m.Events(context.Background(), agentapi.LocalEvents{ID: "cc-0000000a"}); err != nil || len(out.Events) != 0 || out.Events == nil {
		t.Errorf("events = %+v, %v", out, err)
	}
}

// Who said something reads the same in every harness, without what was added on the way.
func TestAMessageSaysWhoItIsFromAndOnlyWhatTheySaid(t *testing.T) {
	peer := func(text string) string {
		return "Another Claude session sent a message:\n" + text + "\n\nThis came from another Claude session — not typed by your user."
	}
	line := agents.SenderLine(agents.SendOptions{ReplyTo: "desk/cx-00000001"}) + "\n\n"
	for _, c := range []struct{ from, agent, text, wantFrom, wantAgent, want string }{
		{"user", "", "typed\n\nhere", "user", "", "typed\n\nhere"},
		{"agent", "context-drop", peer("by API\n\nor phone"), "user", "", "by API\n\nor phone"},
		{"agent", "desk/cx-00000001", peer(line + "done"), "agent", "desk/cx-00000001", "done"},
		{"user", "", line + "done", "agent", "desk/cx-00000001", "done"}, // as Codex has it
		{"agent", "other", peer("hi"), "agent", "other", "hi"},
		// Typed into a terminal, which joins the lines.
		{"user", "", strings.ReplaceAll(line, "\n", " ") + "done", "agent", "desk/cx-00000001", "done"},
		{"agent", "ada", peer(agents.SenderLine(agents.SendOptions{From: "Ada", ReplyTo: "ada", Human: true}) + "\n\nship it"), "user", "", "ship it"},
		{"agent", "laptop", peer(agents.SenderLine(agents.SendOptions{From: "laptop"}) + "\n\nship it"), "agent", "laptop", "ship it"},
		{"user", "", "[context-drop] From a person in your org: sam@example.com.  done", "user", "", "done"},
	} {
		e := agentapi.Event{From: c.from, Agent: c.agent, Text: c.text}
		unwrap(&e)
		if e.From != c.wantFrom || e.Agent != c.wantAgent || e.Text != c.want {
			t.Errorf("%q from %s is %+v", c.text, c.from, e)
		}
	}
}
