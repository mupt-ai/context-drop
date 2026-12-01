package pool

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
)

func followEnv(procs ...agents.Process) *agents.Env {
	table := map[int]agents.Process{}
	for _, p := range procs {
		table[p.PID] = p
	}
	return &agents.Env{
		Getenv:    func(string) string { return "" },
		Processes: func(context.Context) (map[int]agents.Process, error) { return table, nil },
	}
}

// followed writes a share file that follows these processes and has added no session.
func followed(t *testing.T, home string, procs ...SharedProcess) {
	t.Helper()
	if err := SaveShared(home, nil, func(string) bool { return true }, time.Now(), procs, nil); err != nil {
		t.Fatal(err)
	}
}

func session(id string, pid int) agents.Session {
	return agents.Session{ID: id, Agent: agents.Claude, PID: pid}
}

func TestFollowKeepsAnAgentSharedWhenItTakesANewSession(t *testing.T) {
	home, ctx := t.TempDir(), context.Background()
	started := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	now := started.Add(time.Hour)
	live := func(string) bool { return true }
	if err := SaveAdded(home, []AddedAgent{{ID: "cc-0000000a", Added: started}}, live, now); err != nil {
		t.Fatal(err)
	}
	list, _ := LoadAdded(home)
	if err := SaveShared(home, list, live, now, []SharedProcess{{PID: 42, Started: started, Added: started}}, nil); err != nil {
		t.Fatal(err)
	}
	env := followEnv(agents.Process{PID: 42, PPID: 1, Start: started, Command: "claude"},
		agents.Process{PID: 43, PPID: 1, Start: started, Command: "claude"})

	// /clear: the same process now holds another session, and one nobody shared runs beside it.
	idx := agents.Index{Sessions: []agents.Session{session("cc-0000000b", 42), session("cc-0000000c", 43)}}
	if err := Follow(ctx, env, idx, home, now); err != nil {
		t.Fatal(err)
	}
	if got := AddedIDs(home)(); !slices.Equal(got, []string{"cc-0000000a", "cc-0000000b"}) {
		t.Fatalf("after a new session in the shared process, added = %v", got)
	}

	// Saving the list again, as `share` does, keeps following the process.
	list, _ = LoadAdded(home)
	if err := SaveAdded(home, list, live, now); err != nil {
		t.Fatal(err)
	}
	if procs, err := LoadProcesses(home); err != nil || len(procs) != 1 || procs[0].PID != 42 {
		t.Fatalf("processes after a save = %+v, %v", procs, err)
	}
}

func TestFollowAddsTheSessionsOfWhatAFollowedProcessStarted(t *testing.T) {
	home, ctx := t.TempDir(), context.Background()
	started := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	followed(t, home, SharedProcess{PID: 10, Started: started, Added: started})
	// 10 started a wrapper (11) that runs the agent (12); 20 is someone else's agent.
	env := followEnv(agents.Process{PID: 10, PPID: 1, Start: started}, agents.Process{PID: 11, PPID: 10}, agents.Process{PID: 12, PPID: 11},
		agents.Process{PID: 20, PPID: 1})
	idx := agents.Index{Sessions: []agents.Session{session("cc-0000000a", 12), session("cc-0000000b", 20),
		{ID: "cc-0000000a/sub", Agent: agents.Claude, PID: 12, Subagent: true}}}
	if err := Follow(ctx, env, idx, home, started); err != nil {
		t.Fatal(err)
	}
	if got := AddedIDs(home)(); !slices.Equal(got, []string{"cc-0000000a"}) {
		t.Fatalf("added = %v, want only the session under the followed process", got)
	}
}

func TestFollowLeavesAProcessThatServesSeveralSessions(t *testing.T) {
	home, ctx := t.TempDir(), context.Background()
	started := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	followed(t, home, SharedProcess{PID: 42, Started: started, Added: started})
	env := followEnv(agents.Process{PID: 42, PPID: 1, Start: started})
	idx := agents.Index{Sessions: []agents.Session{session("cx-0000000a", 42), session("cx-0000000b", 42)}}
	if err := Follow(ctx, env, idx, home, started); err != nil {
		t.Fatal(err)
	}
	if got := AddedIDs(home)(); len(got) != 0 {
		t.Fatalf("added = %v: which of a server's sessions is the person's cannot be told", got)
	}
}

