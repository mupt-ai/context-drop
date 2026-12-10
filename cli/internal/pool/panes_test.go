package pool

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
)

type oneAgent struct{ s agents.Session }

func (p oneAgent) Kind() string { return agents.Claude }
func (p oneAgent) Discover(context.Context, *agents.Env) ([]agents.Session, error) {
	return []agents.Session{p.s}, nil
}
func (oneAgent) Transcript(context.Context, *agents.Env, agents.Session) ([]agents.Message, error) {
	return nil, nil
}
func (oneAgent) Send(context.Context, *agents.Env, agents.Session, string, agents.SendOptions) error {
	return nil
}

// The daemon's machine (shared scans and a pane cache) asks rex about every pane on its first scan
// and not again while the panes it knows place its agents.
func TestTheDaemonsMachineKeepsRexPanesBetweenScans(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	rexCalls := 0
	start := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	m := Machine{Name: "laptop", Scans: &Scans{Reuse: time.Nanosecond}, Panes: agents.NewPaneCache()}
	m.NewEnv = func() (*agents.Env, error) {
		return &agents.Env{
			Home:   t.TempDir(),
			Getenv: func(k string) string { return map[string]string{"CONTEXT_DROP_REX_BIN": "rex"}[k] },
			Processes: func(context.Context) (map[int]agents.Process, error) {
				return map[int]agents.Process{
					30: {PID: 30, PPID: 1, Start: start, Command: "-zsh"},
					31: {PID: 31, PPID: 30, Start: start, Command: "claude"},
				}, nil
			},
			Run: func(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
				if name != "rex" {
					return nil, fmt.Errorf("no %s here", name)
				}
				mu.Lock()
				defer mu.Unlock()
				rexCalls++
				switch cmd := strings.Join(args, " "); {
				case strings.HasSuffix(cmd, " ls --json") && !strings.Contains(cmd, "block"):
					return []byte(`{"sessions":[{"session_id":"session:s1","label":"calm-prairie"}]}`), nil
				case strings.Contains(cmd, "block ls"):
					return []byte(`{"blocks":[{"block_id":"block:b1","label":"reviewer","window_id":"window:w1"}]}`), nil
				case strings.Contains(cmd, "block call process"):
					return []byte(`{"child":{"pid":30},"foreground":{"pid":31}}`), nil
				}
				return nil, fmt.Errorf("unexpected rex %s", strings.Join(args, " "))
			},
		}, nil
	}
	m.Providers = func() []agents.Provider {
		return []agents.Provider{oneAgent{agents.Session{Agent: agents.Claude, ID: "cc-1", NativeID: "1", PID: 31}}}
	}
	for i, wantCalls := range []int{3, 0, 0} {
		time.Sleep(time.Millisecond) // past Reuse: a new scan
		list, err := m.Agents(ctx)
		if err != nil || len(list) != 1 {
			t.Fatalf("scan %d: %v %v", i, list, err)
		}
		if l := list[0].Location; l == nil || l.Pane == nil || l.Pane.Label != "reviewer" {
			t.Errorf("scan %d placed it at %+v", i, l)
		}
		mu.Lock()
		if rexCalls != wantCalls {
			t.Errorf("scan %d ran rex %d times, want %d", i, rexCalls, wantCalls)
		}
		rexCalls = 0
		mu.Unlock()
	}
}
