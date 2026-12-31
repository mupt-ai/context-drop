// Package storage provides private Postgres storage and an in-memory KV backend.
// A missing revision denotes an absent key.
package storage

import (
	"encoding/json"

	"contextdrop.dev/context-drop/modkit"
)

type key struct {
	owner modkit.Identity
	name  string
}

type record struct {
	Value    json.RawMessage `json:"value"`
	Revision string          `json:"revision"`
}

type lookup struct {
	Key string `json:"key"`
}
type write struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}
type swap struct {
	Key      string          `json:"key"`
	Value    json.RawMessage `json:"value"`
	Expected string          `json:"expected"`
}
type query struct {
	Prefix string `json:"prefix,omitempty"`
}

// Mod returns a volatile KV store for local development and tests.
func Mod() modkit.Definition {
	return definition(&store{values: make(map[key]record)})
}

type backend interface {
	get(modkit.Context, lookup) (record, error)
	set(modkit.Context, write) (string, error)
	remove(modkit.Context, lookup) (bool, error)
	list(modkit.Context, query) ([]string, error)
	cas(modkit.Context, swap) (bool, error)
}

func definition(s backend) modkit.Definition {
	return modkit.Definition{
		Name: "storage", Version: "1.0.0", Description: "Volatile private storage for each calling mod",
		Methods: map[string]modkit.Method{
			"get":    modkit.Handle("Read a value and its revision", s.get),
			"set":    modkit.Handle("Write a value and return its revision", s.set),
			"delete": modkit.Handle("Delete a key if present", s.remove),
			"list":   modkit.Handle("List keys matching a prefix", s.list),
			"cas":    modkit.Handle("Replace a value if the revision matches", s.cas),
		},
	}
}

func private(ctx modkit.Context, name string) (key, error) {
	owner := ctx.Invoker()
	if !owner.Provider {
		return key{}, &modkit.Error{Code: "denied", Message: "storage requires a calling provider"}
	}
	return key{owner, name}, nil
}
