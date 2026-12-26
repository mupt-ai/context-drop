package pool

import (
	"contextdrop.dev/context-drop/internal/agents"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWorktreeRPCNeverFallsBack(t *testing.T) { // Old server knows the base routes and silently ignores unknown fields.
	old := http.NewServeMux()
	for _, path := range []string{"start", "stop"} {
		old.HandleFunc("POST /v1/org/"+path, func(http.ResponseWriter, *http.Request) { t.Error("called legacy endpoint") })
	}
	srv := httptest.NewServer(old)
	defer srv.Close()
	c := Client{Membership: Membership{Org: "org", Server: srv.URL}}
	opts := StartOptions{Worktree: &agents.WorktreeSpec{Detach: "HEAD"}, Launcher: "dari", Args: []string{"--one"}}
	if _, err := c.Start(t.Context(), StartRequest{StartOptions: opts}); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
	if _, err := c.Stop(t.Context(), StopRequest{RemoveWorktree: true}); !errors.Is(err, ErrUnsupported) {
		t.Fatal(err)
	}
	if StartCall("agent-test", opts) != CallStartWorktree || StopCall(true) != CallStopWorktree || StopCall(false) != CallStop {
		t.Fatal("unsafe wire method selection")
	}
}
