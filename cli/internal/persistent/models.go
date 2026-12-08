package persistent

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// models.json is the models `cdrop agent create` offers, taken from Dari's model catalog by modelsgen:
// each provider's current models, with the name people know it by, the ID the provider takes, and its
// price. The agents' worker runs any model its provider has, so a model not listed here is typed in.
//
//go:embed models.json
var modelsJSON []byte

// modelChoice is a model as the wizard offers it: how it reads on the page, and the ID its provider takes.
type modelChoice struct{ name, id string }

// short is the model's name without its price.
func (m modelChoice) short() string {
	name, _, _ := strings.Cut(m.name, "  (")
	return name
}

// providerChoice is a provider a person can bring a key from, with the models offered for it. The first is
// the one used when none is named (defaultModels). A provider with none is asked for a model's ID.
type providerChoice struct {
	name, id string
	models   []modelChoice
}

// providerChoices are the providers the wizard offers, in order.
var providerChoices = loadProviderChoices()

func dollars(v float64) string { return "$" + strconv.FormatFloat(v, 'f', -1, 64) }

func loadProviderChoices() []providerChoice {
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
	var out []providerChoice
	for _, p := range catalog.Providers {
		choice := providerChoice{name: p.Name, id: p.ID}
		def, listed := defaultModels[p.ID], false
		for _, m := range p.Models {
			c := modelChoice{name: fmt.Sprintf("%s  (%s in, %s out per million tokens)", m.Name, dollars(m.Input), dollars(m.Output)), id: m.ID}
			if m.ID == def {
				// The provider's usual model leads.
				choice.models, listed = append([]modelChoice{c}, choice.models...), true
			} else {
				choice.models = append(choice.models, c)
			}
		}
		if !listed && def != "" {
			// A default that follows the provider's newest, like gemini-flash-latest, is not one model in the catalog.
			choice.models = append([]modelChoice{{name: def, id: def}}, choice.models...)
		}
		out = append(out, choice)
	}
	return append(out, providerChoice{name: "OpenRouter", id: "openrouter"})
}
