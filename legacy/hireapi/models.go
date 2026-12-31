package hireapi

import (
	"cmp"
	"time"

	_ "embed"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// models.json is the catalog of models `cdrop hire create` offers: each provider's current models,
// with the name people know it by, the ID the provider takes, and its price. The agents' worker runs
// any model its provider has, so a model not listed here can be typed in.
//
//go:embed models.json
var modelsJSON []byte

// ModelChoice is a model as the wizard offers it: how it reads on the page, and the ID its provider takes;
// in and out are its price per million tokens, where the catalog has one.
type ModelChoice struct{ Name, ID, In, Out string }

// Short is the model's name without its price.
func (m ModelChoice) Short() string {
	name, _, _ := strings.Cut(m.Name, "  (")
	return name
}

// ProviderChoice is a provider a person can bring a key from, with the models offered for it. The first is
// the one used when none is named (DefaultModels). A provider with none is asked for a model's ID.
type ProviderChoice struct {
	Name, ID string
	Models   []ModelChoice
}

// ProviderChoices are the providers the wizard offers, in order.
var ProviderChoices = loadProviderChoices()

func dollars(v float64) string { return "$" + strconv.FormatFloat(v, 'f', -1, 64) }

func loadProviderChoices() []ProviderChoice {
	var catalog struct {
		Providers []struct {
			ID, Name string
			Models   []struct {
				ID, Name      string
				Input, Output float64
			}
		}
	}
	if err := json.Unmarshal(modelsJSON, &catalog); err != nil {
		panic(fmt.Sprintf("models.json: %v", err))
	}
	var out []ProviderChoice
	for _, p := range catalog.Providers {
		choice := ProviderChoice{Name: p.Name, ID: p.ID}
		def, listed := DefaultModels[p.ID], false
		for _, m := range p.Models {
			in, out := dollars(m.Input), dollars(m.Output)
			c := ModelChoice{Name: fmt.Sprintf("%s  (%s in, %s out per million tokens)", m.Name, in, out), ID: m.ID, In: in, Out: out}
			if m.ID == def {
				// The provider's usual model leads.
				choice.Models, listed = append([]ModelChoice{c}, choice.Models...), true
			} else {
				choice.Models = append(choice.Models, c)
			}
		}
		if !listed && def != "" {
			// A default that follows the provider's newest, like gemini-flash-latest, is not one model in the catalog.
			choice.Models = append([]ModelChoice{{Name: def, ID: def}}, choice.Models...)
		}
		out = append(out, choice)
	}
	return append(out, ProviderChoice{Name: "OpenRouter", ID: "openrouter"},
		ProviderChoice{Name: "Vercel AI Gateway", ID: "vercel-ai-gateway"},
		ProviderChoice{Name: "Dari", ID: Dari, Models: []ModelChoice{{Name: "Dari Router", ID: DariRouter}}})
}

// Model is the model a hire thinks with, and where it is served.
type Model struct {
	// Provider is anthropic, openai, google, xai, meta, openrouter, vercel-ai-gateway, dari for a Dari router (BaseURL is one of the
	// account's routers, empty for its default), a kind of subscription (SubPlans), or custom for an
	// OpenAI-compatible endpoint at BaseURL.
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	BaseURL  string `json:"base_url,omitempty"`
	// Credential is an explicit saved slot; empty uses the historic provider slot.
	Credential string `json:"credential,omitempty"`
}

// Slot is the saved credential the model is served with.
func (m Model) Slot() string { return cmp.Or(m.Credential, m.Provider) }

// DefaultModels are the model providers an org can bring a key for, with the model used when it names
// none.
var DefaultModels = map[string]string{
	"anthropic":         "claude-sonnet-5-5",
	"openai":            "gpt-6.2-sol",
	"google":            "gemini-flash-latest",
	"xai":               "grok-4.7",
	"meta":              "muse-spark-1.3",
	"openrouter":        "",
	"vercel-ai-gateway": "",
	Dari:                DariRouter,
	Custom:              "",
}

// Dari is the provider of a Dari router: the account's default one, or one at its own endpoint. A router
// picks the model for each request, so the model it is asked for is always DariRouter.
const (
	Dari       = "dari"
	DariRouter = "dari/routing"
)

// Custom is the provider of an OpenAI-compatible endpoint the org or the server names by URL.
const Custom = "custom"

// SubPlans are the kinds of plan a hire can think with, as Dari's SDK names them: those that serve any app's
// requests, as a hire's are. A Claude plan serves only its own program's.
var SubPlans = map[string]string{
	"openai_codex": "ChatGPT", "xai_grok": "Grok", "opencode_go": "OpenCode Go",
}

// IsSub reports whether a provider is a kind of subscription, and not one a key is for.
func IsSub(provider string) bool { return SubPlans[provider] != "" }

// SubModel is a model a subscription serves, as it is listed.
type SubModel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// SubKind is a kind of subscription a person can connect here.
type SubKind struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Usage bool   `json:"usage,omitempty"`
}

// SubConnect is what a person is shown to sign in: where to go and the code to type there. Interval is how
// many seconds to leave between asking whether they have.
type SubConnect struct {
	Attempt  string    `json:"attempt"`
	Kind     string    `json:"kind"`
	Name     string    `json:"name"`
	URL      string    `json:"url"`
	Code     string    `json:"code"`
	Interval int       `json:"interval"`
	Expires  time.Time `json:"expires"`
}

// SubFinished is how a sign-in stands: "pending" until the person approves, asked again after RetryAfter
// seconds, and then "connected", as Account.
type SubFinished struct {
	Status     string `json:"status"`
	RetryAfter int    `json:"retry_after,omitempty"`
	Name       string `json:"name,omitempty"`
	Account    string `json:"account,omitempty"`
}

// SubAsk starts a sign-in to a kind of subscription, or with Attempt asks how one stands.
type SubAsk struct {
	Org     bool   `json:"org,omitempty"`
	Kind    string `json:"kind"`
	Attempt string `json:"attempt,omitempty"`
}
