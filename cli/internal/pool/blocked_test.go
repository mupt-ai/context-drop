package pool

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
)

const wantBlockedNotice = "Codex agent mini/cx-12345678 is blocked waiting for approval or user input."

type alertProvider struct {
	scanProvider
	messages []string
}

func (p *alertProvider) Send(_ context.Context, _ *agents.Env, s agents.Session, text string, _ agents.SendOptions) error {
	p.messages = append(p.messages, s.ID+" "+text)
	return nil
}

func blockedScan(t *testing.T, starter string) (*scan, *alertProvider) {
	home := t.TempDir()
	env := &agents.Env{
		Getenv: func(string) string { return home },
		Processes: func(context.Context) (map[int]agents.Process, error) {
			return map[int]agents.Process{10: {PID: 10}}, nil
		},
	}
	record := fmt.Sprintf(`[{"session":"cx-12345678","agent":"codex","pid":10,"pane":"b","started_by":%q}]`, starter)
	if err := os.WriteFile(filepath.Join(home, "launched.json"), []byte(record), 0600); err != nil {
		t.Fatal(err)
	}
	p := &alertProvider{}
	return &scan{env: env, providers: []agents.Provider{p}, idx: agents.Index{Sessions: []agents.Session{
		{ID: "cx-12345678", Agent: agents.Codex, PID: 10, Status: agents.StatusBlocked},
		{ID: "pi-87654321", Agent: agents.Pi, Status: agents.StatusWorking},
	}}}, p
}

func TestBlockedStarterAlert(t *testing.T) {
	s, p := blockedScan(t, "pi-87654321")
	var previous *scan
	check := func(status string, want int) {
		t.Helper()
		s.idx.Sessions[0].Status = status
		current := *s
		current.trackWaits(previous)
		previous = &current
		current.notifyBlocked(t.Context(), Client{Membership: Membership{Machine: "mini"}}, slog.Default())
		if len(p.messages) != want {
			t.Fatalf("%s: messages %v", status, p.messages)
		}
	}
	check(agents.StatusWorking, 0)
	check(agents.StatusBlocked, 1)
	if !strings.HasPrefix(p.messages[0], "pi-87654321 ") || !strings.HasSuffix(p.messages[0], wantBlockedNotice) {
		t.Fatal(p.messages)
	}
	check(agents.StatusBlocked, 1)
	check(agents.StatusWorking, 1)
	s.idx.Sessions[1].Status = agents.StatusBlocked
	check(agents.StatusBlocked, 1)
	s.idx.Sessions[1].Status = agents.StatusIdle
	s.began = s.began.Add(time.Minute)
	check(agents.StatusBlocked, 2)
	check(agents.StatusIdle, 2)
	s.idx.Sessions[0].PID = 11
	check(agents.StatusBlocked, 2)
}

func TestBlockedRemoteStarterAlert(t *testing.T) {
	const target = "laptop/cc-87654321"
	s, p := blockedScan(t, target)
	requests := make(chan SendRequest, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req SendRequest
		if r.URL.Path != "/v1/org/send" || json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		requests <- req
		fmt.Fprintf(w, `{"results":[{"delivered":%t}]}`, len(requests) > 1)
	}))
	defer server.Close()
	var previous *scan
	for _, elapsed := range []time.Duration{0, time.Second, time.Minute, time.Minute} {
		s.began = s.began.Add(elapsed)
		current := *s
		current.trackWaits(previous)
		previous = &current
		current.notifyBlocked(t.Context(), Client{Membership: Membership{Machine: "mini", Org: "org", Server: server.URL}}, slog.Default())
	}
	if len(requests) != 2 || len(p.messages) != 0 {
		t.Fatalf("remote %d, local %v", len(requests), p.messages)
	}
	if req := <-requests; req.Target != (Selector{ID: target}) || req.Agent != "cx-12345678" || req.Text != wantBlockedNotice {
		t.Fatal(req)
	}
}

// The watcher is still sending the first alert when a clearance and then
// another approval arrive. It only gets to see the last of those two scans.
func TestBlockedAgainDuringDelivery(t *testing.T) {
	first, p := blockedScan(t, "pi-87654321")
	first.trackWaits(nil)
	clear := &scan{idx: agents.Index{Sessions: []agents.Session{{ID: "cx-12345678", Agent: agents.Codex, Status: agents.StatusWorking}}}}
	clear.trackWaits(first)
	next := *first
	next.trackWaits(clear)
	for _, s := range []*scan{first, &next} {
		s.notifyBlocked(t.Context(), Client{Membership: Membership{Machine: "mini"}}, slog.Default())
	}
	if len(p.messages) != 2 {
		t.Fatal(p.messages)
	}
}
