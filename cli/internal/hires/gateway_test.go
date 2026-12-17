package hires

import (
	"encoding/json"
	"strings"
	"testing"
)

// A grant made at the operator's gateway is one ChatGPT plan the gateway keeps and nothing else: anything
// more, less or other serves no hire.
func TestAGrantAtTheGatewayIsOnePlanTheGatewayKeeps(t *testing.T) {
	const sol, luna = "dari/model/openai/gpt-6.1-sol", "dari/model/openai/gpt-6.1-luna"
	good := func() linkGrant {
		return linkGrant{Scope: "route", State: "ready",
			Plans:  []linkPlan{{ID: "p1", Kind: "openai_codex", KeptBy: "dari", State: "ready", Models: []linkModel{{ID: sol}, {ID: luna}}}},
			Models: []linkModel{{ID: sol}, {ID: luna}}}
	}
	if p, err := good().ownPlan(""); err != nil || p.ID != "p1" {
		t.Fatalf("the plan as it is approved: %+v, %v", p, err)
	}
	if _, err := good().ownPlan("p1"); err != nil {
		t.Fatalf("the plan it was bound to: %v", err)
	}
	for name, c := range map[string]struct {
		change func(g *linkGrant)
		bound  string
		want   string
	}{
		"a sign-in handed over":        {change: func(g *linkGrant) { g.Credentials = json.RawMessage(`{"token":"x"}`) }, want: "hands over a sign-in"},
		"another scope":                {change: func(g *linkGrant) { g.Scope = "route credentials" }, want: "more or less than one plan"},
		"no plan":                      {change: func(g *linkGrant) { g.Plans = nil }, want: "more or less than one plan"},
		"a key beside the plan":        {change: func(g *linkGrant) { g.Plans = append(g.Plans, linkPlan{ID: "k1", Kind: "api_key", KeptBy: "dari"}) }, want: "more or less than one plan"},
		"a key in its place":           {change: func(g *linkGrant) { g.Plans[0].Kind = "api_key" }, want: "no ChatGPT plan"},
		"a Claude plan":                {change: func(g *linkGrant) { g.Plans[0].Kind = "anthropic_claude_code" }, want: "no ChatGPT plan"},
		"a plan with no id":            {change: func(g *linkGrant) { g.Plans[0].ID = "" }, want: "no ChatGPT plan"},
		"another account":              {change: func(g *linkGrant) { g.Plans[0].ID = "p2" }, bound: "p1", want: "another account"},
		"a plan on a computer":         {change: func(g *linkGrant) { g.Plans[0].KeptBy = "device" }, want: "not one the gateway keeps"},
		"a plan with a computer named": {change: func(g *linkGrant) { _ = json.Unmarshal([]byte(`{"name":"Mac mini"}`), &g.Plans[0].Device) }, want: "not one the gateway keeps"},
		"a plan for one client":        {change: func(g *linkGrant) { g.Plans[0].Client = "codex" }, want: "not one the gateway keeps"},
		"a plan under a prefix":        {change: func(g *linkGrant) { g.Plans[0].ModelPrefix = "team/" }, want: "not one the gateway keeps"},
		"not ready as it is approved":  {change: func(g *linkGrant) { g.State = "unavailable" }, want: "can't serve now"},
		"no model":                     {change: func(g *linkGrant) { g.Plans[0].Models = nil }, want: "serves no model"},
		"nothing served":               {change: func(g *linkGrant) { g.Models = nil }, want: "serves no model"},
		"a model of another provider":  {change: func(g *linkGrant) { g.Plans[0].Models[1].ID = "dari/model/anthropic/claude" }, want: "not its own"},
		"a model from elsewhere":       {change: func(g *linkGrant) { g.Models = append(g.Models, linkModel{ID: "dari/model/openai/gpt-key"}) }, want: "its plan does not"},
	} {
		g := good()
		c.change(&g)
		if _, err := g.ownPlan(c.bound); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error saying %q", name, err, c.want)
		}
	}
	// One at its limit lists nothing it serves, and is still the plan that was approved; it is not one to
	// approve, and not another account.
	limited := good()
	limited.State, limited.Plans[0].State, limited.Plans[0].Models, limited.Models = "unavailable", "unavailable", nil, nil
	if _, err := limited.ownPlan("p1"); err != nil {
		t.Fatalf("the approved plan at its limit: %v", err)
	}
	if _, err := limited.ownPlan("p2"); err == nil {
		t.Fatal("another account at its limit was taken for the approved one")
	}
}
