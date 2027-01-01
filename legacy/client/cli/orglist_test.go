package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/legacy/agentapi"
)

func TestListAfterLegacyRetirement(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	id := f.agent(42, "/work/app")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusGone)
		io.WriteString(w, `{"error":"legacy_endpoint_retired"}`)
	}))
	defer server.Close()
	old := membership
	defer func() { membership = old }()
	membership = func() (agentapi.Membership, error) {
		return agentapi.Membership{Server: server.URL, Machine: "laptop", Org: "acme"}, nil
	}
	out, said, err := executeRoot(t, "list", "--json")
	if err != nil || !json.Valid([]byte(out)) || !strings.Contains(out, id) || !strings.Contains(said, "local sessions only") {
		t.Fatalf("local fallback: %v %s %s", err, out, said)
	}
	if _, _, err := executeRoot(t, "list", "--machine", "remote"); err == nil {
		t.Fatal("remote selection silently fell back to local sessions")
	}
}

func TestListInAnOrgShowsEverySessionHereAndSaysWhichTheOrgCannotReach(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	app, taxes := f.agent(42, "/work/app"), f.agent(43, "/home/me/taxes")
	server, token := orgToJoin(t)
	if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}

	// Before the daemon has ever connected, the org knows nothing of this machine; list still shows
	// what runs here.
	out, said, err := executeRoot(t, "list")
	if err != nil || !rowHas(out, "laptop/"+app, "only") || !rowHas(out, "laptop/"+taxes, "only") {
		t.Fatalf("list with no daemon: %v\n%s", err, out)
	}
	if !strings.Contains(said, "2 on this machine are here only") {
		t.Errorf("list did not say what `here only` means:\n%s", said)
	}

	runDaemon(t)
	org := joinTeammate(t, server, token)
	if _, _, err := executeRoot(t, "share", app); err != nil {
		t.Fatal(err)
	}
	org.lists("laptop", "laptop/"+app)

	// One is on the network now, and each is listed once.
	out, _, err = executeRoot(t, "list")
	if err != nil || !rowHas(out, "laptop/"+app, "org") || !rowHas(out, "laptop/"+taxes, "only") || strings.Count(out, app) != 1 || strings.Count(out, taxes) != 1 {
		t.Fatalf("list: %v\n%s", err, out)
	}
	var listed []struct {
		ID       string
		HereOnly bool `json:"here_only"`
	}
	out, _, _ = executeRoot(t, "list", "--json", "--cwd", "/home/me")
	if err := json.Unmarshal([]byte(out), &listed); err != nil || len(listed) != 1 || listed[0].ID != "laptop/"+taxes || !listed[0].HereOnly {
		t.Fatalf("list --json --cwd /home/me: %v\n%s", err, out)
	}
	// Another machine's agents are only what the org has.
	if out, _, err := executeRoot(t, "list", "--machine", "devbox"); err != nil || strings.Contains(out, "laptop/") {
		t.Fatalf("list --machine devbox: %v\n%s", err, out)
	}

	// An agent's tools reach the session the org cannot, by the org's ID for it or the bare one.
	m, _ := membership()
	f.inside(42)
	srv := &mcpServer{client: agentapi.Client{Membership: m}, out: io.Discard}
	got, err := srv.call(context.Background(), "members", nil)
	if err != nil || !strings.Contains(got, "laptop/"+taxes) || !strings.Contains(got, `"here_only": true`) {
		t.Fatalf("the members tool: %v\n%s", err, got)
	}
	for _, id := range []string{"laptop/" + taxes, taxes} {
		before := strings.Count(f.commands(), "tmux send-keys -t %43")
		if got, err := srv.call(context.Background(), "send", json.RawMessage(`{"id":"`+id+`","text":"are you done?"}`)); err != nil || !strings.Contains(got, `"delivered": true`) {
			t.Fatalf("the send tool to %s: %v\n%s", id, err, got)
		}
		if strings.Count(f.commands(), "tmux send-keys -t %43") == before {
			t.Errorf("the message to %s never reached its pane; ran:\n%s", id, f.commands())
		}
	}
	if org.reaches("laptop/" + taxes) {
		t.Error("the org reaches a session nobody shared")
	}
}
