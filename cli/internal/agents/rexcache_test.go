package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// fakeRex is a rex server with some panes, each running a process (its shell, or the command the
// pane was opened with) and maybe another in the foreground.
type fakeRex struct {
	down   bool            // rex does not answer at all
	broken map[string]bool // blocks whose process rex fails to report
	panes  []fakePane
}

type fakePane struct {
	session, sessionLabel, block, label, window string
	child, foreground                           int
}

func (r *fakeRex) respond(args []string) ([]byte, error) {
	cmd := strings.Join(args, " ")
	if args[0] != "rex" {
		return nil, fmt.Errorf("no %s here", args[0])
	}
	if r.down {
		return nil, fmt.Errorf("rex: no server")
	}
	arg := func(flag string) string {
		for i, a := range args {
			if a == flag && i+1 < len(args) {
				return args[i+1]
			}
		}
		return ""
	}
	switch {
	case strings.HasSuffix(cmd, " ls --json") && !strings.Contains(cmd, "block"):
		type session struct {
			ID    string `json:"session_id"`
			Label string `json:"label"`
		}
		var out struct {
			Sessions []session `json:"sessions"`
		}
		seen := map[string]bool{}
		for _, p := range r.panes {
			if !seen[p.session] {
				seen[p.session] = true
				out.Sessions = append(out.Sessions, session{p.session, p.sessionLabel})
			}
		}
		return json.Marshal(out)
	case strings.Contains(cmd, "block ls"):
		var out struct {
			Blocks []rexBlock `json:"blocks"`
		}
		for _, p := range r.panes {
			if p.session == arg("-s") {
				out.Blocks = append(out.Blocks, rexBlock{BlockID: p.block, Label: p.label, WindowID: p.window})
			}
		}
		return json.Marshal(out)
	case strings.Contains(cmd, "block call process"):
		if r.broken[arg("-b")] {
			return nil, fmt.Errorf("rex: timed out")
		}
		for _, p := range r.panes {
			if p.session == arg("-s") && p.block == arg("-b") {
				return []byte(fmt.Sprintf(`{"child":{"pid":%d},"foreground":{"pid":%d}}`, p.child, p.foreground)), nil
			}
		}
		return nil, fmt.Errorf("rex: no block %s", arg("-b"))
	}
	return nil, fmt.Errorf("unexpected %s", cmd)
}

var t0 = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

// paneCacheHost fakes two rex panes: "reviewer" runs shell 30 with agent 31 under it, and
// "writer" was opened with agent 41 itself.
func paneCacheHost(t *testing.T) (*fakeHost, *fakeRex, *PaneCache, *time.Time) {
	h := newFakeHost(t)
	h.vars = map[string]string{"CONTEXT_DROP_REX_BIN": "rex"}
	h.procs[30] = Process{PID: 30, PPID: 1, Start: t0, Command: "-zsh"}
	h.procs[31] = Process{PID: 31, PPID: 30, Start: t0.Add(time.Second), Command: "claude"}
	h.procs[41] = Process{PID: 41, PPID: 1, Start: t0, Command: "codex"}
	rex := &fakeRex{panes: []fakePane{
		{session: "session:s1", sessionLabel: "calm-prairie", block: "block:b1", label: "reviewer", window: "window:w1", child: 30, foreground: 31},
		{session: "session:s1", sessionLabel: "calm-prairie", block: "block:b2", label: "writer", window: "window:w1", child: 41, foreground: 41},
	}}
	h.respond = rex.respond
	now := t0
	cache := NewPaneCache()
	cache.now = func() time.Time { return now }
	return h, rex, cache, &now
}

// scan locates the agents with pids in a fresh Env, as one daemon scan does, and returns where
// each was placed ("" for nowhere) and how many rex commands it ran.
func scan(h *fakeHost, cache *PaneCache, pids ...int) ([]string, int) {
	before := len(h.commands)
	env := h.env()
	env.Panes = cache
	sessions := make([]Session, len(pids))
	for i, pid := range pids {
		sessions[i] = Session{ID: fmt.Sprint(pid), PID: pid}
	}
	Locate(context.Background(), env, sessions)
	got := make([]string, len(pids))
	for i, s := range sessions {
		if s.Location != nil {
			got[i] = s.Location.String() + " " + s.Location.Window
		}
	}
	calls := 0
	for _, cmd := range h.commands[before:] {
		if cmd[0] == "rex" {
			calls++
		}
	}
	return got, calls
}

func want(t *testing.T, got []string, calls int, wantCalls int, wantAt ...string) {
	t.Helper()
	if strings.Join(got, "|") != strings.Join(wantAt, "|") {
		t.Errorf("placed at %q, want %q", got, wantAt)
	}
	if calls != wantCalls {
		t.Errorf("ran rex %d times, want %d", calls, wantCalls)
	}
}

