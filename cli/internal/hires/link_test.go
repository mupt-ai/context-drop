package hires

import (
	"encoding/json"
	"testing"
)

// A hire is on while every computer is off, so it takes only a plan Dari keeps. What Dari says of a grant
// for local inference, of a plan kept on the person's computer, and of an API key are each refused, and a
// plan Dari keeps is taken.
func TestAHireTakesOnlyAPlanDariKeeps(t *testing.T) {
	for _, c := range []struct{ name, grant, refused, model string }{
		{"local inference", `{"scope":"route","routes":false,"routers":[],"models":[{"id":"dari/model/local/inkling-2-mini"}],
			"plans":[{"kind":"local","kept_by":"device","client":null,"device":{"id":"gw_mac","name":"Demo Mac","online":true},"models":[{"id":"dari/model/local/inkling-2-mini"}]}]}`,
			linkDevice, "dari/model/local/inkling-2-mini"},
		{"a plan kept on a computer", `{"scope":"route","routes":false,"routers":[],"models":[{"id":"dari/model/openai/gpt-5.5"}],
			"plans":[{"kind":"openai_codex","kept_by":"device","client":null,"device":{"id":"gw_mac","name":"Demo Mac","online":true},"models":[{"id":"dari/model/openai/gpt-5.5"}]}]}`,
			linkDevice, "dari/model/openai/gpt-5.5"},
		{"an API key", `{"scope":"route","routes":false,"routers":[],"models":[{"id":"dari/model/openai/gpt-5.5"}],
			"plans":[{"kind":"api_key","provider":"openai","kept_by":"dari","client":null,"models":[{"id":"dari/model/openai/gpt-5.5"}]}]}`,
			linkKeys, "dari/model/openai/gpt-5.5"},
		{"a plan Dari keeps", `{"scope":"route","routes":false,"routers":[],"models":[{"id":"dari/model/openai/gpt-5.5"}],
			"plans":[{"kind":"openai_codex","kept_by":"dari","client":null,"models":[{"id":"dari/model/openai/gpt-5.5"}]}]}`,
			"", "dari/model/openai/gpt-5.5"},
	} {
		var g linkGrant
		if err := json.Unmarshal([]byte(c.grant), &g); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := g.refused(); got != c.refused {
			t.Errorf("%s: refused as %q, want %q", c.name, got, c.refused)
		}
		// The model is one the grant serves either way: it is where the plan is kept that decides.
		if !g.serves(c.model) || g.serves("dari/routing") {
			t.Errorf("%s: serves %s: %t, routes: %t", c.name, c.model, g.serves(c.model), g.serves("dari/routing"))
		}
	}
}
