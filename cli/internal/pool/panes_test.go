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

// The daemon lists agents with the machine's pane cache, and rex is not asked about every pane each
// scan. Reading an agent asks rex afresh, as typing into its pane would.
func TestOnlyListingAgentsKeepsRexPanes(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	rexCalls, pane := 0, "reviewer"
	start := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	m := Machine{Name: "laptop", Panes: agents.NewPaneCache()}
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
					return []byte(`{"blocks":[{"block_id":"block:b1","label":"` + pane + `","window_id":"window:w1"}]}`), nil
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
	calls := func() int {
		mu.Lock()
		defer mu.Unlock()
		n := rexCalls
		rexCalls = 0
		return n
	}
	placed := func(a Agent) string {
		if a.Location == nil || a.Location.Pane == nil {
			return ""
		}
		return a.Location.Pane.Label
	}

	for i, wantCalls := range []int{3, 0, 0} {
		list, err := m.Agents(ctx)
		if err != nil || len(list) != 1 {
			t.Fatalf("scan %d: %v %v", i, list, err)
		}
		if got := placed(list[0]); got != "reviewer" {
			t.Errorf("scan %d placed it in %q", i, got)
		}
		if got := calls(); got != wantCalls {
			t.Errorf("scan %d ran rex %d times, want %d", i, got, wantCalls)
		}
	}

	pane = "renamed"
	read, err := m.Read(ctx, LocalRead{ID: "cc-1"})
	if err != nil {
		t.Fatal(err)
	}
	if got := placed(read.Agent); got != "renamed" || calls() == 0 {
		t.Errorf("read placed it in %q from the cache, want a fresh read of rex", got)
	}
	list, _ := m.Agents(ctx)
	if got := placed(list[0]); got != "reviewer" || calls() != 0 {
		t.Errorf("listing placed it in %q, want the cached pane until the cache is due", got)
	}
}
