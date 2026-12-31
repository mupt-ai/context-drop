package agents

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// recordLaunch notes that the session runs in a pane `start` opened, as Launch does.
func recordLaunch(env *Env, s Session, at Location) error {
	return env.saveLaunch(env.launchIdentity(s, at))
}

func TestStop(t *testing.T) {
	h := muxHost(t) // pid 10 is in tmux pane %3
	h.procs[10] = Process{PID: 10, TTY: "/dev/ttys010", Command: "claude"}
	h.procs[40] = Process{PID: 40, Command: "codex app-server --listen ws://127.0.0.1:1"}
	inner := h.respond
	h.respond = func(args []string) ([]byte, error) {
		if args[0] == "tmux" && args[1] == "kill-pane" {
			return nil, nil
		}
		return inner(args)
	}
	var signalled []string
	env := h.env()
	env.Signal = func(pid int, sig syscall.Signal) error {
		signalled = append(signalled, fmt.Sprint(sig, pid))
		return nil
	}
	ctx := context.Background()
	launched := Session{ID: "cc-launched", PID: 10, TTY: "/dev/ttys010"}

	// A pane the user opened keeps its shell: the agent gets SIGTERM.
	how, err := Stop(ctx, env, launched, StopOptions{})
	if err != nil || !strings.HasPrefix(how.How, "sent SIGTERM to claude") || len(signalled) != 1 {
		t.Fatalf("stop = %q, %v, signals %q", how.How, err, signalled)
	}
	// A pane `start` opened for this session is closed instead.
	if err := recordLaunch(env, launched, Location{Mux: agentapi.MuxTmux, Pane: "%3"}); err != nil {
		t.Fatal(err)
	}
	how, err = Stop(ctx, h.env(), launched, StopOptions{})
	if err != nil || how.How != "closed tmux pane %3" || strings.Join(h.commands[len(h.commands)-1], " ") != "tmux kill-pane -t %3" {
		t.Fatalf("stop = %q, %v, last %q", how.How, err, h.commands[len(h.commands)-1])
	}
	// The record is used once: the pane is gone, so a second stop signals.
	if how, _ := Stop(ctx, env, launched, StopOptions{}); !strings.HasPrefix(how.How, "sent SIGTERM") {
		t.Fatalf("second stop = %q", how.How)
	}
	// The record is per session: another session in the same pane is not ours.
	if how, _ := Stop(ctx, env, Session{ID: "cc-other", PID: 10, TTY: "/dev/ttys010"}, StopOptions{}); !strings.HasPrefix(how.How, "sent SIGTERM") {
		t.Fatalf("another session's pane was closed: %q", how.How)
	}
	if _, err := Stop(ctx, env, Session{ID: "cx-1", PID: 40}, StopOptions{}); err == nil || !strings.Contains(err.Error(), "shared process") {
		t.Fatalf("shared app-server: %v", err)
	}
	// A thread `start` opened under a shared app-server is stopped by its pane.
	codex := Session{ID: "cx-2", PID: 40}
	if err := recordLaunch(env, codex, Location{Mux: agentapi.MuxTmux, Pane: "%8"}); err != nil {
		t.Fatal(err)
	}
	if how, err := Stop(ctx, env, codex, StopOptions{}); err != nil || how.How != "closed tmux pane %8" {
		t.Fatalf("recorded codex pane: %q, %v", how.How, err)
	}
	// After a restart the same session has a new process, so an old record does not apply.
	if err := recordLaunch(env, Session{ID: "cc-old", PID: 77}, Location{Mux: agentapi.MuxTmux, Pane: "%3"}); err != nil {
		t.Fatal(err)
	}
	if how, _ := Stop(ctx, env, Session{ID: "cc-old", PID: 10, TTY: "/dev/ttys010"}, StopOptions{}); !strings.HasPrefix(how.How, "sent SIGTERM") {
		t.Fatalf("stale record closed a pane: %q", how.How)
	}
	if _, err := Stop(ctx, env, Session{ID: "cc-sub", PID: 10, Subagent: true, ParentID: "cc-launched"}, StopOptions{}); err == nil {
		t.Fatal("stopped a subagent on its own")
	}
	if _, err := Stop(ctx, env, Session{ID: "gone", PID: 99}, StopOptions{}); err == nil {
		t.Fatal("stopped a session with no process")
	}
}

func TestLaunchRecordsSurviveConcurrentStarts(t *testing.T) {
	env := newFakeHost(t).env()
	var wg sync.WaitGroup
	for i := 1; i <= 20; i++ {
		wg.Go(func() {
			_ = recordLaunch(env, Session{ID: fmt.Sprint("s", i), PID: i}, Location{Mux: agentapi.MuxTmux, Pane: fmt.Sprint("%", i)})
		})
	}
	wg.Wait()
	for i := 1; i <= 20; i++ {
		p, alive := env.Alive(t.Context(), i)
		if _, ok, err := env.takeLaunch(t.Context(), Session{ID: fmt.Sprint("s", i), PID: i}, StopOptions{}, p, alive); !ok || err != nil {
			t.Fatalf("record %d was lost", i)
		}
	}
}

