package agents

import (
	"context"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// orphanHost has an agent (pid 10, session cc-helper) in tmux pane %3, which `start` opened for it at
// the request of the agent cc-boss (pid 50). Closing the pane is all a stop does.
func orphanHost(t *testing.T) *fakeHost {
	t.Helper()
	h := muxHost(t)
	began := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	h.procs[10] = Process{PID: 10, TTY: "/dev/ttys010", Command: "claude", Start: began}
	h.procs[50] = Process{PID: 50, Command: "claude", Start: began.Add(-time.Hour)}
	inner := h.respond
	h.respond = func(args []string) ([]byte, error) {
		if args[0] == "tmux" && args[1] == "kill-pane" {
			return nil, nil
		}
		return inner(args)
	}
	return h
}

func helperRecord(h *fakeHost) launchRecord {
	return launchRecord{Session: "cc-helper", Agent: agentapi.Claude, PID: 10, Started: h.procs[10].Start, Mux: agentapi.MuxTmux, Pane: "%3", At: time.Now(),
		StartedBy: "cc-boss", StarterPID: 50, StarterStarted: h.procs[50].Start}
}

func TestReaperStopsOnlyIdleHelpersWhoseStarterEnded(t *testing.T) {
	t0 := time.Now()
	later := t0.Add(OrphanIdle + time.Second)
	idleLong := Session{ID: "cc-helper", Agent: agentapi.Claude, PID: 10, TTY: "/dev/ttys010", Status: agentapi.StatusIdle, UpdatedAt: t0.Add(-time.Hour)}
	cases := []struct {
		name     string
		edit     func(h *fakeHost, r *launchRecord)
		helper   Session
		others   []Session
		wantStop bool
	}{
		{name: "its starter still runs", helper: idleLong},
		{name: "its starter ended", edit: func(h *fakeHost, _ *launchRecord) { delete(h.procs, 50) }, helper: idleLong, wantStop: true},
		{
			name:     "another process took its starter's PID",
			edit:     func(h *fakeHost, _ *launchRecord) { h.procs[50] = Process{PID: 50, Command: "vim", Start: time.Now()} },
			helper:   idleLong,
			wantStop: true,
		},
		{
			// A resumed starter runs in a new process under the same ID: its helpers are still its own.
			name: "its starter was resumed",
			edit: func(h *fakeHost, _ *launchRecord) {
				delete(h.procs, 50)
				h.procs[51] = Process{PID: 51, Command: "claude"}
			},
			helper: idleLong,
			others: []Session{{ID: "cc-boss", Agent: agentapi.Claude, PID: 51}},
		},
		{
			name:   "it is still at work",
			edit:   func(h *fakeHost, _ *launchRecord) { delete(h.procs, 50) },
			helper: Session{ID: "cc-helper", Agent: agentapi.Claude, PID: 10, TTY: "/dev/ttys010", Status: agentapi.StatusWorking, UpdatedAt: time.Now().Add(-time.Hour)},
		},
		{
			name:   "it waits at a prompt",
			edit:   func(h *fakeHost, _ *launchRecord) { delete(h.procs, 50) },
			helper: Session{ID: "cc-helper", Agent: agentapi.Claude, PID: 10, TTY: "/dev/ttys010", Status: agentapi.StatusBlocked, UpdatedAt: time.Now().Add(-time.Hour)},
		},
		{
			// Time to send what it found before its tab goes.
			name:   "it only just finished",
			edit:   func(h *fakeHost, _ *launchRecord) { delete(h.procs, 50) },
			helper: Session{ID: "cc-helper", Agent: agentapi.Claude, PID: 10, TTY: "/dev/ttys010", Status: agentapi.StatusIdle, UpdatedAt: later},
		},
		{
			name: "an agent on another machine started it",
			edit: func(h *fakeHost, r *launchRecord) {
				delete(h.procs, 50)
				r.StartedBy, r.StarterPID, r.StarterStarted = "laptop/cc-boss", 0, time.Time{}
			},
			helper: idleLong,
		},
		{
			name: "a person started it",
			edit: func(h *fakeHost, r *launchRecord) {
				delete(h.procs, 50)
				r.StartedBy, r.StarterPID, r.StarterStarted = "", 0, time.Time{}
			},
			helper: idleLong,
		},
		{
			// The record is of an earlier process: this one runs in a pane nobody opened for it.
			name:   "its process is not the one started",
			edit:   func(h *fakeHost, r *launchRecord) { delete(h.procs, 50); r.Started = r.Started.Add(-time.Minute) },
			helper: idleLong,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := orphanHost(t)
			env := h.env()
			env.Signal = func(pid int, sig syscall.Signal) error {
				t.Errorf("signalled %d with %v: an orphan is stopped by its pane", pid, sig)
				return nil
			}
			r := helperRecord(h)
			if c.edit != nil {
				c.edit(h, &r)
			}
			if err := env.saveLaunch(r); err != nil {
				t.Fatal(err)
			}
			idx := Index{Sessions: append([]Session{c.helper}, c.others...)}
			// The cheap look sees a live helper whose starter here is gone, whatever else holds it back.
			wantMay := r.StarterPID > 0 && c.name != "its starter still runs" && c.name != "its process is not the one started"
			if got := MayHaveOrphans(context.Background(), env); got != wantMay {
				t.Errorf("may have orphans = %v, want %v", got, wantMay)
			}
			// The first sweep only notes it; the one after the grace stops it.
			now := t0
			reaper := &Reaper{Idle: OrphanIdle, Now: func() time.Time { return now }}
			if stopped, err := reaper.End(context.Background(), env, idx); err != nil || len(stopped) != 0 {
				t.Fatalf("the first sweep stopped %+v, %v", stopped, err)
			}
			now = later
			stopped, err := reaper.End(context.Background(), env, idx)
			if err != nil {
				t.Fatal(err)
			}
			closed := slices.ContainsFunc(h.commands, func(cmd []string) bool { return strings.Join(cmd, " ") == "tmux kill-pane -t %3" })
			if closed != c.wantStop || (len(stopped) == 1) != c.wantStop {
				t.Fatalf("stopped %+v, pane closed %v; want stopped %v", stopped, closed, c.wantStop)
			}
			if c.wantStop && (stopped[0].Session.ID != "cc-helper" || stopped[0].StartedBy != r.StartedBy || stopped[0].How != "closed tmux pane %3") {
				t.Fatalf("stopped %+v", stopped[0])
			}
		})
	}
}

