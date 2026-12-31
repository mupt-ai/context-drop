package local

import (
	"slices"
	"testing"
	"time"
)

// An added session that ended stays in the file for a month, so resuming it finds it still shared;
// one that is live stays however long ago it was added.
func TestAddedAgentsAreForgottenAMonthAfterTheyEnd(t *testing.T) {
	home := t.TempDir()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	days := func(n int) time.Time { return now.Add(-time.Duration(n) * 24 * time.Hour) }
	list := []AddedAgent{
		{ID: "cc-0000000a", Added: days(90)}, // live
		{ID: "cc-0000000b", Added: days(2)},  // ended this week
		{ID: "cc-0000000c", Added: days(90)}, // ended long ago
	}
	live := func(id string) bool { return id == "cc-0000000a" }
	if err := SaveShared(home, live, now, SharedChange{Add: list}); err != nil {
		t.Fatal(err)
	}
	got := AddedIDs(home)()
	if len(got) != 2 || got[0] != "cc-0000000a" || got[1] != "cc-0000000b" {
		t.Fatalf("kept %v", got)
	}
	// A machine nobody added anything on shares nothing, and that is not an error.
	if list, err := LoadAdded(t.TempDir()); err != nil || len(list) != 0 {
		t.Fatalf("with no file: %v, %v", list, err)
	}
}

// Shared folders live beside the added agents: setting them keeps when each was first shared, leaves the
// agents alone, and a write of the agents leaves them alone.
func TestSharedFoldersAreKeptBesideTheAddedAgents(t *testing.T) {
	home := t.TempDir()
	day := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	live := func(string) bool { return true }
	if err := SaveShared(home, live, day, SharedChange{Add: []AddedAgent{{ID: "cc-00000001", Added: day}}}); err != nil {
		t.Fatal(err)
	}
	if err := SetFolders(home, []string{"/work/app/", "/work/app", "/srv/notes"}, day); err != nil {
		t.Fatal(err)
	}
	later := day.Add(time.Hour)
	if err := SetFolders(home, []string{"/srv/notes", "/work/site"}, later); err != nil {
		t.Fatal(err)
	}
	// The agents are written again, by a command that knows nothing of folders.
	if err := SaveShared(home, live, later, SharedChange{Add: []AddedAgent{{ID: "cc-00000002", Added: later}}}); err != nil {
		t.Fatal(err)
	}
	folders, err := LoadFolders(home)
	want := []AddedFolder{{Path: "/srv/notes", Added: day}, {Path: "/work/site", Added: later}}
	if err != nil || !slices.Equal(folders, want) {
		t.Fatalf("folders = %+v, %v; want %+v", folders, err, want)
	}
	if added, _ := LoadAdded(home); len(added) != 2 || added[0].ID != "cc-00000001" || added[1].ID != "cc-00000002" {
		t.Fatalf("added agents = %+v", added)
	}
	// A command that changes the agents and the folders does it in one write.
	none := []string{}
	if err := SaveShared(home, live, later, SharedChange{Folders: &none}); err != nil {
		t.Fatal(err)
	}
	if folders, _ := LoadFolders(home); len(folders) != 0 {
		t.Fatalf("folders after clearing = %+v", folders)
	}
}

// Whether a hire may give the agents it starts arguments is kept per agent beside its
// folders, which saying so leaves alone, and read again at every start.
func TestAnAgentsLetToGiveArgumentsIsKeptBesideItsFolders(t *testing.T) {
	home := t.TempDir()
	if err := SetStartFolders(home, "agent-ops", []string{"/work"}); err != nil {
		t.Fatal(err)
	}
	may := StartArgs(home)
	if may("agent-ops") {
		t.Fatal("an agent may give arguments before its owner said so")
	}
	if err := SetStartArgs(home, "agent-ops", true); err != nil {
		t.Fatal(err)
	}
	if !may("agent-ops") || may("agent-sam") || !slices.Equal(StartFolders(home)("agent-ops"), []string{"/work"}) {
		t.Fatalf("ops may: %v, sam may: %v, ops's folders: %v", may("agent-ops"), may("agent-sam"), StartFolders(home)("agent-ops"))
	}
	if err := SetStartArgs(home, "agent-ops", false); err != nil {
		t.Fatal(err)
	}
	if may("agent-ops") {
		t.Fatal("taken back, it still may")
	}
}
