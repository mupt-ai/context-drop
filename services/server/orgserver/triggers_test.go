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
	m.Triggers = []sdk.TriggerSpec{{Name: "error", Label: "Error", Fields: []sdk.TriggerField{{Name: "branch", Label: "Branch"}}}}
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
	scopes := func() int {
		s, err := h.TriggerScopes(ctx, "lab", "error")
		if err != nil {
			t.Fatal(err)
		}
		return len(s)
	}
	if scopes() != 0 {
		t.Fatal("default subscription")
	}
	edit := func(b *browser, on bool, code int) {
		labCall(t, b, "PUT", "agents/ops?agent="+ops, hireapi.Settings{TriggerChanges: map[string]bool{"alerts/error": on}}, nil, code)
	}
	edit(l.bob, true, 403)
	edit(l.ada, true, 200)
	_, other := h.TriggerScopes(ctx, "other", "error")
	_, unknown := h.TriggerScopes(ctx, "lab", "unknown")
	if scopes() != 1 || other == nil || unknown == nil {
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
	waitFor(t, "first turn complete", func() bool { return hireOf(t, l.ada, "ops").Waiting == 0 })
	if err := h.PublishTrigger(ctx, "lab", "error", "project", "evt2", "second fault"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "second wake", func() bool { return len(w.Given()) == 2 })
	if turn.Scope == "" || turn.Scope != w.Given()[1].Scope {
		t.Fatal("lost extension conversation")
	}
	rules := hireapi.Settings{TriggerRules: map[string][]hireapi.TriggerRule{"alerts/error": {{"branch": "main"}, {"branch": "stable"}}}}
	labCall(t, l.bob, "PUT", "agents/ops?agent="+ops, rules, nil, 403)
	labCall(t, l.ada, "PUT", "agents/ops?agent="+ops, rules, nil, 200)
	if len(hireOf(t, l.ada, "ops").TriggerRules["alerts/error"]) != 2 {
		t.Fatal("rules did not persist")
	}
	for _, branch := range []string{"", "other", "stable"} {
		delivery := ctx
		if branch != "" {
			delivery = sdk.WithTriggerFacts(ctx, sdk.TriggerFacts{Values: map[string][]string{"branch": {branch}}})
		}
		if err := h.PublishTrigger(delivery, "lab", "error", "project", "evt3", "branch "+branch); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "filtered turn", func() bool { return len(w.Given()) == 3 })
	if !strings.Contains(w.Given()[2].Text, "branch stable") {
		t.Fatal("unmatched branch reached inbox")
	}
	edit(l.ada, false, 200)
	if scopes() != 0 || len(w.Given()) != 3 {
		t.Fatal("unsubscribe or dedup failed")
	}
}