func TestFollowForgetsAProcessThatEndedOrWhosePIDWasReused(t *testing.T) {
	home, ctx := t.TempDir(), context.Background()
	started := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	followed(t, home, SharedProcess{PID: 42, Started: started, Added: started}, SharedProcess{PID: 43, Started: started, Added: started})
	// 42 is gone; 43 is a later process that was given the same PID.
	env := followEnv(agents.Process{PID: 43, PPID: 1, Start: started.Add(time.Hour)})
	idx := agents.Index{Sessions: []agents.Session{session("cc-0000000a", 43)}}
	if err := Follow(ctx, env, idx, home, started); err != nil {
		t.Fatal(err)
	}
	if got := AddedIDs(home)(); len(got) != 0 {
		t.Fatalf("added = %v: a new process with an old PID is not the shared agent", got)
	}
	if procs, _ := LoadProcesses(home); len(procs) != 0 {
		t.Fatalf("still following %+v", procs)
	}
}

func TestFollowDoesNothingOnAMachineThatFollowsNoProcess(t *testing.T) {
	home := t.TempDir()
	idx := agents.Index{Sessions: []agents.Session{session("cc-0000000a", 42)}}
	if err := Follow(context.Background(), followEnv(agents.Process{PID: 42}), idx, home, time.Now()); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(home); len(entries) != 0 {
		t.Fatalf("Follow wrote %v with nothing to follow", entries)
	}
}

func TestSaveSharedTakesASessionOffAndStopsFollowingItInOneWrite(t *testing.T) {
	home := t.TempDir()
	started := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	p := SharedProcess{PID: 42, Started: started, Added: started}
	live := func(string) bool { return true }
	// The same process named twice is followed once.
	if err := SaveShared(home, []AddedAgent{{ID: "cc-0000000a", Added: started}}, live, started, []SharedProcess{p, p, {PID: 43, Started: started, Added: started}}, nil); err != nil {
		t.Fatal(err)
	}
	if procs, _ := LoadProcesses(home); len(procs) != 2 {
		t.Fatalf("processes = %+v, want 42 and 43 once each", procs)
	}
	if err := SaveShared(home, nil, live, started, nil, func(p SharedProcess) bool { return p.PID == 42 }); err != nil {
		t.Fatal(err)
	}
	if procs, _ := LoadProcesses(home); len(procs) != 1 || procs[0].PID != 43 || len(AddedIDs(home)()) != 0 {
		t.Fatalf("after the write: processes %+v, added %v", procs, AddedIDs(home)())
	}
}

func TestFollowNotesTheProcessOfASessionSharedEarlierOrResumed(t *testing.T) {
	home, ctx := t.TempDir(), context.Background()
	started := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	now := started.Add(time.Hour)
	// Added by ID only, as before processes were followed, or resumed since in a new process.
	if err := SaveAdded(home, []AddedAgent{{ID: "cc-0000000a", Added: started}}, func(string) bool { return true }, now); err != nil {
		t.Fatal(err)
	}
	env := followEnv(agents.Process{PID: 42, PPID: 1, Start: started, Command: "claude"})
	if err := Follow(ctx, env, agents.Index{Sessions: []agents.Session{session("cc-0000000a", 42)}}, home, now); err != nil {
		t.Fatal(err)
	}
	if procs, _ := LoadProcesses(home); len(procs) != 1 || procs[0].PID != 42 || !procs[0].Started.Equal(started) {
		t.Fatalf("processes = %+v, want the running session's", procs)
	}
	// Then /clear in it.
	if err := Follow(ctx, env, agents.Index{Sessions: []agents.Session{session("cc-0000000b", 42)}}, home, now); err != nil {
		t.Fatal(err)
	}
	if got := AddedIDs(home)(); !slices.Equal(got, []string{"cc-0000000a", "cc-0000000b"}) {
		t.Fatalf("added = %v", got)
	}

	// A session an app runs, or one of several a server holds, is shared by its ID alone.
	home = t.TempDir()
	if err := SaveAdded(home, []AddedAgent{{ID: "cx-0000000a", Added: started}}, func(string) bool { return true }, now); err != nil {
		t.Fatal(err)
	}
	server := followEnv(agents.Process{PID: 50, PPID: 1, Start: started, Command: "codex app-server --listen ws://127.0.0.1:1"})
	if err := Follow(ctx, server, agents.Index{Sessions: []agents.Session{session("cx-0000000a", 50)}}, home, now); err != nil {
		t.Fatal(err)
	}
	if procs, _ := LoadProcesses(home); len(procs) != 0 {
		t.Fatalf("following a server process: %+v", procs)
	}
}