// A full read is rex ls, block ls for each session, and block call process for each block.
const fullRead = 1 + 1 + 2

func TestPaneCacheReadsEveryPaneOnceThenRunsNoRex(t *testing.T) {
	h, _, cache, _ := paneCacheHost(t)
	got, calls := scan(h, cache, 31, 41)
	want(t, got, calls, fullRead, "rex calm-prairie/reviewer window:w1", "rex calm-prairie/writer window:w1")
	for range 3 {
		got, calls = scan(h, cache, 31, 41)
		want(t, got, calls, 0, "rex calm-prairie/reviewer window:w1", "rex calm-prairie/writer window:w1")
	}
}

func TestPaneCachePlacesLikeAFreshRead(t *testing.T) {
	h, _, cache, _ := paneCacheHost(t)
	h.procs[32] = Process{PID: 32, PPID: 31, Start: t0.Add(2 * time.Second), Command: "dari"} // under an agent
	pids := []int{31, 41, 32, 30}
	cached, _ := scan(h, cache, pids...)
	cachedAgain, _ := scan(h, cache, pids...)
	fresh, _ := scan(h, nil, pids...)
	if strings.Join(cached, "|") != strings.Join(fresh, "|") || strings.Join(cachedAgain, "|") != strings.Join(fresh, "|") {
		t.Fatalf("cache placed %q then %q, a fresh read %q", cached, cachedAgain, fresh)
	}
}

func TestPaneCachePlacesANewAgentInAnOpenPaneWithoutRex(t *testing.T) {
	h, _, cache, _ := paneCacheHost(t)
	scan(h, cache, 31)
	// The agent in reviewer ends, and another starts in the same shell.
	delete(h.procs, 31)
	h.procs[35] = Process{PID: 35, PPID: 30, Start: t0.Add(time.Minute / 2), Command: "claude"}
	got, calls := scan(h, cache, 35)
	want(t, got, calls, 0, "rex calm-prairie/reviewer window:w1")
}

func TestPaneCacheReadsAgainForANewPane(t *testing.T) {
	h, rex, cache, _ := paneCacheHost(t)
	scan(h, cache, 31, 41)
	rex.panes = append(rex.panes, fakePane{session: "session:s2", sessionLabel: "deep-lake", block: "block:b3", label: "fixer", window: "window:w2", child: 50, foreground: 51})
	h.procs[50] = Process{PID: 50, PPID: 1, Start: t0.Add(time.Second), Command: "-zsh"}
	h.procs[51] = Process{PID: 51, PPID: 50, Start: t0.Add(time.Second), Command: "claude"}
	got, calls := scan(h, cache, 31, 41, 51)
	want(t, got, calls, 1+2+3, "rex calm-prairie/reviewer window:w1", "rex calm-prairie/writer window:w1", "rex deep-lake/fixer window:w2")
	got, calls = scan(h, cache, 31, 41, 51)
	want(t, got, calls, 0, "rex calm-prairie/reviewer window:w1", "rex calm-prairie/writer window:w1", "rex deep-lake/fixer window:w2")
}

func TestPaneCacheDoesNotTrustAReusedPID(t *testing.T) {
	h, rex, cache, _ := paneCacheHost(t)
	scan(h, cache, 31)
	// reviewer closes: its shell and agent end. PID 30 comes back as a shell outside rex, with a
	// new agent under it.
	rex.panes = rex.panes[1:]
	delete(h.procs, 31)
	h.procs[30] = Process{PID: 30, PPID: 1, Start: t0.Add(time.Minute / 2), Command: "-zsh"}
	h.procs[36] = Process{PID: 36, PPID: 30, Start: t0.Add(time.Minute / 2), Command: "claude"}
	got, calls := scan(h, cache, 36)
	want(t, got, calls, fullRead-1, "")
}

func TestPaneCacheDoesNotTrustAReusedAgentPID(t *testing.T) {
	h, rex, cache, _ := paneCacheHost(t)
	h.procs[60] = Process{PID: 60, PPID: 1, Start: t0, Command: "claude"} // outside rex
	got, calls := scan(h, cache, 60)
	want(t, got, calls, fullRead, "")
	got, calls = scan(h, cache, 60)
	want(t, got, calls, 0, "")
	// PID 60 ends and comes back as an agent in a new pane.
	rex.panes = append(rex.panes, fakePane{session: "session:s1", sessionLabel: "calm-prairie", block: "block:b4", label: "late", window: "window:w1", child: 60, foreground: 60})
	h.procs[60] = Process{PID: 60, PPID: 1, Start: t0.Add(time.Minute / 2), Command: "claude"}
	got, calls = scan(h, cache, 60)
	want(t, got, calls, 1+1+3, "rex calm-prairie/late window:w1")
}

