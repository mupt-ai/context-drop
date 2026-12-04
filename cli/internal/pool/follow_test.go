package pool

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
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

// followed writes a share file that follows these processes and has added no session, as a command
// that starts an agent itself does.
func followed(t *testing.T, home string, procs ...SharedProcess) {
	t.Helper()
	for _, p := range procs {
		if err := FollowProcess(home, p); err != nil {
			t.Fatal(err)
		}
	}
	// Following one again changes nothing.
	if len(procs) > 0 {
		if err := FollowProcess(home, procs[0]); err != nil {
			t.Fatal(err)
		}
		if got, _ := LoadProcesses(home); len(got) != len(procs) {
			t.Fatalf("following %+v, want %d processes", got, len(procs))
		}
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
	if err := SaveShared(home, live, now, SharedChange{Follow: []SharedProcess{{PID: 42, Started: started, Added: started}}}); err != nil {
		t.Fatal(err)
	}
	env := followEnv(agents.Process{PID: 42, PPID: 1, Start: started, Command: "claude"},
		agents.Process{PID: 43, PPID: 1, Start: started, Command: "claude"})

	// /clear: the same process now holds another session, and one nobody shared runs beside it.
	idx := agents.Index{Sessions: []agents.Session{session("cc-0000000b", 42), session("cc-0000000c", 43)}}
	if err := Follow(ctx, env, nil, idx, home, now); err != nil {
		t.Fatal(err)
	}
	if got := AddedIDs(home)(); !slices.Equal(got, []string{"cc-0000000a", "cc-0000000b"}) {
		t.Fatalf("after a new session in the shared process, added = %v", got)
	}

	// Saving the list again, as `share` does, keeps following the process.
	list, _ := LoadAdded(home)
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
	if err := Follow(ctx, env, nil, idx, home, started); err != nil {
		t.Fatal(err)
	}
	if got := AddedIDs(home)(); !slices.Equal(got, []string{"cc-0000000a"}) {
		t.Fatalf("added = %v, want only the session under the followed process", got)
	}
}

func TestFollowLeavesAProcessThatServesSeveralSessions(t *testing.T) {
	home, ctx := t.TempDir(), context.Background()
	started := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	agent := SharedChange{Follow: []SharedProcess{{PID: 42, Started: started, Added: started}}}
	if err := SaveShared(home, func(string) bool { return true }, started, agent); err != nil {
		t.Fatal(err)
	}
	env := followEnv(agents.Process{PID: 42, PPID: 1, Start: started})
	idx := agents.Index{Sessions: []agents.Session{session("cx-0000000a", 42), session("cx-0000000b", 42)}}
	if err := Follow(ctx, env, nil, idx, home, started); err != nil {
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
	if err := Follow(ctx, env, nil, idx, home, started); err != nil {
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
	if err := Follow(context.Background(), followEnv(agents.Process{PID: 42}), nil, idx, home, time.Now()); err != nil {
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
	if err := SaveShared(home, live, started, SharedChange{Add: []AddedAgent{{ID: "cc-0000000a", Added: started}}, Follow: []SharedProcess{p, p, {PID: 43, Started: started, Added: started}}}); err != nil {
		t.Fatal(err)
	}
	if procs, _ := LoadProcesses(home); len(procs) != 2 {
		t.Fatalf("processes = %+v, want 42 and 43 once each", procs)
	}
	if err := SaveShared(home, live, started, SharedChange{Remove: []string{"cc-0000000a"}, Unfollow: func(p SharedProcess) bool { return p.PID == 42 }}); err != nil {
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
	if err := Follow(ctx, env, nil, agents.Index{Sessions: []agents.Session{session("cc-0000000a", 42)}}, home, now); err != nil {
		t.Fatal(err)
	}
	if procs, _ := LoadProcesses(home); len(procs) != 1 || procs[0].PID != 42 || !procs[0].Started.Equal(started) {
		t.Fatalf("processes = %+v, want the running session's", procs)
	}
	// Then /clear in it.
	if err := Follow(ctx, env, nil, agents.Index{Sessions: []agents.Session{session("cc-0000000b", 42)}}, home, now); err != nil {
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
	if err := Follow(ctx, server, nil, agents.Index{Sessions: []agents.Session{session("cx-0000000a", 50)}}, home, now); err != nil {
		t.Fatal(err)
	}
	if procs, _ := LoadProcesses(home); len(procs) != 0 {
		t.Fatalf("following a server process: %+v", procs)
	}
}

// lineage is a provider whose sessions came from the ones it is told, nearest first.
// Every link in it is a fork unless its name says it is the same conversation under a new ID.
type lineage struct {
	agents.Provider
	from map[string][]string
}

func (lineage) Kind() string { return agents.Claude }

func (l lineage) Ancestors(_ *agents.Env, s agents.Session) []agents.Ancestor {
	var out []agents.Ancestor
	for _, native := range l.from[s.NativeID] {
		out = append(out, agents.Ancestor{NativeID: native, Fork: !strings.HasPrefix(native, "cleared-")})
	}
	return out
}

func TestFollowAddsWhatContinuesAnAddedSessionUnlessItWasTakenOff(t *testing.T) {
	home, ctx := t.TempDir(), context.Background()
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	id := func(native string) string { return agents.MakeID(agents.Claude, native) }
	live := func(native string, pid int) agents.Session {
		return agents.Session{ID: id(native), NativeID: native, Agent: agents.Claude, PID: pid}
	}
	// "shared" was added. "took-off" was forked from it and taken off the network by hand.
	change := SharedChange{Add: []AddedAgent{{ID: id("shared"), Added: now}}, Remove: []string{id("took-off")}}
	if err := SaveShared(home, func(string) bool { return true }, now, change); err != nil {
		t.Fatal(err)
	}
	providers := []agents.Provider{lineage{from: map[string][]string{
		"fork":            {"shared"},             // forked from the shared session
		"fork-of-fork":    {"fork", "shared"},     // and a fork of that fork
		"took-off":        {"shared"},             // taken off: stays off
		"fork-of-private": {"took-off", "shared"}, // continues the one taken off, so it is not shared either
		"cleared":         {"someone-else"},       // continues a session nobody shared
		"fresh":           nil,                    // began from nothing
		"sub":             {"shared"},             // a subagent follows its parent, not its own record
	}}}
	idx := agents.Index{Sessions: []agents.Session{
		live("fork", 1), live("fork-of-fork", 2), live("took-off", 3), live("fork-of-private", 4), live("cleared", 5), live("fresh", 6),
		{ID: id("fresh") + "/sub", NativeID: "sub", Agent: agents.Claude, PID: 6, Subagent: true},
	}}
	env := followEnv(agents.Process{PID: 1}, agents.Process{PID: 2}, agents.Process{PID: 3}, agents.Process{PID: 4}, agents.Process{PID: 5}, agents.Process{PID: 6})
	if err := Follow(ctx, env, providers, idx, home, now); err != nil {
		t.Fatal(err)
	}
	got := AddedIDs(home)()
	slices.Sort(got)
	want := []string{id("shared"), id("fork"), id("fork-of-fork")}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("added = %v, want %v", got, want)
	}

	// Added again by hand, the one taken off is shared, and so is what continues it.
	if err := SaveShared(home, func(string) bool { return true }, now, SharedChange{Add: []AddedAgent{{ID: id("took-off")}}}); err != nil {
		t.Fatal(err)
	}
	if err := Follow(ctx, env, providers, idx, home, now); err != nil {
		t.Fatal(err)
	}
	if got := AddedIDs(home)(); !slices.Contains(got, id("fork-of-private")) {
		t.Fatalf("added = %v, want the fork of the session that was added again", got)
	}
}

func TestSaveSharedForgetsASessionTakenOffAMonthAfterItEnds(t *testing.T) {
	home := t.TempDir()
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	nobody := func(string) bool { return false }
	if err := SaveShared(home, nobody, now, SharedChange{Remove: []string{"cc-0000000a", "cc-0000000a"}}); err != nil {
		t.Fatal(err)
	}
	f, _ := loadAddedFile(home)
	if len(f.Removed) != 1 || f.Removed[0].ID != "cc-0000000a" {
		t.Fatalf("removed = %+v, want it once", f.Removed)
	}
	if err := SaveShared(home, nobody, now.Add(31*24*time.Hour), SharedChange{}); err != nil {
		t.Fatal(err)
	}
	if f, _ := loadAddedFile(home); len(f.Removed) != 0 {
		t.Fatalf("still remembers %+v a month after it ended", f.Removed)
	}
}

func TestFollowRecordsWhatEachAddedSessionCarriesOn(t *testing.T) {
	home, ctx := t.TempDir(), context.Background()
	started := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	id := func(native string) string { return agents.MakeID(agents.Claude, native) }
	live := func(native string, pid int) agents.Session {
		return agents.Session{ID: id(native), NativeID: native, Agent: agents.Claude, PID: pid}
	}
	if err := SaveAdded(home, []AddedAgent{{ID: id("first"), Added: started}}, func(string) bool { return true }, started); err != nil {
		t.Fatal(err)
	}
	env := followEnv(agents.Process{PID: 42, PPID: 1, Start: started, Command: "claude"}, agents.Process{PID: 43, PPID: 1, Start: started, Command: "claude"})
	providers := []agents.Provider{lineage{from: map[string][]string{"fork": {"second", "first"}}}}

	// The shared session's process is noted with it; then /clear twice, and a fork of the second.
	for _, sessions := range [][]agents.Session{
		{live("first", 42)},
		{live("second", 42)},
		{live("third", 42), live("fork", 43)},
	} {
		if err := Follow(ctx, env, providers, agents.Index{Sessions: sessions}, home, started); err != nil {
			t.Fatal(err)
		}
	}
	list, _ := LoadAdded(home)
	from := map[string]string{}
	for _, a := range list {
		from[a.ID] = a.From
	}
	want := map[string]string{id("first"): "", id("second"): id("first"), id("third"): id("second"), id("fork"): id("second")}
	if len(from) != len(want) {
		t.Fatalf("added %v, want %v", from, want)
	}
	for k, v := range want {
		if from[k] != v {
			t.Errorf("%s carries on %q, want %q", k, from[k], v)
		}
	}
	if procs, _ := LoadProcesses(home); len(procs) != 2 || procs[0].Session != id("third") {
		t.Fatalf("processes = %+v, want 42 holding the third session, and the fork's own", procs)
	}

	if forked := slices.IndexFunc(list, func(a AddedAgent) bool { return a.ID == id("fork") }); forked < 0 || !list[forked].Fork {
		t.Fatalf("the fork is not marked as one: %+v", list)
	}

	// first, second and third are one conversation: taking any of them off means all three. The fork
	// is its own.
	chat := []string{id("first"), id("second"), id("third")}
	for _, one := range chat {
		got := append(SameChat(list, one), one)
		slices.Sort(got)
		want := slices.Clone(chat)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("SameChat(%s) and itself = %v, want %v", one, got, want)
		}
	}
	if got := SameChat(list, id("fork")); len(got) != 0 {
		t.Fatalf("SameChat(fork) = %v, want nothing: a fork is a conversation of its own", got)
	}
}

// A command reads the list, asks a person, and writes later. What the daemon added in between stays.
func TestSaveSharedKeepsWhatWasAddedSinceTheCommandReadTheFile(t *testing.T) {
	home := t.TempDir()
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	ended := func(string) bool { return false }
	if err := SaveAdded(home, []AddedAgent{{ID: "cc-0000000a", Added: now}}, ended, now); err != nil {
		t.Fatal(err)
	}
	// `share` has read [a]. Meanwhile the agent cleared, the daemon added b for it, and the agent ended.
	if err := updateAdded(home, func(f *addedFile) bool {
		f.Agents = append(f.Agents, AddedAgent{ID: "cc-0000000b", Added: now, From: "cc-0000000a"})
		return true
	}); err != nil {
		t.Fatal(err)
	}
	// Now `share` writes: it adds c, and knows nothing of b.
	if err := SaveShared(home, ended, now, SharedChange{Add: []AddedAgent{{ID: "cc-0000000c"}}}); err != nil {
		t.Fatal(err)
	}
	if got := AddedIDs(home)(); !slices.Equal(got, []string{"cc-0000000a", "cc-0000000b", "cc-0000000c"}) {
		t.Fatalf("added = %v: the session added in between was written away", got)
	}
	// And an `unshare` of a, read just as early, takes b with it: it carries a on.
	if err := SaveShared(home, ended, now, SharedChange{Remove: []string{"cc-0000000a"}}); err != nil {
		t.Fatal(err)
	}
	if got := AddedIDs(home)(); !slices.Equal(got, []string{"cc-0000000c"}) {
		t.Fatalf("added = %v, want only c", got)
	}
	f, _ := loadAddedFile(home)
	if len(f.Removed) != 2 {
		t.Fatalf("removed = %+v, want a and b remembered", f.Removed)
	}
}

// An agent that a shared agent starts, from its shell say, is another piece of work that nobody added.
func TestFollowDoesNotShareTheAgentsASharedAgentStarts(t *testing.T) {
	ctx := context.Background()
	started := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	// 10 is `cdrop claude`; 12 the agent it started, through a wrapper (11); 14 an agent that
	// one started from its shell (13).
	env := followEnv(agents.Process{PID: 10, PPID: 1, Start: started}, agents.Process{PID: 11, PPID: 10}, agents.Process{PID: 12, PPID: 11, Start: started},
		agents.Process{PID: 13, PPID: 12}, agents.Process{PID: 14, PPID: 13})
	idx := agents.Index{Sessions: []agents.Session{session("cc-0000000a", 12), session("cx-0000000b", 14)}}

	// Under a launcher: the agent it started, and not the one that agent started.
	home := t.TempDir()
	followed(t, home, SharedProcess{PID: 10, Started: started, Added: started})
	if err := Follow(ctx, env, nil, idx, home, started); err != nil {
		t.Fatal(err)
	}
	if got := AddedIDs(home)(); !slices.Equal(got, []string{"cc-0000000a"}) {
		t.Fatalf("under a launcher, added = %v, want only the agent it started", got)
	}

	// Under an agent a person shared: its own session, which is already added, and nothing below it.
	home = t.TempDir()
	if err := SaveAdded(home, []AddedAgent{{ID: "cc-0000000a", Added: started}}, func(string) bool { return true }, started); err != nil {
		t.Fatal(err)
	}
	for scan := 0; scan < 2; scan++ {
		if err := Follow(ctx, env, nil, idx, home, started); err != nil {
			t.Fatal(err)
		}
	}
	if got := AddedIDs(home)(); !slices.Equal(got, []string{"cc-0000000a"}) {
		t.Fatalf("under a shared agent, added = %v, want it alone", got)
	}
	if procs, _ := LoadProcesses(home); len(procs) != 1 || procs[0].PID != 12 || procs[0].Launcher {
		t.Fatalf("processes = %+v, want the shared agent's own, not a launcher", procs)
	}
}

// Taking any ID of a conversation off takes all of it off, in either direction, and leaves its forks.
func TestTakingOffAnyIDOfAConversationTakesItAllAndLeavesItsForks(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	ended := func(string) bool { return false }
	// a was shared; the agent cleared into b, then c; f was forked from b.
	seed := []AddedAgent{{ID: "a", Added: now}, {ID: "b", Added: now, From: "a"}, {ID: "c", Added: now, From: "b"}, {ID: "f", Added: now, From: "b", Fork: true}}
	for _, take := range []string{"a", "b", "c"} {
		home := t.TempDir()
		if err := updateAdded(home, func(f *addedFile) bool { f.Agents = slices.Clone(seed); return true }); err != nil {
			t.Fatal(err)
		}
		if err := SaveShared(home, ended, now, SharedChange{Remove: []string{take}}); err != nil {
			t.Fatal(err)
		}
		if got := AddedIDs(home)(); !slices.Equal(got, []string{"f"}) {
			t.Errorf("unshare %s: added = %v, want only the fork", take, got)
		}
		f, _ := loadAddedFile(home)
		var removed []string
		for _, r := range f.Removed {
			removed = append(removed, r.ID)
		}
		slices.Sort(removed)
		if !slices.Equal(removed, []string{"a", "b", "c"}) {
			t.Errorf("unshare %s: remembered as taken off %v, want a, b and c", take, removed)
		}
	}
	// And the fork taken off leaves the conversation it came from.
	home := t.TempDir()
	if err := updateAdded(home, func(f *addedFile) bool { f.Agents = slices.Clone(seed); return true }); err != nil {
		t.Fatal(err)
	}
	if err := SaveShared(home, ended, now, SharedChange{Remove: []string{"f"}}); err != nil {
		t.Fatal(err)
	}
	if got := AddedIDs(home)(); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Errorf("unshare f: added = %v, want a, b and c", got)
	}
}

// A fork cleared before the daemon saw it: the session it cleared into records the fork it came from,
// not the shared session further back, so the fork resumed later is known to be the same conversation.
func TestAClearedForkTheDaemonNeverSawIsStillOneConversation(t *testing.T) {
	home, ctx := t.TempDir(), context.Background()
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	id := func(native string) string { return agents.MakeID(agents.Claude, native) }
	live := func(native string, pid int) agents.Session {
		return agents.Session{ID: id(native), NativeID: native, Agent: agents.Claude, PID: pid}
	}
	if err := SaveAdded(home, []AddedAgent{{ID: id("shared"), Added: now}}, func(string) bool { return true }, now); err != nil {
		t.Fatal(err)
	}
	// "cleared-fork" was forked from "shared", then cleared into "g", between two scans. The test's
	// lineage reads an ancestor named "cleared-" as one the next session was cleared from.
	providers := []agents.Provider{lineage{from: map[string][]string{
		"g":            {"cleared-fork", "shared"},
		"cleared-fork": {"shared"},
	}}}
	env := followEnv(agents.Process{PID: 1}, agents.Process{PID: 2})
	if err := Follow(ctx, env, providers, agents.Index{Sessions: []agents.Session{live("g", 1)}}, home, now); err != nil {
		t.Fatal(err)
	}
	list, _ := LoadAdded(home)
	i := slices.IndexFunc(list, func(a AddedAgent) bool { return a.ID == id("g") })
	j := slices.IndexFunc(list, func(a AddedAgent) bool { return a.ID == id("cleared-fork") })
	if i < 0 || list[i].From != id("cleared-fork") || list[i].Fork || j < 0 || list[j].From != id("shared") || !list[j].Fork {
		t.Fatalf("added = %+v, want g the same conversation as the fork, and the fork a fork of the shared session", list)
	}
	// Unsharing g takes the fork with it, though the fork was never added: resumed later, it stays off.
	if err := SaveShared(home, func(string) bool { return false }, now, SharedChange{Remove: []string{id("g")}}); err != nil {
		t.Fatal(err)
	}
	f, _ := loadAddedFile(home)
	if !slices.ContainsFunc(f.Removed, func(r RemovedAgent) bool { return r.ID == id("cleared-fork") }) {
		t.Fatalf("removed = %+v, want the fork remembered as taken off", f.Removed)
	}
	if err := Follow(ctx, env, providers, agents.Index{Sessions: []agents.Session{live("cleared-fork", 2)}}, home, now); err != nil {
		t.Fatal(err)
	}
	if got := AddedIDs(home)(); !slices.Equal(got, []string{id("shared")}) {
		t.Fatalf("after the fork was resumed, added = %v, want only the shared session", got)
	}
}

// Two /clears, the middle one never seen by the daemon: the three are still one conversation, so
// unsharing the first or the last takes off all of it.
func TestAConversationStaysWholeThroughASessionTheDaemonNeverSaw(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	id := func(native string) string { return agents.MakeID(agents.Claude, native) }
	// "c" was cleared from "cleared-b", which was cleared from "cleared-a"; the daemon saw only a and c.
	providers := []agents.Provider{lineage{from: map[string][]string{"c": {"cleared-b", "cleared-a"}}}}
	env := followEnv(agents.Process{PID: 1})
	c := agents.Session{ID: id("c"), NativeID: "c", Agent: agents.Claude, PID: 1}
	for _, take := range []string{id("cleared-a"), id("c")} {
		home := t.TempDir()
		if err := SaveAdded(home, []AddedAgent{{ID: id("cleared-a"), Added: now}}, func(string) bool { return true }, now); err != nil {
			t.Fatal(err)
		}
		if err := Follow(ctx, env, providers, agents.Index{Sessions: []agents.Session{c}}, home, now); err != nil {
			t.Fatal(err)
		}
		if got := AddedIDs(home)(); len(got) != 3 {
			t.Fatalf("added = %v, want a, the b between, and c", got)
		}
		if err := SaveShared(home, func(string) bool { return false }, now, SharedChange{Remove: []string{take}}); err != nil {
			t.Fatal(err)
		}
		if got := AddedIDs(home)(); len(got) != 0 {
			t.Errorf("unshare %s: added = %v, want nothing", take, got)
		}
	}
}

// A launcher (`context-drop <agent>`) started while a daemon discovery scan is in flight writes its
// PID to shared.json after env.Procs was cached. Follow must read a fresh process table for pruning
// so the live launcher is not deleted, while still attributing discovered sessions using discovery's
// own process snapshot so PID reuse cannot misattribute a stale private session.
func TestFollowReadsFreshProcessTableSoANewLauncherIsNotPruned(t *testing.T) {
	home, ctx := t.TempDir(), context.Background()
	started := time.Date(2026, 12, 2, 12, 33, 59, 0, time.UTC)
	live := map[int]agents.Process{
		10: {PID: 10, PPID: 1, Start: started.Add(-time.Hour), Command: "claude"},
		55: {PID: 55, PPID: 1, Start: started.Add(-time.Minute), Command: "agy"},
	}
	newEnv := func() *agents.Env {
		return &agents.Env{
			Getenv: func(string) string { return "" },
			Processes: func(context.Context) (map[int]agents.Process, error) {
				out := map[int]agents.Process{}
				for k, v := range live {
					out[k] = v
				}
				return out, nil
			},
		}
	}
	// Discovery caches the pre-launcher process table on env (PID 55 is an unrelated private agent).
	env := newEnv()
	if _, err := env.Procs(ctx); err != nil {
		t.Fatal(err)
	}
	// While discovery was running, PID 55 exited and was reused under a new `cdrop agy` launcher (PID 77).
	live[77] = agents.Process{PID: 77, PPID: 1, Start: started, Command: "cdrop agy"}
	live[55] = agents.Process{PID: 55, PPID: 77, Start: started, Command: "agy"}
	if err := FollowProcess(home, SharedProcess{PID: 77, Started: started, Added: started}); err != nil {
		t.Fatal(err)
	}
	// Follow with the stale discovery result must keep launcher 77 alive AND must not attribute
	// the old private session discovered on PID 55 to launcher 77.
	staleIdx := agents.Index{Sessions: []agents.Session{{ID: "ag-private1", Agent: agents.Antigravity, PID: 55}}}
	if err := Follow(ctx, env, nil, staleIdx, home, started.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if procs, _ := LoadProcesses(home); !slices.ContainsFunc(procs, func(p SharedProcess) bool { return p.PID == 77 }) {
		t.Fatalf("launcher 77 was pruned by stale cached procs: processes = %+v", procs)
	}
	if got := AddedIDs(home)(); len(got) != 0 {
		t.Fatalf("stale private session was misattributed across PID reuse: added = %v", got)
	}

	// On the next scan (fresh discovery snapshot seeing launcher 77 -> child 55), the new session is added.
	nextIdx := agents.Index{Sessions: []agents.Session{{ID: "ag-00000001", Agent: agents.Antigravity, PID: 55}}}
	if err := Follow(ctx, newEnv(), nil, nextIdx, home, started.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if got := AddedIDs(home)(); !slices.Equal(got, []string{"ag-00000001"}) {
		t.Fatalf("added = %v, want ag-00000001", got)
	}
}

// An older launcher above the new one holds the session too, and comes first in the file. It does not
// keep the newer launcher's resume off the network.
func TestFollowReSharesUnderANewLauncherBelowAnOlderOne(t *testing.T) {
	home, ctx := t.TempDir(), context.Background()
	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	if err := FollowProcess(home, SharedProcess{PID: 10, Started: t0.Add(-time.Minute), Added: t0.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := SaveShared(home, func(string) bool { return false }, t0, SharedChange{Remove: []string{"cc-0000000a"}}); err != nil {
		t.Fatal(err)
	}
	t1 := t0.Add(time.Minute)
	if err := FollowProcess(home, SharedProcess{PID: 20, Started: t1, Added: t1}); err != nil {
		t.Fatal(err)
	}
	env := followEnv(
		agents.Process{PID: 10, PPID: 1, Start: t0.Add(-time.Minute)},
		agents.Process{PID: 20, PPID: 10, Start: t1},
		agents.Process{PID: 21, PPID: 20, Start: t1, Command: "claude"},
	)
	if err := Follow(ctx, env, nil, agents.Index{Sessions: []agents.Session{session("cc-0000000a", 21)}}, home, t1.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if got := AddedIDs(home)(); !slices.Equal(got, []string{"cc-0000000a"}) {
		t.Fatalf("added = %v, want cc-0000000a", got)
	}
}

// Explicitly resuming a previously-unshared session under a new launcher (`cdrop <agent> --resume`)
// puts it back on the network, while a launcher from before the unshare does not.
func TestFollowReSharesAPreviouslyUnsharedSessionWhenResumedUnderANewLauncher(t *testing.T) {
	home, ctx := t.TempDir(), context.Background()
	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	if err := SaveShared(home, func(string) bool { return false }, t0, SharedChange{Remove: []string{"cc-0000000a"}}); err != nil {
		t.Fatal(err)
	}
	// A launcher started at or before t0 does not override the unshare.
	followed(t, home, SharedProcess{PID: 10, Started: t0.Add(-time.Minute), Added: t0.Add(-time.Minute)})
	env := followEnv(
		agents.Process{PID: 10, PPID: 1, Start: t0.Add(-time.Minute)},
		agents.Process{PID: 11, PPID: 10, Start: t0.Add(-time.Minute), Command: "claude"},
	)
	if err := Follow(ctx, env, nil, agents.Index{Sessions: []agents.Session{session("cc-0000000a", 11)}}, home, t0.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if got := AddedIDs(home)(); len(got) != 0 {
		t.Fatalf("older launcher re-added unshared session: %v", got)
	}

	// A new launcher started *after* the unshare explicitly asked to share the resumed session again.
	t1 := t0.Add(time.Minute)
	if err := FollowProcess(home, SharedProcess{PID: 20, Started: t1, Added: t1}); err != nil {
		t.Fatal(err)
	}
	env = followEnv(
		agents.Process{PID: 20, PPID: 1, Start: t1},
		agents.Process{PID: 21, PPID: 20, Start: t1, Command: "claude"},
	)
	if err := Follow(ctx, env, nil, agents.Index{Sessions: []agents.Session{session("cc-0000000a", 21)}}, home, t1.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if got := AddedIDs(home)(); !slices.Equal(got, []string{"cc-0000000a"}) {
		t.Fatalf("new launcher did not re-share resumed session: added = %v", got)
	}
	f, _ := loadAddedFile(home)
	if slices.ContainsFunc(f.Removed, func(r RemovedAgent) bool { return r.ID == "cc-0000000a" }) {
		t.Fatalf("re-shared session still in removed: %+v", f.Removed)
	}
}

// `unshare` stops following the processes above the session it takes off, for as long as they run: a
// command that started the agent does not follow itself again, and the record goes when it ends.
func TestAProcessStoppedFollowingIsNotFollowedAgainWhileItRuns(t *testing.T) {
	home, ctx := t.TempDir(), context.Background()
	started := time.Now().Add(-time.Minute).Truncate(time.Second)
	launcher := SharedProcess{PID: 900, Started: started, Added: time.Now().UTC()}
	if err := FollowProcess(home, launcher); err != nil {
		t.Fatal(err)
	}
	live := func(string) bool { return true }
	if err := SaveShared(home, live, time.Now(), SharedChange{Stop: []SharedProcess{launcher}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := LoadProcesses(home); len(got) != 0 {
		t.Fatalf("following %+v after it was stopped", got)
	}
	if err := FollowProcess(home, launcher); !errors.Is(err, ErrStopped) {
		t.Fatalf("FollowProcess = %v, want ErrStopped", err)
	}
	// A later process given the same PID is another process.
	if err := FollowProcess(home, SharedProcess{PID: 900, Started: started.Add(time.Hour), Added: time.Now().UTC()}); err != nil {
		t.Fatalf("FollowProcess of a new process with that PID = %v", err)
	}

	// Once it has ended, the record of it goes.
	env := followEnv(agents.Process{PID: 900, PPID: 1, Start: started.Add(time.Hour)})
	if err := Follow(ctx, env, nil, agents.Index{}, home, time.Now()); err != nil {
		t.Fatal(err)
	}
	f, err := loadAddedFile(home)
	if err != nil || len(f.Stopped) != 0 {
		t.Fatalf("stopped = %+v (%v) after the process ended", f.Stopped, err)
	}
}
