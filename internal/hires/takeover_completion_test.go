package hires

import (
	"context"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/corehost"
)

// completionGate places the takeover immediately before the losing runner's
// state transaction observes the row. It has no worker or provider access.
type completionGate struct {
	corehost.CoreHost
	entered chan struct{}
	release chan struct{}
	agent   hire
}

func (h *completionGate) Log() *slog.Logger { return slog.Default() }
func (h *completionGate) Update(_ context.Context, _, _ string, v any, f func() error) error {
	close(h.entered)
	<-h.release
	v.(*orgState).Agents = map[string]*hire{"team": &h.agent}
	return f()
}

// UpdateAsHost models the atomic hosting check in the new host API. Calling
// ordinary Update instead bypasses this fence, so the assertion still fails.
func (h *completionGate) UpdateAsHost(_ context.Context, _, _, _, credential string, v any, f func() error) error {
	close(h.entered)
	<-h.release
	if hostOf(credential) != h.agent.Host {
		return corehost.ErrHeld
	}
	v.(*orgState).Agents = map[string]*hire{"team": &h.agent}
	return f()
}

func TestOldOwnerCannotFinishAfterTakeover(t *testing.T) {
	j := job{ID: "first", Tries: 1}
	h := &completionGate{entered: make(chan struct{}), release: make(chan struct{}), agent: hire{
		Name: "team", Session: "same-session", Host: hostOf("old-lease"), Turn: j.ID,
		Unsettled: j.ID, Pending: []job{j, {ID: "offered", Steer: j.ID}, {ID: "next"}},
	}}
	r := &runner{e: &Ext{host: h}, org: "test", name: "team", session: "same-session", token: "old-lease"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); r.finish(ctx, j, "old outcome", nil, true, "offered") }()
	select {
	case <-h.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("completion did not reach transaction")
	}
	// The successor owns the same hire and is recovering the same input. Its
	// lease is different even though the hire session and turn ID are unchanged.
	h.agent.Host = hostOf("new-lease")
	before := h.agent
	before.Pending = append([]job(nil), h.agent.Pending...)
	cancel() // loss of hosting cancels the old runner while its write is in flight
	close(h.release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("stale completion did not return")
	}
	if !reflect.DeepEqual(h.agent, before) {
		t.Fatalf("stale owner modified successor state: before=%+v after=%+v", before, h.agent)
	}
}