func TestReaperStopsEachHelperOnce(t *testing.T) {
	h := orphanHost(t)
	env := h.env()
	delete(h.procs, 50)
	// A second record for the same helper (a pending one bound twice, say) closes nothing more.
	for range 2 {
		if err := env.saveLaunch(helperRecord(h)); err != nil {
			t.Fatal(err)
		}
	}
	idx := Index{Sessions: []Session{{ID: "cc-helper", Agent: agentapi.Claude, PID: 10, TTY: "/dev/ttys010", Status: agentapi.StatusIdle}}}
	stopped, err := (&Reaper{}).End(context.Background(), env, idx)
	if err != nil || len(stopped) != 1 {
		t.Fatalf("stopped %+v, %v", stopped, err)
	}
}

func TestReaperGivesAnOrphanThatSaysNothingOfItsActivityItsGrace(t *testing.T) {
	h := orphanHost(t)
	env := h.env()
	delete(h.procs, 50)
	if err := env.saveLaunch(helperRecord(h)); err != nil {
		t.Fatal(err)
	}
	// Most agents leave UpdatedAt unset: the grace runs from the first sweep that saw it idle.
	helper := Session{ID: "cc-helper", Agent: agentapi.Claude, PID: 10, TTY: "/dev/ttys010", Status: agentapi.StatusIdle}
	now := time.Now()
	reaper := &Reaper{Idle: OrphanIdle, Now: func() time.Time { return now }}
	sweep := func(status string) int {
		t.Helper()
		helper.Status = status
		stopped, err := reaper.End(context.Background(), env, Index{Sessions: []Session{helper}})
		if err != nil {
			t.Fatal(err)
		}
		return len(stopped)
	}
	steps := []struct {
		after  time.Duration
		status string
		want   int
	}{
		{0, agentapi.StatusIdle, 0},
		{OrphanIdle - time.Second, agentapi.StatusIdle, 0},
		{time.Second, agentapi.StatusWorking, 0}, // back at work: its wait starts again
		{time.Second, agentapi.StatusIdle, 0},
		{OrphanIdle - time.Second, agentapi.StatusIdle, 0},
		{time.Second, agentapi.StatusIdle, 1},
	}
	for i, step := range steps {
		now = now.Add(step.after)
		if got := sweep(step.status); got != step.want {
			t.Fatalf("step %d (%s after %s): stopped %d, want %d", i, step.status, step.after, got, step.want)
		}
	}
}

