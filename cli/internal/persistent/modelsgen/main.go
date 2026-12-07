// Command modelsgen writes models.json, the models `cdrop agent create` offers, from Dari's model catalog
// (dari-mono's dari-backend/config): every model there that is not deprecated, for the providers the
// agents' worker runs, with the name people know it by, the ID its provider takes, and its price.
// Run it when the catalog changes:
//
//	go run ./internal/persistent/modelsgen PATH/TO/dari-mono > internal/persistent/models.json
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// providers are the ones the agents' worker runs with a key of the org's (agents-worker/src/models.ts),
// in the order they are offered.
var providers = []string{"anthropic", "openai", "google", "xai", "meta"}

type model struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Input and Output are dollars for a million tokens.
	Input   float64 `json:"input"`
	Output  float64 `json:"output"`
	Context int     `json:"context,omitempty"`
}

type provider struct {
	ID     string  `json:"id"`
	Name   string  `json:"name"`
	Models []model `json:"models"`
}

func read(path string, v any) {
	raw, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(raw, v)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: modelsgen PATH/TO/dari-mono > models.json")
		os.Exit(2)
	}
	config := filepath.Join(os.Args[1], "dari-backend", "config")
	var catalog struct {
		Makers map[string]string `json:"makers"`
		Models []struct {
			ID         string `json:"id"`
			Name       string `json:"display_name"`
			Deprecated bool   `json:"deprecated"`
		} `json:"models"`
	}
	read(filepath.Join(config, "router-model-catalog.json"), &catalog)
	var mappings struct {
		Mappings []struct {
			Model    string `json:"model_id"`
			Provider string `json:"provider"`
			Native   string `json:"native_model_id"`
			Context  int    `json:"context_window"`
			Cost     struct {
				Input  float64 `json:"input"`
				Output float64 `json:"output"`
			} `json:"cost"`
		} `json:"provider_model_mappings"`
	}
	read(filepath.Join(config, "provider-model-mappings.json"), &mappings)

	out := struct {
		Source    string     `json:"source"`
		Providers []provider `json:"providers"`
	}{Source: "dari-mono dari-backend/config: router-model-catalog.json and provider-model-mappings.json. Written by modelsgen; do not edit."}
	for _, id := range providers {
		p := provider{ID: id, Name: catalog.Makers[id]}
		// In the catalog's order, which puts each maker's newest first.
		for _, m := range catalog.Models {
			if m.Deprecated {
				continue
			}
			for _, at := range mappings.Mappings {
				if at.Model == m.ID && at.Provider == id {
					p.Models = append(p.Models, model{ID: at.Native, Name: m.Name, Input: at.Cost.Input, Output: at.Cost.Output, Context: at.Context})
				}
			}
		}
		if p.Name == "" || len(p.Models) == 0 {
			fmt.Fprintf(os.Stderr, "the catalog has no models for %s\n", id)
			os.Exit(1)
		}
		out.Providers = append(out.Providers, p)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