func TestStopFindsTheRecordOfARenamedPiSession(t *testing.T) {
	h := muxHost(t) // pid 10 runs in tmux pane %3
	inner := h.respond
	h.respond = func(args []string) ([]byte, error) {
		if args[0] == "tmux" && args[1] == "kill-pane" {
			return nil, nil
		}
		return inner(args)
	}
	env := h.env()
	env.Signal = func(int, syscall.Signal) error { return nil }
	// Another kind of session sharing the process is not a rename.
	if err := recordLaunch(env, Session{ID: "cx-a", Agent: agentapi.Codex, PID: 10}, Location{Mux: agentapi.MuxTmux, Pane: "%3"}); err != nil {
		t.Fatal(err)
	}
	if how, _ := Stop(context.Background(), env, Session{ID: "cx-b", Agent: agentapi.Codex, PID: 10, TTY: "/dev/ttys010"}, StopOptions{}); !strings.HasPrefix(how.How, "sent SIGTERM") {
		t.Fatalf("closed another session's pane: %q", how.How)
	}
	if err := recordLaunch(env, Session{ID: "pi-pid-10", Agent: agentapi.Pi, PID: 10}, Location{Mux: agentapi.MuxTmux, Pane: "%3"}); err != nil {
		t.Fatal(err)
	}
	how, err := Stop(context.Background(), h.env(), Session{ID: "pi-file-id", Agent: agentapi.Pi, PID: 10, TTY: "/dev/ttys010"}, StopOptions{})
	if err != nil || how.How != "closed tmux pane %3" {
		t.Fatalf("stop = %q, %v", how.How, err)
	}
}

func TestStopOwnRequiresLiveLaunch(t *testing.T) {
	h := muxHost(t)
	now := time.Now()
	h.procs[10] = Process{PID: 10, Start: now, TTY: "/dev/ttys010", Command: "claude"}
	closed := 0
	inner := h.respond
	h.respond = func(args []string) ([]byte, error) {
		if strings.Join(args, " ") == "tmux kill-pane -t %3" {
			closed++
			return nil, nil
		}
		return inner(args)
	}
	env := h.env()
	env.Signal = func(int, syscall.Signal) error { t.Fatal("scoped stop signalled a process"); return nil }
	s := Session{ID: "cc-launched", Agent: "claude", Status: agentapi.StatusIdle, PID: 10, TTY: "/dev/ttys010"}
	opts := StopOptions{StartedBy: "agent-scout/pi-12345678"}
	deny := func(target Session, o StopOptions) {
		t.Helper()
		if _, err := Stop(t.Context(), env, target, o); err == nil || closed != 0 {
			t.Fatalf("unexpected stop: %v %d", err, closed)
		}
	}
	deny(s, opts)
	r := env.launchIdentity(s, Location{Mux: agentapi.MuxTmux, Pane: "%3"})
	r.StartedBy = opts.StartedBy
	stale := r
	stale.Started = now.Add(-time.Second)
	moved := r
	moved.Pane = "%9"
	for _, rec := range []launchRecord{stale, moved, r} {
		if err := env.saveLaunch(rec); err != nil {
			t.Fatal(err)
		}
		if rec != r {
			deny(s, opts)
		}
	}
	deny(s, StopOptions{StartedBy: "agent-scout/pi-87654321"})
	for _, status := range []string{"", agentapi.StatusBlocked, agentapi.StatusWorking} {
		busy := s
		busy.Status = status
		deny(busy, opts)
	}
	if _, err := Stop(t.Context(), env, s, opts); err != nil || closed != 1 {
		t.Fatalf("stop: %v %d", err, closed)
	}
	if _, err := Stop(t.Context(), env, s, opts); err == nil || closed != 1 {
		t.Fatal("launch reused")
	}
	closed = 0
	s.Agent, r.Agent = agentapi.Pi, agentapi.Pi
	s.ID = agentapi.MakeID(agentapi.Pi, "file")
	r.Session = agentapi.MakeID(agentapi.Pi, "another-file")
	if err := env.saveLaunch(r); err != nil {
		t.Fatal(err)
	}
	deny(s, opts)
	r.Session = agentapi.MakeID(agentapi.Pi, fmt.Sprintf("pid-10-%d", now.Unix()))
	if err := env.saveLaunch(r); err != nil {
		t.Fatal(err)
	}
	if _, err := Stop(t.Context(), env, s, opts); err != nil || closed != 1 {
		t.Fatalf("renamed Pi: %v %d", err, closed)
	}
}
