package hires

import (
	"testing"

	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/mods/agents/agentapi"
	"contextdrop.dev/context-drop/mods/hires/hireapi"
)

func TestTriggerRechecksGrantAtEnqueue(t *testing.T) {
	c := hire{Triggers: map[string]bool{"code/red": true}, Repos: []string{"team/docs"}}
	o := &agentapi.Origin{Trigger: &sdk.ToolSpec{Name: "read_pr", RequiresRepos: true}, Message: &sdk.MessageDetails{Source: "code", Sender: "red", Channel: "team/private", ID: "1"}}
	if c.acceptTrigger(o) == nil {
		t.Fatal("outside repo")
	}
	o.Message.Channel = "team/docs"
	c.Denied = []string{"read_pr"}
	if c.acceptTrigger(o) == nil {
		t.Fatal("revoked read")
	}
	c.Denied = nil
	if err := c.acceptTrigger(o); err != nil {
		t.Fatal(err)
	}
	c.Triggers = nil
	o.Message.ID = "2"
	if c.acceptTrigger(o) == nil {
		t.Fatal("unsubscribed")
	}
}

func TestTriggerRuleAlternatives(t *testing.T) {
	const key = "code/merged"
	available := map[string][]sdk.TriggerSpec{"code": {{Name: "merged", Fields: []sdk.TriggerField{
		{Name: "work", Kind: "work"}, {Name: "branch"}, {Name: "author", Kind: "account"}, {Name: "repository"}, {Name: "label"}, {Name: "merged_by", Kind: "account"},
	}}}}
	c := &hire{Name: "atlas", Session: "pi-original", Repos: []string{"team/demo"}}
	other := &hire{Name: "other", Session: "pi-other", TriggerAccounts: map[string]string{"code": "octo"}}
	st := orgState{Agents: map[string]*hire{"atlas": c, "other": other}}
	save := func(rules ...hireapi.TriggerRule) error {
		return c.changeTriggers(hireapi.Settings{TriggerChanges: map[string]bool{key: true}, TriggerRules: map[string][]hireapi.TriggerRule{key: rules}}, available, &st)
	}
	for _, bad := range []hireapi.TriggerRule{{}, {"typo": "any"}, {"work": "everyone"}, {"author": "@self"}, {"branch": ""}} {
		if save(bad) == nil {
			t.Fatalf("accepted invalid rule %v", bad)
		}
	}
	if c.changeTriggers(hireapi.Settings{TriggerAccounts: map[string]string{"code": "Octo"}}, available, &st) == nil {
		t.Fatal("accepted duplicate login")
	}
	if err := c.changeTriggers(hireapi.Settings{TriggerAccounts: map[string]string{"code": "atlas-bot"}}, available, &st); err != nil {
		t.Fatal(err)
	}
	if err := save(hireapi.TriggerRule{"work": "self", "branch": "main", "repository": "team/demo"}, hireapi.TriggerRule{"author": "@self", "merged_by": "@other", "label": "Bug"}); err != nil {
		t.Fatal(err)
	}
	facts := &sdk.TriggerFacts{Values: map[string][]string{"repository": {"TEAM/demo"}, "branch": {"main"}, "author": {"shared"}, "merged_by": {"octo"}, "label": {"bug"}}, Workers: []string{other.id("org")}}
	check := func(want bool) {
		t.Helper()
		if c.matches("org", key, facts, st) != want {
			t.Fatalf("expected %v for %+v", want, facts)
		}
	}
	check(false)
	facts.Workers = []string{c.id("org")}
	check(true)
	facts.Values["branch"] = []string{"Main"}
	check(false)
	facts.Values["author"] = []string{"ATLAS-bot"}
	check(true)
	delete(facts.Values, "merged_by")
	check(false)
	origin := &agentapi.Origin{TriggerFilter: c.filterID(key), Trigger: &sdk.ToolSpec{RequiresRepos: true}, Message: &sdk.MessageDetails{Source: "code", Sender: "merged", Channel: "team/demo", ID: "1"}}
	if err := save(hireapi.TriggerRule{"branch": "new"}); err != nil {
		t.Fatal(err)
	}
	if c.acceptTrigger(origin) == nil {
		t.Fatal("accepted delivery selected under stale rules")
	}
}

func TestTriggerAccountRemovalChecksOtherSubscriptions(t *testing.T) {
	c := &hire{TriggerAccounts: map[string]string{"code": "atlas"}, TriggerRules: map[string][]hireapi.TriggerRule{"code/merged": {{"author": "@self"}}}}
	st := orgState{Agents: map[string]*hire{"atlas": c}}
	spec := map[string][]sdk.TriggerSpec{"code": {{Name: "merged", Fields: []sdk.TriggerField{{Name: "author", Kind: "account"}}}, {Name: "opened", Fields: []sdk.TriggerField{{Name: "author", Kind: "account"}}}}}
	in := hireapi.Settings{TriggerAccounts: map[string]string{"code": ""}, TriggerRules: map[string][]hireapi.TriggerRule{"code/opened": {}}}
	if c.changeTriggers(in, spec, &st) == nil || c.TriggerAccounts["code"] != "atlas" {
		t.Fatal("cleared login still used by merged")
	}
	in.TriggerRules["code/merged"] = []hireapi.TriggerRule{}
	if err := c.changeTriggers(in, spec, &st); err != nil || c.TriggerAccounts["code"] != "" {
		t.Fatal("removal should succeed", err)
	}
}
