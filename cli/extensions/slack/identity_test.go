package slack

import (
	"context"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/extensionapi"
)

type profileHost struct {
	extensionapi.Host
	current Bot
}

func (*profileHost) AgentIdentity(org, agent string) (extensionapi.AgentIdentity, error) {
	return extensionapi.AgentIdentity{Name: "dispatch"}, nil
}
func (h *profileHost) Get(name, org string, v any) (bool, error) {
	v.(*state).Bots = []Bot{h.current}
	return true, nil
}

func (h *profileHost) Update(ctx context.Context, name, org string, v any, fn func() error) error {
	v.(*state).Bots = []Bot{h.current}
	return fn()
}

func TestLegacyBotLookupAndConcurrentReconciliation(t *testing.T) {
	old := Bot{AppID: "A1", Agent: "agent-ops/pi-00000001", Name: "legacy"}
	h := &profileHost{current: old}
	e := &Ext{host: h}
	names, err := e.availableName("lab", "", "legacy")
	if err != nil {
		t.Fatal(err)
	}
	if names.check([]Bot{old}, "", "legacy") != nil || names.check([]Bot{old}, "", "dispatch") == nil {
		t.Fatal("transaction disagrees with live names")
	}
	if names.check([]Bot{{AppID: "A1", Name: "legacy"}}, "", "legacy") == nil {
		t.Fatal("rebound bot incorrectly matched stale snapshot")
	}
	bots := []Bot{old}
	if b, err := e.findBot("lab", bots, "dispatch"); err != nil || b.AppID != "A1" {
		t.Fatal(b, err)
	}
	if _, err := e.findBot("lab", bots, "legacy"); err == nil {
		t.Fatal("retired bot name still selectable")
	}
	bots = append(bots, Bot{AppID: "A2", Agent: old.Agent, Name: "A1"})
	if _, err := e.findBot("lab", bots, "dispatch"); err == nil {
		t.Fatal("ambiguous name selected a bot")
	}
	if b, err := e.findBot("lab", bots, "A2"); err != nil || b.AppID != "A2" {
		t.Fatal(b, err)
	}
	// Another worker has finished between reading old and acquiring the lease.
	h.current.Name = "dispatch"
	h.current.SyncedName = "dispatch"
	h.current.SyncedIcon = "initials:dispatch"
	if err := e.syncBot(context.Background(), "lab", old); err != nil {
		t.Fatal(err)
	}
}

func TestNameRejection(t *testing.T) {
	for _, reason := range []string{"name_taken", "reserved_name"} {
		warning := nameWarning(&Error{Method: "apps.manifest.update", Code: "invalid_manifest", Detail: reason + " private"})
		if !strings.Contains(warning, "Choose another") || strings.Contains(warning, "private") {
			t.Fatal(warning)
		}
	}
}
