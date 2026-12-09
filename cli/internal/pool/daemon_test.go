package pool

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// runDaemon runs a daemon against a server that answers each connection with handle, given how many
// came before it, and returns what Run returned once it stops.
func runDaemon(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, tries int)) <-chan error {
	t.Helper()
	var tries atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handle(w, r, int(tries.Add(1))-1)
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	done, stopped := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(stopped)
		done <- Daemon{Membership: Membership{Server: srv.URL, Org: "lab", Machine: "laptop", Credential: "cdm_x"}, Local: &machineStub{}}.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	return done
}

func TestADaemonWhoseCredentialIsRefusedKeepsTrying(t *testing.T) {
	connected := make(chan struct{})
	done := runDaemon(t, func(w http.ResponseWriter, r *http.Request, tries int) {
		// A server that cannot reach its store for a moment refuses a credential it would take.
		if tries == 0 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		close(connected)
		conn.CloseRead(r.Context())
		<-r.Context().Done()
	})
	select {
	case <-connected:
	case err := <-done:
		t.Fatalf("the daemon stopped after one refusal: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the daemon did not connect again after a refusal")
	}
}

func TestADaemonTheServerRemovedStops(t *testing.T) {
	done := runDaemon(t, func(w http.ResponseWriter, r *http.Request, _ int) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		conn.Close(CloseRemoved, "Ada Lovelace removed it")
	})
	select {
	case err := <-done:
		var removed *RemovedError
		if !errors.As(err, &removed) || !errors.Is(err, ErrRevoked) || removed.Reason != "Ada Lovelace removed it" {
			t.Fatalf("the daemon stopped with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the daemon kept running after the server removed its machine")
	}
}
