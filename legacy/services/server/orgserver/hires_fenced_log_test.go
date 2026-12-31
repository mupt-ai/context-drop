package orgserver

import (
	"context"
	"errors"
	"testing"

	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/services/server/corehost"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

// A request that passed the credential check under the old lease must not append
// once a successor has taken the hire, though that credential is still known.
func TestFencedLogRejectsOldLeaseAfterTakeover(t *testing.T) {
	o := newOrg(t)
	s := o.server.store
	ctx := context.Background()
	state := map[string]any{}
	requiretest.NoError(t, s.UpdateExtension(ctx, "agents", "acme", &state, func() error { state = map[string]any{"active": "first"}; return nil }))
	if ok, err := s.Claim("acme", "agent-team", o.server.ID, "old"); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	credential := func(lease string) string {
		sealed, err := s.Seal("acme\nagent-team\n" + lease)
		requiretest.NoError(t, err)
		return hostedPrefix + sealed
	}
	appendAs := func(credential, id string) error {
		var state map[string]any
		return (host{s: o.server}).FencedLog(ctx, "agents", "acme", "agent-team", credential, &state,
			func(corehost.Held) (string, error) { return "synthetic-scoped-log", nil },
			func(log corehost.LockedLog) error { return log.Append(sdk.Entry{Seq: 1, ID: id, Data: "{}"}) })
	}
	old := credential("old")
	if _, ok := o.server.hostedCaller(old); !ok {
		t.Fatal("old lease was not initially authorized")
	}
	if ok, err := s.Take("acme", "agent-team", o.server.ID, "new", "old"); err != nil || !ok {
		t.Fatalf("takeover: %v %v", ok, err)
	}
	if err := appendAs(old, "loser"); !errors.Is(err, corehost.ErrHeld) {
		t.Fatalf("old writer after takeover: %v", err)
	}
	requiretest.NoError(t, appendAs(credential("new"), "winner"))
	entries, err := s.LogEntries("synthetic-scoped-log", "acme", 0)
	requiretest.That(t, err == nil && len(entries) == 1 && entries[0].ID == "winner", "journal after takeover: %+v %v", entries, err)
}
