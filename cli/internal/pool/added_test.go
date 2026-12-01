package pool

import (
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
	if err := SaveAdded(home, list, live, now); err != nil {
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
