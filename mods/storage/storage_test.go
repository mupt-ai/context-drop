package storage

import (
	"encoding/json"
	"slices"
	"testing"

	"contextdrop.dev/context-drop/modkit"
)

type caller struct {
	modkit.Context
	who modkit.Identity
}

func (c caller) Invoker() modkit.Identity { return c.who }

func TestRevisionsAndIsolation(t *testing.T) {
	a := caller{who: modkit.Identity{Namespace: "n", ID: "alpha", Provider: true}}
	b := caller{who: modkit.Identity{Namespace: "n", ID: "beta", Provider: true}}
	s := store{values: map[key]record{}}
	k := lookup{Key: "counter"}
	if _, err := s.get(caller{}, k); err == nil {
		t.Fatal("direct storage read")
	}
	rev, err := s.set(a, write{Key: k.Key, Value: json.RawMessage("null")})
	if err != nil || rev == "" {
		t.Fatal(rev, err)
	}
	if v, err := s.get(a, k); err != nil || string(v.Value) != "null" || v.Revision != rev {
		t.Fatal(v, err)
	}
	if v, err := s.get(b, k); err != nil || v.Revision != "" {
		t.Fatal(v, err)
	}
	if ok, err := s.cas(a, swap{Key: k.Key, Value: json.RawMessage("1"), Expected: ""}); err != nil || ok {
		t.Fatal("stored null treated as absent")
	}
	if ok, err := s.cas(a, swap{Key: k.Key, Value: json.RawMessage("1"), Expected: rev}); err != nil || !ok {
		t.Fatal(err)
	}
	if ok, err := s.cas(a, swap{Key: k.Key, Value: json.RawMessage("2"), Expected: rev}); err != nil || ok {
		t.Fatal("stale revision succeeded")
	}
	if _, err := s.set(a, write{Key: "other", Value: json.RawMessage("1")}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.list(a, query{Prefix: "co"}); err != nil || !slices.Equal(got, []string{"counter"}) {
		t.Fatal(got, err)
	}
	if ok, err := s.remove(b, k); err != nil || ok {
		t.Fatal("deleted another mod's value")
	}
	if ok, err := s.remove(a, k); err != nil || !ok {
		t.Fatal(err)
	}
}
