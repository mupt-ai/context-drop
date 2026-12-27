package local

import (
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