func TestPaneCacheRemembersAgentsOutsideRexUntilEvery(t *testing.T) {
	h, _, cache, now := paneCacheHost(t)
	h.procs[60] = Process{PID: 60, PPID: 1, Start: t0, Command: "claude"}
	scan(h, cache, 31, 60)
	got, calls := scan(h, cache, 31, 60)
	want(t, got, calls, 0, "rex calm-prairie/reviewer window:w1", "")
	*now = now.Add(paneCacheEvery)
	got, calls = scan(h, cache, 31, 60)
	want(t, got, calls, fullRead, "rex calm-prairie/reviewer window:w1", "")
}

func TestPaneCacheShowsAMovedPaneAfterEvery(t *testing.T) {
	h, rex, cache, now := paneCacheHost(t)
	scan(h, cache, 31)
	rex.panes[0].window, rex.panes[0].label = "window:w9", "renamed"
	got, calls := scan(h, cache, 31)
	want(t, got, calls, 0, "rex calm-prairie/reviewer window:w1") // until Every
	*now = now.Add(paneCacheEvery)
	got, calls = scan(h, cache, 31)
	want(t, got, calls, fullRead, "rex calm-prairie/renamed window:w9")
}

func TestPaneCacheKeepsNothingWhileRexIsDown(t *testing.T) {
	h, rex, cache, now := paneCacheHost(t)
	rex.down = true
	got, calls := scan(h, cache, 31)
	want(t, got, calls, 1, "")
	rex.down = false
	got, calls = scan(h, cache, 31)
	want(t, got, calls, fullRead, "rex calm-prairie/reviewer window:w1")

	// Down again once the read is due: placed nowhere, as a fresh read would, and the panes read
	// before are not forgotten, nor taken for a read that found nothing.
	rex.down = true
	*now = now.Add(paneCacheEvery)
	got, calls = scan(h, cache, 31, 41)
	want(t, got, calls, 1, "", "")
	rex.down = false
	got, calls = scan(h, cache, 31, 41)
	want(t, got, calls, fullRead, "rex calm-prairie/reviewer window:w1", "rex calm-prairie/writer window:w1")
}

func TestPaneCacheKeepsWhatItKnowsWhenRexFailsMidway(t *testing.T) {
	h, rex, cache, _ := paneCacheHost(t)
	scan(h, cache, 31, 41)
	// A new agent outside every known pane makes the next scan read rex, which times out.
	rex.down = true
	h.procs[60] = Process{PID: 60, PPID: 1, Start: t0, Command: "claude"}
	got, calls := scan(h, cache, 60, 31, 41)
	want(t, got, calls, 1, "", "rex calm-prairie/reviewer window:w1", "rex calm-prairie/writer window:w1")
	rex.down = false
	got, calls = scan(h, cache, 60, 31, 41)
	want(t, got, calls, fullRead, "", "rex calm-prairie/reviewer window:w1", "rex calm-prairie/writer window:w1")
}

func TestPaneCacheKeepsPanesThatDidNotAnswer(t *testing.T) {
	h, rex, cache, now := paneCacheHost(t)
	scan(h, cache, 31, 41)
	// When every pane is read again, writer times out: its agent stays placed.
	rex.broken = map[string]bool{"block:b2": true}
	*now = now.Add(paneCacheEvery)
	got, calls := scan(h, cache, 31, 41)
	want(t, got, calls, fullRead, "rex calm-prairie/reviewer window:w1", "rex calm-prairie/writer window:w1")
	// But not once its process has ended and the PID went to another, outside rex.
	h.procs[41] = Process{PID: 41, PPID: 1, Start: t0.Add(time.Minute), Command: "codex"}
	got, _ = scan(h, cache, 31, 41)
	want(t, got[1:], 0, 0, "")
}

// A read where some pane times out keeps only what was known about that pane: the panes that answered
// are as the read found them, and a pane rex no longer lists is gone.
func TestPaneCacheKeepsOnlyThePanesThatDidNotAnswer(t *testing.T) {
	h, rex, cache, now := paneCacheHost(t)
	h.procs[50] = Process{PID: 50, PPID: 1, Start: t0, Command: "-zsh"}
	h.procs[51] = Process{PID: 51, PPID: 50, Start: t0, Command: "claude"}
	rex.panes = append(rex.panes, fakePane{session: "session:s1", sessionLabel: "calm-prairie", block: "block:b3", label: "third", window: "window:w1", child: 50, foreground: 51})
	scan(h, cache, 31, 41, 51)
	// reviewer moves to another window and its agent is no longer in the foreground (it runs a tool);
	// third closes, though its shell lingers; writer times out.
	rex.panes[0].window, rex.panes[0].foreground = "window:w2", 32
	h.procs[32] = Process{PID: 32, PPID: 31, Start: t0, Command: "git"}
	rex.panes = rex.panes[:2]
	rex.broken = map[string]bool{"block:b2": true}
	*now = now.Add(paneCacheEvery)
	got, calls := scan(h, cache, 31, 41, 51)
	want(t, got, calls, fullRead, "rex calm-prairie/reviewer window:w2", "rex calm-prairie/writer window:w1", "")
	// A session whose blocks rex did not list keeps its panes too.
	rex.broken = nil
	*now = now.Add(paneCacheEvery)
	scan(h, cache, 31, 41)
	respond := h.respond
	h.respond = func(args []string) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), "block ls") {
			return nil, fmt.Errorf("rex: timed out")
		}
		return respond(args)
	}
	*now = now.Add(paneCacheEvery)
	got, calls = scan(h, cache, 31, 41)
	want(t, got, calls, 2, "rex calm-prairie/reviewer window:w2", "rex calm-prairie/writer window:w1")
}