func TestReaperFollowsARenamedPiHelper(t *testing.T) {
	h := orphanHost(t)
	env := h.env()
	delete(h.procs, 50)
	r := helperRecord(h)
	r.Session, r.Agent = "pi-pid-10", agentapi.Pi
	if err := env.saveLaunch(r); err != nil {
		t.Fatal(err)
	}
	// Pi took its session file's ID; the process is the one started.
	idx := Index{Sessions: []Session{{ID: "pi-file-id", Agent: agentapi.Pi, PID: 10, TTY: "/dev/ttys010", Status: agentapi.StatusIdle}}}
	stopped, err := (&Reaper{}).End(context.Background(), env, idx)
	if err != nil || len(stopped) != 1 || stopped[0].Session.ID != "pi-file-id" || stopped[0].How != "closed tmux pane %3" {
		t.Fatalf("stopped %+v, %v", stopped, err)
	}
}

func TestStartedForNamesTheAgentAPaneWasOpenedFor(t *testing.T) {
	h := orphanHost(t)
	env := h.env()
	ctx := context.Background()
	helper := Session{ID: "cc-helper", Agent: agentapi.Claude, PID: 10}
	if by, err := env.StartedFor(ctx, helper); err != nil || by != "" {
		t.Fatalf("with no record: %q, %v", by, err)
	}
	if err := env.saveLaunch(helperRecord(h)); err != nil {
		t.Fatal(err)
	}
	if by, err := env.StartedFor(ctx, helper); err != nil || by != "cc-boss" {
		t.Fatalf("started for %q, %v; want cc-boss", by, err)
	}
	// Another session, or the same one in another process, is not the one the pane was opened for.
	if by, _ := env.StartedFor(ctx, Session{ID: "cc-other", Agent: agentapi.Claude, PID: 10}); by != "" {
		t.Fatalf("another session in the pane: %q", by)
	}
	h.procs[10] = Process{PID: 10, TTY: "/dev/ttys010", Command: "claude", Start: time.Now()}
	if by, _ := h.env().StartedFor(ctx, helper); by != "" {
		t.Fatalf("a later process with the same PID: %q", by)
	}
}

func TestLaunchRecordsTheAgentItStartedFor(t *testing.T) {
	h, dir := launchHost(t, agentapi.MuxTmux, func(a []string) []byte { return when(a[0] == "tmux" && a[1] == "new-session", "%7\n") })
	began := time.Now().Add(-time.Hour)
	h.procs[60] = Process{PID: 60, Command: "claude", Start: began}
	if _, err := Launch(context.Background(), newEnvFor(h), []Provider{claudeProvider{}}, LaunchOptions{
		Kind: agentapi.Claude, Dir: dir, Name: "helper", Mux: agentapi.MuxTmux, StartedBy: Starter{ID: "cc-boss", PID: 60},
		Timeout: 5 * time.Second, Interval: time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}
	records, err := h.env().launches()
	if err != nil || len(records) != 1 {
		t.Fatalf("records %+v, %v", records, err)
	}
	if r := records[0]; r.StartedBy != "cc-boss" || r.StarterPID != 60 || !r.StarterStarted.Equal(began) || r.Pane != "%7" {
		t.Fatalf("record %+v", r)
	}
	// The pane closes with the agent, whatever the user's tmux keeps of ended commands.
	if !slices.ContainsFunc(h.commands, func(cmd []string) bool {
		return strings.Join(cmd, " ") == "tmux set-option -p -t %7 remain-on-exit off"
	}) {
		t.Fatalf("remain-on-exit was left to the user's tmux: %q", h.commands)
	}
}

func TestBindLaunchKeepsTheStarter(t *testing.T) {
	h := orphanHost(t)
	env := h.env()
	at := Location{Mux: agentapi.MuxTmux, Pane: "%3"}
	pending := env.launchIdentity(Session{Agent: agentapi.Claude}, at).startedBy(context.Background(), env, Starter{ID: "cc-boss", PID: 50})
	pending.RepoRoot, pending.Worktree = "/repo", "/wt"
	if err := env.saveLaunch(pending); err != nil {
		t.Fatal(err)
	}
	if err := env.bindLaunch(Session{ID: "cc-helper", Agent: agentapi.Claude, PID: 10}, at, checkout{root: "/repo", WorktreeResult: agentapi.WorktreeResult{Worktree: "/wt"}}); err != nil {
		t.Fatal(err)
	}
	records, _ := env.launches()
	if len(records) != 1 || records[0].Session != "cc-helper" || records[0].StartedBy != "cc-boss" || records[0].StarterPID != 50 {
		t.Fatalf("records %+v", records)
	}
}
