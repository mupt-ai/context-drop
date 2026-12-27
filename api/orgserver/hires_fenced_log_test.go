package orgserver

import (
	"context"
	"errors"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/corehost"
)

// Reproduce the critical interleaving: the old request passes an initial
// credential/presence check, but is delayed before the fenced transaction.
// The successor takes ownership before the old request attempts to append.
func TestFencedLogRejectsOldLeaseAfterTakeover(t *testing.T) {
	o := newOrg(t)
	s := o.server.store
	ctx := context.Background()
	var initial map[string]any
	if err := s.UpdateExtension(ctx, "agents", "acme", &initial, func() error { initial = map[string]any{"active": "first"}; return nil }); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Claim("acme", "agent-team", o.server.ID, "old"); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	credential := func(lease string) string {
		t.Helper()
		sealed, err := s.Seal("acme\nagent-team\n" + lease)
		if err != nil {
			t.Fatal(err)
		}
		return hostedPrefix + sealed
	}
	old, next := credential("old"), credential("new")
	if _, ok := o.server.hostedCaller(old); !ok {
		t.Fatal("old lease was not initially authorized")
	}
	begun, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	appendAs := func(cred, id string) error {
		var state map[string]any
		return (host{s: o.server}).FencedLog(ctx, "agents", "acme", "agent-team", cred, &state,
			func(corehost.CheckMembership) (string, error) { return "synthetic-scoped-log", nil },
			func(log corehost.LockedLog) error { return log.Append(extensionapi.Entry{Seq: 1, ID: id, Data: "{}"}) })
	}
	go func() { close(begun); <-release; done <- appendAs(old, "loser") }()
	<-begun
	if ok, err := s.Take("acme", "agent-team", o.server.ID, "new", "old"); err != nil || !ok {
		close(release)
		t.Fatalf("takeover: %v %v", ok, err)
	}
	close(release)
	select {
	case err := <-done:
		if !errors.Is(err, corehost.ErrHeld) {
			t.Fatalf("old writer after takeover: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("old writer did not return")
	}
	if err := appendAs(next, "winner"); err != nil {
		t.Fatalf("successor append: %v", err)
	}
	entries, err := s.LogEntries("synthetic-scoped-log", "acme", 0)
	if err != nil || len(entries) != 1 || entries[0].ID != "winner" {
		t.Fatalf("journal after takeover: %+v %v", entries, err)
	}
}
