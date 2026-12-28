package local

import (
	"context"
	"errors"
	"testing"
	"time"

	"contextdrop.dev/context-drop/client/agents"
	"contextdrop.dev/context-drop/core/pool"
)

func TestFromSessionNamesAgentsAcrossTheOrg(t *testing.T) {
	sub := FromSession("laptop", agents.Session{ID: "cc-00000002", Agent: "claude", Subagent: true, ParentID: "cc-00000001",
		Name: "scan repo", Title: "Explore", Status: "idle", App: agents.AppClaudeDesktop})
	if sub.ID != "laptop/cc-00000002" || sub.Role != pool.RoleSubagent || sub.Root != "laptop/cc-00000001" ||
		sub.AgentType != "Explore" || sub.Location == nil || sub.Location.App != "claude" {
		t.Fatalf("subagent = %+v", sub)
	}
	main := FromSession("laptop", agents.Session{ID: "cc-00000001", Agent: "claude", Status: "working",
		Location: &agents.Location{Mux: "tmux", Session: "main", Window: "2", Pane: "%12"}})
	if main.Role != pool.RoleMain || main.Location.Mux != "tmux" || main.Location.Pane.ID != "%12" || main.LocationLabel != "tmux main:2 %12" {
		t.Fatalf("main = %+v", main)
	}
}

func TestNarrowStartsAtTheLastCompaction(t *testing.T) {
	at := func(m int) time.Time { return time.Date(2026, 11, 17, 10, m, 0, 0, time.UTC) }
	entries := FromMessages([]agents.Message{
		{Role: "user", Text: "fix the tests", Time: at(1)},
		{Role: "compacted", Trigger: "manual", Text: "the tests were failing", Time: at(2)},
		{Role: "assistant", Text: "on it", Time: at(3)},
		{Role: "tool", Time: at(3), Tool: &agents.Tool{Name: "Bash", Input: "go test ./...", Result: "FAIL", Failed: true}},
		{Role: "error", Text: "API Error: 529", Time: at(4)},
	})
	res := pool.Narrow(pool.Agent{ID: "laptop/cc-00000001"}, entries, pool.ReadOptions{})
	if res.Runs != 2 || res.Run != 2 || len(res.Entries) != 4 || res.Entries[0].Trigger != "manual" || res.Entries[0].Summary != "the tests were failing" || res.Entries[3].Type != "error" {
		t.Fatalf("current run = %+v", res)
	}
	// The last 2 are messages; the tool call between them comes along.
	all := pool.Narrow(pool.Agent{}, entries, pool.ReadOptions{All: true, Last: 2})
	if tool := all.Entries[1]; all.Run != 1 || len(all.Entries) != 3 || all.Entries[0].Text != "on it" ||
		tool != (pool.Entry{Type: "tool", Time: stamp(at(3)), Name: "Bash", Input: "go test ./...", Result: "FAIL", Failed: true}) {
		t.Fatalf("all, last 2 = %+v", all)
	}
	// A compaction is not a message: the last 3 messages reach back past it.
	if three := pool.Narrow(pool.Agent{}, entries, pool.ReadOptions{All: true, Last: 3}); len(three.Entries) != 5 || three.Entries[0].Text != "fix the tests" {
		t.Fatalf("all, last 3 = %+v", three)
	}
	if newer := pool.Narrow(pool.Agent{}, entries, pool.ReadOptions{After: res.Entries[1].Time}); len(newer.Entries) != 1 || newer.Entries[0].Type != "error" {
		t.Fatalf("after cursor = %+v", newer)
	}
}

// A process stands for an agent only when it runs that one agent, in a terminal of its own.
func TestAnAgentIsNamedByTheProcessThatHoldsItAlone(t *testing.T) {
	p := &scanProvider{sessions: []agents.Session{
		{ID: "cc-alone", Agent: pool.Claude, PID: 10, TTY: "ttys001"}, {ID: "cc-its-subagent", Agent: pool.Claude, PID: 10, TTY: "ttys001", Subagent: true, ParentID: "cc-alone"},
		{ID: "pi-one", Agent: pool.Pi, PID: 20, TTY: "ttys002"}, {ID: "pi-two", Agent: pool.Pi, PID: 20, TTY: "ttys002"},
		{ID: "oc-alone", Agent: pool.OpenCode, PID: 40, TTY: "ttys004"}, {ID: "cc-in-an-app", Agent: pool.Claude, PID: 50, App: "conductor"},
		{ID: "cx-served", Agent: pool.Codex, PID: 30, TTY: "ttys003"}, {ID: "oc-nowhere", Agent: pool.OpenCode},
	}}
	m := scanMachine(p)
	start := time.Unix(1000, 0)
	m.NewEnv = func() (*agents.Env, error) {
		return &agents.Env{Home: t.TempDir(), Getenv: func(string) string { return "" },
			Processes: func(context.Context) (map[int]agents.Process, error) {
				return map[int]agents.Process{10: {PID: 10, Start: start, Command: "claude"}, 20: {PID: 20, Start: start, Command: "pi"},
					40: {PID: 40, Start: start, Command: "opencode"}, 50: {PID: 50, Start: start, Command: "claude"},
					30: {PID: 30, Start: start, Command: "codex app-server"}}, nil
			},
			Run: func(context.Context, []byte, string, ...string) ([]byte, error) { return nil, errors.New("not here") },
		}, nil
	}
	list, err := m.Agents(context.Background())
	if err != nil || len(list) != 8 {
		t.Fatalf("agents = %+v, %v", list, err)
	}
	for _, a := range list {
		if want := map[string]string{"devbox/cc-alone": "10-1000"}[a.ID]; a.Process != want {
			t.Errorf("%s is held by %q, want %q", a.ID, a.Process, want)
		}
	}
}
