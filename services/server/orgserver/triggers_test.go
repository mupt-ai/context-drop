package orgserver

import (
	"strings"
	"testing"

	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/mods/agents/agentapi"
	"contextdrop.dev/context-drop/mods/hires/hireapi"
)

type eventExtension struct{ *fakeExt }

func (e eventExtension) Manifest() sdk.Manifest {
	m := e.fakeExt.Manifest()
	m.Triggers = []sdk.TriggerSpec{
		{Name: "error", Label: "Error", Fields: []sdk.TriggerField{{Name: "branch", Label: "Branch"}, {Name: "work", Label: "Involvement", Kind: "work"}}},
		{Name: "message", Label: "Message", Routed: true, DefaultOn: true},
		{Name: "reaction", Label: "Reaction", Routed: true},
	}
	return m
}

func TestTriggerUsesExtensionInbox(t *testing.T) {
	ext := eventExtension{newFakeExt("alerts", "Alerts")}
	ext.connected["lab"] = true
	l := newLab(t, ext, newAgents(t, ""))
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, agentapi.AcceptOrg)
	l.approved(t, laptop.Client, "agents/create", hireapi.Settings{Name: "ops", Key: "sk-ant-right", E2BKey: "e2b-test-key"})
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
	revision := hireOf(t, l.ada, "ops").TriggerRevision
	if revision == "" {
		t.Fatal("no revision")
	}
	rules := hireapi.Settings{TriggerRevision: revision, TriggerRules: map[string][]hireapi.TriggerRule{"alerts/error": {{"branch": "main"}, {"branch": "stable"}}}}
	labCall(t, l.bob, "PUT", "agents/ops?agent="+ops, rules, nil, 403)
	labCall(t, l.ada, "PUT", "agents/ops?agent="+ops, rules, nil, 200)
	labCall(t, l.ada, "PUT", "agents/ops?agent="+ops, hireapi.Settings{TriggerRevision: revision, TriggerRules: map[string][]hireapi.TriggerRule{"alerts/error": {}}}, nil, 409)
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

// A nil recipient map signals a failed read. Only an empty, non-nil map
// lets an extension discard its previous observations.
type unavailableRecipients struct{ eventExtension }

func (unavailableRecipients) TriggerRecipients(string, string, sdk.ToolSpec, *sdk.TriggerFacts) map[string]sdk.TriggerRecipient {
	return nil
}

func TestTriggerScopesPreservesLookupFailure(t *testing.T) {
	ext := unavailableRecipients{eventExtension{newFakeExt("alerts", "Alerts")}}
	ext.connected["lab"] = true
	newLab(t, ext)
	if _, err := ext.host.(sdk.TriggerHost).TriggerScopes(t.Context(), "lab", "error"); err != errTriggerUnavailable {
		t.Fatalf("failed recipient lookup must not look like zero subscribers: %v", err)
	}
}

func TestTriggerWorkSurvivesRename(t *testing.T) {
	ext := eventExtension{newFakeExt("alerts", "Alerts")}
	ext.connected["lab"] = true
	l := newLab(t, ext, newAgents(t, ""))
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, agentapi.AcceptOrg)
	l.approved(t, laptop.Client, "agents/create", hireapi.Settings{Name: "ops", Key: "sk-ant-right", E2BKey: "e2b-test-key"})
	before := hireOf(t, l.ada, "ops").Agent
	ctx := sdk.WithTriggerFacts(t.Context(), sdk.TriggerFacts{Workers: []string{before}})
	labCall(t, l.ada, "PUT", "agents/ops?agent="+before, hireapi.Settings{
		TriggerChanges: map[string]bool{"alerts/error": true},
		TriggerRules:   map[string][]hireapi.TriggerRule{"alerts/error": {{"work": "self"}}},
	}, nil, 200)
	labCall(t, l.ada, "POST", "agents/ops/rename", map[string]string{"agent": before, "new_name": "chief"}, nil, 200)
	if after := hireOf(t, l.ada, "chief").Agent; after != before {
		t.Fatalf("rename changed identity from %s to %s", before, after)
	}
	worker := workerOf(t, l.org)
	if err := ext.host.(sdk.TriggerHost).PublishTrigger(t.Context(), "lab", "error", "project", "evt0", "no credited work"); err != nil {
		t.Fatal(err)
	}
	if err := ext.host.(sdk.TriggerHost).PublishTrigger(ctx, "lab", "error", "project", "evt1", "work before rename"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "hire with pre-rename work", func() bool { return len(worker.Given()) >= 1 })
	if !strings.Contains(worker.Given()[0].Text, "work before rename") {
		t.Fatal("unattributed event delivered")
	}
}

func TestRoutedTriggerDistinguishesMutedFromRemoved(t *testing.T) {
	ext := eventExtension{newFakeExt("alerts", "Alerts")}
	ext.connected["lab"] = true
	l := newLab(t, ext, newAgents(t, ""))
	desk := l.add(l.invite(l.ada), &fakeMachine{name: "desk"}, agentapi.AcceptOrg)
	l.approved(t, desk.Client, "agents/create", hireapi.Settings{Name: "ops", Key: "sk-ant-right", E2BKey: "e2b-test-key"})
	id := hireOf(t, l.ada, "ops").Agent
	enabled := func(name string) bool { return ext.host.(sdk.RoutedTriggerHost).RoutedTriggerEnabled("lab", id, name) }
	labCall(t, l.ada, "PUT", "agents/ops?agent="+id, hireapi.Settings{TriggerChanges: map[string]bool{"alerts/message": false}}, nil, 200)
	if enabled("message") {
		t.Fatal("muted agent must stay muted")
	}
	l.approved(t, desk.Client, "agents/remove", map[string]string{"name": "ops"})
	if !enabled("message") || enabled("reaction") {
		t.Fatal("removed route must reach ordinary message cleanup only")
	}
}
