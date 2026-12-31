package hires

import (
	"errors"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/hires/api"
)

type testContext struct {
	modkit.Context
	caller modkit.Identity
}

func (c testContext) Caller() modkit.Identity { return c.caller }
func (testContext) Self() modkit.Identity {
	return modkit.Identity{Namespace: "org", ID: api.Name, Provider: true}
}

func TestValidationBeforeStorage(t *testing.T) {
	if _, err := modkit.Define(Mod()); err != nil {
		t.Fatal(err)
	}
	check := func(code string, err error) {
		t.Helper()
		var e *modkit.Error
		if !errors.As(err, &e) || e.Code != code {
			t.Fatalf("want %s, got %v", code, err)
		}
	}
	const id = "10000000-0000-0000-0000-000000000001"
	for _, caller := range []modkit.Identity{
		{Namespace: "other", ID: "person:owner"},
		{Namespace: "org", ID: "person:owner", Provider: true},
		{Namespace: "org", ID: "machine:host"},
		{Namespace: "org", ID: "person:"},
	} {
		_, err := create(testContext{caller: caller}, api.CreateInput{Name: "name", Model: "mock"})
		check("denied", err)
	}
	ctx := testContext{caller: modkit.Identity{Namespace: "org", ID: "person:owner"}}
	_, err := create(ctx, api.CreateInput{Name: "a\nb", Model: "mock"})
	check("invalid_input", err)
	_, err = delegate(ctx, api.DelegateInput{ID: id, Principal: "person:*"})
	check("invalid_input", err)
	_, err = list(ctx, api.ListInput{After: "bad"})
	check("invalid_input", err)
	_, err = history(ctx, api.HistoryInput{ID: id, After: -1})
	check("invalid_input", err)
	for _, text := range []string{"\t ", "a\x00b", strings.Repeat("é", 4097)} {
		_, err = send(ctx, api.SendInput{ID: id, Text: text})
		check("invalid_input", err)
	}
	for _, in := range []api.FinishInput{
		{ID: id, Lease: "bad", Failed: true},
		{ID: id, Lease: id, Failed: true, Reply: "partial"},
		{ID: id, Lease: id, Failed: true, Memory: "partial"},
		{ID: id, Lease: id, Reply: "ok"},
		{ID: id, Lease: id, Reply: "ok", Memory: strings.Repeat("a", 65537)},
	} {
		_, err = finish(ctx, in)
		check("invalid_input", err)
	}
}
