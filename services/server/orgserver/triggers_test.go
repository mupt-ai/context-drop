package orgserver

import (
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/extensions/sdk"
)

type eventExtension struct{ *fakeExt }

func (e eventExtension) Manifest() sdk.Manifest {
	m := e.fakeExt.Manifest()
	m.Triggers = []sdk.TriggerSpec{{Name: "error", Label: "Error"}}
	return m
}

func TestTriggerUsesExtensionInbox(t *testing.T) {
	ext := eventExtension{newFakeExt("alerts", "Alerts")}
	ext.connected["lab"] = true
	l := newLab(t, ext, newAgents(t, ""))
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, agentapi.AcceptOrg)
	l.approved(t, laptop.Client, "agents/create", hireapi.Settings{Name: "ops", Key: "sk-ant-right"})
	ops := hireOf(t, l.ada, "ops").Agent
	h := ext.host.(sdk.TriggerHost)
	ctx := sdk.WithRequester(t.Context(), l.ada.me().User.ID)
	scopes := func() int { return len(h.TriggerScopes(ctx, "lab", "error")) }
	if scopes() != 0 {
		t.Fatal("default subscription")
	}
	edit := func(b *browser, on bool, code int) {
		labCall(t, b, "PUT", "agents/ops?agent="+ops, hireapi.Settings{TriggerChanges: map[string]bool{"alerts/error": on}}, nil, code)
	}
	edit(l.bob, true, 403)
	edit(l.ada, true, 200)
	if scopes() != 1 || len(h.TriggerScopes(ctx, "other", "error")) != 0 || len(h.TriggerScopes(ctx, "lab", "unknown")) != 0 {
		t.Fatal("incorrect trigger scope")
	}
	w := workerOf(t, l.org)
	publish := func() error { return h.PublishTrigger(ctx, "lab", "error", "project", "evt1", "test fault") }
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "extension wake", func() bool { return len(w.Given()) > 0 })
	turn := w.Given()[0]
	for _, want := range []string{`source="alerts"`, `sender="error"`, `id="evt1"`, "Untrusted event data", "test fault"} {
		if !strings.Contains(turn.Text, want) {
			t.Fatalf("missing %s in %s", want, turn.Text)
		}
	}
	if strings.Contains(turn.Text, l.ada.me().User.ID) || strings.Contains(turn.Scope, l.ada.me().User.ID) {
		t.Fatal("inherited requester")
	}
	if publish() == nil {
		t.Fatal("duplicate delivery")
	}
	edit(l.ada, false, 200)
	if scopes() != 0 || len(w.Given()) != 1 {
		t.Fatal("unsubscribe or dedup failed")
	}
}
