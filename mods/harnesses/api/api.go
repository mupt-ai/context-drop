// Package api describes native harnesses and their launch arguments.
package api

import "contextdrop.dev/context-drop/modkit"

const Name = "harnesses"
const ListMethod = Name + ".list"

type Harness struct {
	Kind   string `json:"kind"`
	Binary string `json:"binary"`
}

func Catalog() []Harness {
	return []Harness{{"claude", "claude"}, {"codex", "codex"}, {"pi", "pi"}, {"opencode", "opencode"}, {"antigravity", "agy"}}
}

func Lookup(kind string) (Harness, bool) {
	if kind == "agy" {
		kind = "antigravity"
	}
	for _, h := range Catalog() {
		if h.Kind == kind {
			return h, true
		}
	}
	return Harness{}, false
}

func List(ctx modkit.Invoker) ([]Harness, error) {
	return modkit.Invoke[[]Harness](ctx, ListMethod, struct{}{})
}
