package pool

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A send target goes to a person only when it can be nobody else: never an agent's ID, a session's, or a place an
// extension knows.
func TestOnlyWhatNamesNoAgentOrPlaceMayBeAPerson(t *testing.T) {
	for target, want := range map[string]bool{
		"Avyay": true, "Ada Lovelace": true, "ada@example.com": true,
		"cc-1a2b3c4d": false, "laptop/cc-1a2b3c4d": false, "devbox/cc-12": false, "agent-ops": false, "#deploys": false, "@alex": false, "slack:C0123/1.2": false, "": false,
	} {
		if got := MayBePerson(target); got != want {
			t.Errorf("MayBePerson(%q) = %v, want %v", target, got, want)
		}
	}
}

// A server from before people answers a send to a person's ID as a place no extension knows; the client says the
// server is too old instead. A place no extension knows is still told as the server says it.
func TestASendToAPersonOnAnOldServerSaysItIsTooOld(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in SendRequest
		_ = json.NewDecoder(r.Body).Decode(&in)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":"unsupported","message":"no extension on this server sends to \"` + in.To + `\""}}`))
	}))
	t.Cleanup(srv.Close)
	c := Client{Membership: Membership{Org: "lab", Server: srv.URL}}
	_, err := c.Send(context.Background(), SendRequest{To: "u_1a2b3c", Text: "hi"})
	var perr *Error
	if !errors.As(err, &perr) || perr.Code != "unsupported" || !strings.Contains(perr.Message, "too old") {
		t.Fatalf("send to u_1a2b3c = %v", err)
	}
	_, err = c.Send(context.Background(), SendRequest{To: "#deploys", Text: "hi"})
	if !errors.As(err, &perr) || strings.Contains(perr.Message, "too old") {
		t.Fatalf("send to #deploys = %v", err)
	}
}
