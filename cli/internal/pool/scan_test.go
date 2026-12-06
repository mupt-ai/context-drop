package pool

import (
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
)

// The daemon's scan keeps only server-held sessions, and is read only while it is recent and read
// that harness.
func TestAScanIsReadWhileRecent(t *testing.T) {
	home := t.TempDir()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	idx := agents.Index{Sessions: []agents.Session{
		{ID: "cx-1", Agent: agents.Codex},
		{ID: "oc-1", Agent: agents.OpenCode},
		{ID: "cc-1", Agent: agents.Claude},
	}}
	if _, ok := LoadScan(home, agents.Codex, 6*time.Second, now); ok {
		t.Fatal("read a scan that was never written")
	}
	if err := saveScan(home, idx, []string{agents.OpenCode}, now); err != nil {
		t.Fatal(err)
	}
	got, ok := LoadScan(home, agents.Codex, 6*time.Second, now.Add(5*time.Second))
	if !ok || len(got.Sessions) != 1 || got.Sessions[0].ID != "cx-1" {
		t.Fatalf("codex: %+v, %v", got, ok)
	}
	if got, ok := LoadScan(home, agents.Claude, 6*time.Second, now); !ok || len(got.Sessions) != 0 {
		t.Fatalf("claude sessions kept in the scan: %+v, %v", got, ok)
	}
	if _, ok := LoadScan(home, agents.OpenCode, 6*time.Second, now); ok {
		t.Fatal("read OpenCode from a scan that could not read it")
	}
	if _, ok := LoadScan(home, agents.Codex, 6*time.Second, now.Add(7*time.Second)); ok {
		t.Fatal("read a scan older than maxAge")
	}
}