func TestPaneCacheAsksAgainWhenAPaneDidNotAnswer(t *testing.T) {
	h, rex, cache, _ := paneCacheHost(t)
	rex.broken = map[string]bool{"block:b2": true}
	got, calls := scan(h, cache, 31, 41)
	want(t, got, calls, fullRead, "rex calm-prairie/reviewer window:w1", "")
	// writer's agent is not taken to be outside rex: the next scan asks again.
	rex.broken = nil
	got, calls = scan(h, cache, 31, 41)
	want(t, got, calls, fullRead, "rex calm-prairie/reviewer window:w1", "rex calm-prairie/writer window:w1")
	got, calls = scan(h, cache, 31, 41)
	want(t, got, calls, 0, "rex calm-prairie/reviewer window:w1", "rex calm-prairie/writer window:w1")
}

func TestPaneCacheIsOnlyUsedWhereSet(t *testing.T) {
	h, rex, cache, _ := paneCacheHost(t)
	scan(h, cache, 31)
	// rex now reports reviewer's shell in another pane. A fake can say what a pty cannot do, which
	// shows where each answer came from: an Env without the cache reads rex afresh.
	rex.panes[0].block, rex.panes[0].label = "block:b9", "elsewhere"
	got, calls := scan(h, nil, 31)
	want(t, got, calls, fullRead, "rex calm-prairie/elsewhere window:w1")
	got, calls = scan(h, cache, 31)
	want(t, got, calls, 0, "rex calm-prairie/reviewer window:w1")
}

// Typing into a rex pane asks rex what that pane runs first, wherever the pane came from.
func TestTypingIntoARexPaneChecksItFirst(t *testing.T) {
	cases := []struct {
		name      string
		child, fg int
		down      bool
		ended     bool // since the scan that placed it
		reused    bool
		typed     bool
	}{
		{name: "the pane runs the agent's shell", child: 30, fg: 31, typed: true},
		{name: "the pane runs the agent itself", child: 31, fg: 31, typed: true},
		{name: "the pane runs something else", child: 70, fg: 71},
		{name: "rex does not answer", child: 30, fg: 31, down: true},
		{name: "the agent ended after the scan", child: 30, fg: 30, ended: true},
		{name: "the agent's PID went to another process under the shell", child: 30, fg: 31, reused: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, rex, _, _ := paneCacheHost(t)
			old := submitPause
			submitPause = 0
			t.Cleanup(func() { submitPause = old })
			rex.panes[0].child, rex.panes[0].foreground = tc.child, tc.fg
			rex.down = tc.down
			respond := h.respond
			h.respond = func(args []string) ([]byte, error) {
				if len(args) > 1 && (args[1] == "send" || args[1] == "send-key") {
					return nil, nil
				}
				return respond(args)
			}
			at := Location{Mux: MuxRex, Session: "calm-prairie", Pane: "block:b1", Label: "reviewer", scope: "session:s1"}
			env := h.env()
			env.Procs(context.Background()) // the scan that placed it
			now := map[int]Process{}
			for pid, p := range h.procs {
				now[pid] = p
			}
			if tc.ended {
				delete(now, 31)
			}
			if tc.reused {
				now[31] = Process{PID: 31, PPID: 30, Start: t0.Add(time.Hour), Command: "vim"}
			}
			h.procs = now
			err := typeMessage(context.Background(), env, Session{ID: "a", PID: 31, Location: &at}, "hello")
			var typed bool
			for _, cmd := range h.commands {
				typed = typed || (len(cmd) > 1 && cmd[1] == "send")
			}
			if typed != tc.typed || (err == nil) != tc.typed {
				t.Fatalf("typed=%v err=%v, want typed=%v; ran %q", typed, err, tc.typed, h.commands)
			}
			if first := strings.Join(h.commands[0], " "); first != "rex --autostart=false --timeout=3s block call process -s session:s1 -b block:b1" {
				t.Errorf("first asked rex %q", first)
			}
		})
	}
}
