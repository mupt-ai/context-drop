package local

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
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
		done <- Daemon{Membership: agentapi.Membership{Server: srv.URL, Org: "lab", Machine: "laptop", Credential: "cdm_x"}, Local: &machineStub{}}.Run(ctx)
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
		conn.Close(agentapi.CloseRemoved, "Ada Lovelace removed it")
	})
	select {
	case err := <-done:
		var removed *agentapi.RemovedError
		if !errors.As(err, &removed) || !errors.Is(err, agentapi.ErrRevoked) || removed.Reason != "Ada Lovelace removed it" {
			t.Fatalf("the daemon stopped with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the daemon kept running after the server removed its machine")
	}
}

func TestADaemonCountsTheCallsItIsAnswering(t *testing.T) {
	release := make(chan struct{})
	local := &blockingRead{machineStub: &machineStub{}, release: release}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		ctx := r.Context()
		wsjson.Write(ctx, conn, agentapi.Frame{Type: "call", ID: "1", Name: "read", Input: json.RawMessage(`{"id":"cc-00000001"}`)})
		for {
			var f agentapi.Frame
			if wsjson.Read(ctx, conn, &f) != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	var answering atomic.Int64
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		Daemon{Membership: agentapi.Membership{Server: srv.URL, Org: "lab", Machine: "laptop", Credential: "cdm_x"}, Local: local, Answering: &answering}.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	waitFor(t, func() bool { return answering.Load() == 1 }, "the call to be counted")
	close(release)
	waitFor(t, func() bool { return answering.Load() == 0 }, "the answered call to be uncounted")
}

func TestADaemonLeavesAConnectionThatWentSilent(t *testing.T) {
	const ping = 200 * time.Millisecond
	var tries atomic.Int32
	again := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		try := tries.Add(1)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		if try == 1 {
			// Nothing reads the first connection, so no ping on it is answered, and it stays open.
			select {
			case <-again:
			case <-ctx.Done():
			}
			return
		}
		if try == 2 {
			close(again)
		}
		for {
			var f agentapi.Frame
			if wsjson.Read(r.Context(), conn, &f) != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		Daemon{Membership: agentapi.Membership{Server: srv.URL, Org: "lab", Machine: "laptop", Credential: "cdm_x"}, Local: &machineStub{},
			Heartbeat: time.Hour, PingEvery: ping}.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	select {
	case <-again:
	case <-time.After(5 * time.Second):
		t.Fatal("the daemon stayed on a connection that went silent")
	}
	// Longer than a ping, its answer and the wait before reconnecting take together.
	time.Sleep(2*ping + 1500*time.Millisecond)
	if n := tries.Load(); n != 2 {
		t.Fatalf("the daemon connected %d times, leaving a connection that answers its pings", n)
	}
}

// blockingRead answers a read once release is closed.
type blockingRead struct {
	*machineStub
	release chan struct{}
}

func (b *blockingRead) Read(ctx context.Context, in agentapi.LocalRead) (agentapi.ReadResult, error) {
	<-b.release
	return b.machineStub.Read(ctx, in)
}

func waitFor(t *testing.T, ok func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
