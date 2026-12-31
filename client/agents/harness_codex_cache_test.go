package agents

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// A rollout is read again once it changes, and only then.
func TestACodexRolloutIsReadAgainWhenItChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout-2026-12-06T10-00-00-0000.jsonl")
	write := func(lines string, mod time.Time) {
		t.Helper()
		if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	meta := `{"type":"session_meta","payload":{"cwd":"/work","timestamp":"2026-12-06T10:00:00Z"}}` + "\n"
	ask := `{"type":"response_item","timestamp":"2026-12-06T10:00:01Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}}` + "\n"
	started := `{"type":"event_msg","payload":{"type":"task_started"}}` + "\n"
	done := `{"type":"event_msg","payload":{"type":"task_complete"}}` + "\n"
	t0 := time.Date(2026, 12, 6, 10, 0, 1, 0, time.UTC)

	write(meta+ask+started, t0)
	payload, status, updated, asked := codexReadRollout(path)
	if str(payload, "cwd") != "/work" || status != agentapi.StatusWorking || !updated.Equal(t0) || asked.IsZero() {
		t.Fatalf("first read: %v %q %v %v", payload, status, updated, asked)
	}
	// Changed under the same size and time, it is not read again: what was read before is kept.
	write(meta+ask+done[:len(started)], t0)
	if _, status, _, _ := codexReadRollout(path); status != agentapi.StatusWorking {
		t.Fatalf("read again though its size and time did not change: %q", status)
	}
	// Written to, it is.
	write(meta+ask+started+done, t0.Add(time.Second))
	if _, status, updated, _ := codexReadRollout(path); status != agentapi.StatusIdle || !updated.Equal(t0.Add(time.Second)) {
		t.Fatalf("after the turn ended: %q %v", status, updated)
	}
}
