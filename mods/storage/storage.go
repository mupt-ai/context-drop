// Package storage supplies an in-memory key-value mod for native hosts.
// Each instance owns its data. A missing revision denotes an absent key.
package storage

import (
	"crypto/rand"
	"encoding/json"
	"slices"
	"strings"
	"sync"

	"contextdrop.dev/context-drop/modkit"
)

type key struct {
	owner modkit.Identity
	name  string
}

type store struct {
	mu     sync.Mutex
	values map[key]record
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

func Mod() modkit.Definition {
	s := &store{values: make(map[key]record)}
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

func (s *store) get(ctx modkit.Context, q lookup) (record, error) {
	k, err := private(ctx, q.Key)
	if err != nil {
		return record{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.values[k], nil
}

func (s *store) set(ctx modkit.Context, q write) (string, error) {
	k, err := private(ctx, q.Key)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v := record{q.Value, rand.Text()}
	s.values[k] = v
	return v.Revision, nil
}

func (s *store) cas(ctx modkit.Context, q swap) (bool, error) {
	k, err := private(ctx, q.Key)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.values[k].Revision != q.Expected {
		return false, nil
	}
	s.values[k] = record{q.Value, rand.Text()}
	return true, nil
}

func (s *store) remove(ctx modkit.Context, q lookup) (bool, error) {
	k, err := private(ctx, q.Key)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.values[k]
	delete(s.values, k)
	return ok, nil
}

func (s *store) list(ctx modkit.Context, q query) ([]string, error) {
	k, err := private(ctx, q.Prefix)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := []string{}
	for other := range s.values {
		if other.owner == k.owner && strings.HasPrefix(other.name, q.Prefix) {
			keys = append(keys, other.name)
		}
	}
	slices.Sort(keys)
	return keys, nil
}
