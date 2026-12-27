package orgserver

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
)

// Each console sender's verified identity and current membership epoch select
// their own scope. Reading one must not aggregate other senders' journals.
func TestScopedTranscriptOnlyShowsCurrentMemberEpoch(t *testing.T) {
	ext := newAgents(t, "")
	w := fakeWorkerOf(t, ext)
	l := newLab(t, ext)
	if code := l.ada.call("POST", "agents?org=lab", true, hires.Settings{Name: "team", People: hires.PeopleOrg, Key: "sk-ant-right"}, nil); code != http.StatusCreated {
		t.Fatal(code)
	}
	changeAgentsState(t, l, func(st map[string]any) {
		agent := st["agents"].(map[string]any)["team"].(map[string]any)
		agent["permissions"].(map[string]any)["private_history"] = false
	})
	send := func(b *browser, text string, wantTurns int) {
		t.Helper()
		if code := b.call("POST", "agents/team/messages?org=lab", true, map[string]string{"text": text}, nil); code != http.StatusAccepted {
			t.Fatal(code)
		}
		waitFor(t, "synthetic turn completed", func() bool { return len(w.given()) >= wantTurns && consoleAgents(t, l.ada)["team"].Waiting == 0 })
	}
	read := func(b *browser) string {
		t.Helper()
		var result pool.ReadResult
		if code := b.call("POST", "read?org=lab", true, map[string]string{"id": hires.Machine("team")}, &result); code != http.StatusOK {
			t.Fatalf("read: HTTP %d", code)
		}
		raw, err := json.Marshal(result.Entries)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	send(l.ada, "alpha private", 1)
	send(l.bob, "beta private", 2)
	a, b := read(l.ada), read(l.bob)
	if !strings.Contains(a, "alpha private") || strings.Contains(a, "beta private") {
		t.Fatalf("Ada transcript: %s", a)
	}
	if !strings.Contains(b, "beta private") || strings.Contains(b, "alpha private") {
		t.Fatalf("Bob transcript: %s", b)
	}
	// The same user ID after a membership epoch change cannot read its old scope.
	if _, err := l.server.store.db.Exec(`UPDATE org_members SET added_at=? WHERE org='lab' AND user_id IN (SELECT id FROM users WHERE name='Bob')`, "2001-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	after := read(l.bob)
	if strings.Contains(after, "beta private") || strings.Contains(after, "alpha private") {
		t.Fatalf("new epoch saw old transcript: %s", after)
	}
	send(l.bob, "beta new epoch", 3)
	after = read(l.bob)
	if !strings.Contains(after, "beta new epoch") || strings.Contains(after, "beta private") {
		t.Fatalf("new epoch transcript: %s", after)
	}
}
