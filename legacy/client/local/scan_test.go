package local

import (
	"os"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/agents"
)

// The daemon's scan keeps only server-held sessions, and is read only while it is recent and read
// that harness.
func TestAScanIsReadWhileRecent(t *testing.T) {
	home := t.TempDir()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	idx := agents.Index{Sessions: []agents.Session{
		{ID: "cx-1", Agent: agentapi.Codex},
		{ID: "oc-1", Agent: agentapi.OpenCode},
		{ID: "cc-1", Agent: agentapi.Claude},
	}}
	if _, ok := LoadScan(home, agentapi.Codex, 6*time.Second, now); ok {
		t.Fatal("read a scan that was never written")
	}
	if err := saveScan(home, idx, []string{agentapi.OpenCode}, now); err != nil {
		t.Fatal(err)
	}
	got, ok := LoadScan(home, agentapi.Codex, 6*time.Second, now.Add(5*time.Second))
	if !ok || len(got.Sessions) != 1 || got.Sessions[0].ID != "cx-1" {
		t.Fatalf("codex: %+v, %v", got, ok)
	}
	if got, ok := LoadScan(home, agentapi.Claude, 6*time.Second, now); !ok || len(got.Sessions) != 0 {
		t.Fatalf("claude sessions kept in the scan: %+v, %v", got, ok)
	}
	if _, ok := LoadScan(home, agentapi.OpenCode, 6*time.Second, now); ok {
		t.Fatal("read OpenCode from a scan that could not read it")
	}
	if _, ok := LoadScan(home, agentapi.Codex, 6*time.Second, now.Add(7*time.Second)); ok {
		t.Fatal("read a scan older than maxAge")
	}
	// A scan that began earlier and finished later does not replace the newer one.
	if err := saveScan(home, agents.Index{}, nil, now.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if got, ok := LoadScan(home, agentapi.Codex, 6*time.Second, now); !ok || len(got.Sessions) != 1 {
		t.Fatalf("an older scan replaced the newer: %+v, %v", got, ok)
	}
}

// The daemon writes its scan only while a command that started a server-held agent is followed, and
// removes it otherwise.
func TestAScanIsPublishedOnlyForAServerHeldLauncher(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	idx := agents.Index{Sessions: []agents.Session{{ID: "cx-1", Agent: agentapi.Codex}}}
	for _, tc := range []struct {
		name     string
		launcher string // the harness a followed launcher started; "" for none
		want     bool
	}{
		{"no launcher", "", false},
		{"claude launcher", agentapi.Claude, false},
		{"codex launcher", agentapi.Codex, true},
		{"opencode launcher", agentapi.OpenCode, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			if tc.launcher != "" {
				if err := FollowProcess(home, SharedProcess{PID: 4242, Started: now, Added: now, Agent: tc.launcher}); err != nil {
					t.Fatal(err)
				}
			}
			// A scan left from when a launcher was followed.
			if err := saveScan(home, agents.Index{}, nil, now.Add(-time.Second)); err != nil {
				t.Fatal(err)
			}
			if err := publishScan(home, idx, now); err != nil {
				t.Fatal(err)
			}
			got, ok := LoadScan(home, agentapi.Codex, 6*time.Second, now)
			if ok != tc.want {
				t.Fatalf("scan readable = %v, want %v", ok, tc.want)
			}
			if tc.want && (len(got.Sessions) != 1 || got.Sessions[0].ID != "cx-1") {
				t.Fatalf("sessions: %+v", got.Sessions)
			}
			if _, err := os.Stat(ScanPath(home)); !tc.want && !os.IsNotExist(err) {
				t.Fatalf("scan.json left behind: %v", err)
			}
		})
	}
}
