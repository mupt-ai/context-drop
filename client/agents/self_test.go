package agents

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

func TestSelfFindsTheNearestAgentAncestor(t *testing.T) {
	h := newFakeHost(t)
	// cdrop (500) runs in a shell (400) that the claude session (300) started.
	h.procs[500] = Process{PID: 500, PPID: 400}
	h.procs[400] = Process{PID: 400, PPID: 300}
	h.procs[300] = Process{PID: 300, PPID: 1}
	// A shell under a Codex app-server that holds two threads.
	h.procs[600] = Process{PID: 600, PPID: 100}
	h.procs[100] = Process{PID: 100, PPID: 1}
	h.procs[700] = Process{PID: 700, PPID: 1}
	idx := Index{Sessions: []Session{
		{ID: "cc-a", PID: 300}, {ID: "cc-a-sub", PID: 300, Subagent: true},
		{ID: "cx-1", PID: 100}, {ID: "cx-2", PID: 100},
	}}
	env := h.env()
	if s, err := Self(context.Background(), env, idx, 500); err != nil || s.ID != "cc-a" {
		t.Fatalf("self = %q, %v", s.ID, err)
	}
	if _, err := Self(context.Background(), env, idx, 600); err == nil || !strings.Contains(err.Error(), "--as") {
		t.Fatalf("shared process: err = %v", err)
	}
	if found, _ := SelfCandidates(context.Background(), env, idx, 600); len(found) != 2 {
		t.Fatalf("candidates under a shared process = %+v", found)
	}
	if _, err := Self(context.Background(), env, idx, 700); !errors.Is(err, ErrNoSelf) {
		t.Fatalf("outside any session: err = %v", err)
	}
}

func TestSelfUnderOpenCodeIsEveryOpenCodeSession(t *testing.T) {
	h := newFakeHost(t)
	h.procs[500] = Process{PID: 500, PPID: 90}
	h.procs[90] = Process{PID: 90, PPID: 1, Command: "/opt/bin/opencode"}
	idx := Index{Sessions: []Session{{ID: "oc-1", Agent: agentapi.OpenCode}, {ID: "oc-2", Agent: agentapi.OpenCode}, {ID: "cc-1", Agent: agentapi.Claude, PID: 7}}}
	found, err := SelfCandidates(context.Background(), h.env(), idx, 500)
	if err != nil || len(found) != 2 || found[0].ID != "oc-1" || found[1].ID != "oc-2" {
		t.Fatalf("candidates = %+v, %v", found, err)
	}
}

func TestSelfProvidersLeavesOpenCodeOutUnlessItRunsTheCaller(t *testing.T) {
	h := newFakeHost(t)
	h.procs[500] = Process{PID: 500, PPID: 90}
	h.procs[90] = Process{PID: 90, PPID: 1, Command: "/opt/bin/opencode serve"}
	h.procs[600] = Process{PID: 600, PPID: 1, Command: "claude"}
	has := func(pid int) bool {
		return slices.ContainsFunc(SelfProviders(context.Background(), h.env(), Providers(), pid), func(p Provider) bool { return p.Kind() == agentapi.OpenCode })
	}
	if !has(500) || has(600) {
		t.Fatalf("opencode asked under opencode: %v, under claude: %v", has(500), has(600))
	}
}
