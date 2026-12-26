package pool

import (
	"context"
	"errors"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
)

// A process stands for an agent only when it runs that one agent, in a terminal of its own.
func TestAnAgentIsNamedByTheProcessThatHoldsItAlone(t *testing.T) {
	p := &scanProvider{sessions: []agents.Session{
		{ID: "cc-alone", Agent: agents.Claude, PID: 10, TTY: "ttys001"}, {ID: "cc-its-subagent", Agent: agents.Claude, PID: 10, TTY: "ttys001", Subagent: true, ParentID: "cc-alone"},
		{ID: "pi-one", Agent: agents.Pi, PID: 20, TTY: "ttys002"}, {ID: "pi-two", Agent: agents.Pi, PID: 20, TTY: "ttys002"},
		{ID: "oc-alone", Agent: agents.OpenCode, PID: 40, TTY: "ttys004"}, {ID: "cc-in-an-app", Agent: agents.Claude, PID: 50, App: "conductor"},
		{ID: "cx-served", Agent: agents.Codex, PID: 30, TTY: "ttys003"}, {ID: "oc-nowhere", Agent: agents.OpenCode},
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
