package modkit_test

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/modkit"
)

type greeting struct {
	Name string `json:"name"`
}

func TestHello(t *testing.T) {
	calls := 0
	hello, err := modkit.Define(modkit.Definition{
		Name: "hello", Description: "A greeting",
		Methods: map[string]modkit.Method{
			"greet": modkit.Handle("Greet someone by name", func(_ modkit.Context, in greeting) (string, error) {
				calls++
				return "Hello, " + in.Name, nil
			}),
		},
		Events: map[string]modkit.Event{"greeted": modkit.Emits[string]()},
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(hello)
	if err != nil {
		t.Fatal(err)
	}
	golden, err := os.ReadFile("testdata/hello.json")
	if err != nil {
		t.Fatal(err)
	}
	var got, want any
	if json.Unmarshal(b, &got) != nil || json.Unmarshal(golden, &want) != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("definition differs from public JSON fixture: %s", b)
	}
	if calls != 0 {
		t.Fatal("describing a mod ran it")
	}
	run := hello.Methods["greet"].Run
	out, err := run(nil, json.RawMessage(`{"name":"Ada"}`))
	if err != nil || string(out) != `"Hello, Ada"` || calls != 1 {
		t.Fatalf("%s: %v", out, err)
	}
	if _, err := run(nil, json.RawMessage(`{"name":1}`)); err == nil || calls != 1 {
		t.Fatal("bad input reached handler")
	}
}

func TestRejectInvalidDefinitions(t *testing.T) {
	fn := modkit.Handle("", func(_ modkit.Context, v string) (string, error) { return v, nil })
	events := map[string]modkit.Event{"changed": modkit.Emits[string]()}
	for _, d := range []modkit.Definition{
		{Name: "empty"},
		{Name: "hello", Events: map[string]modkit.Event{"bad": {Input: json.RawMessage(`{"$ref":"#"}`)}}},
		{Name: "hello", Events: map[string]modkit.Event{"bad": {Input: json.RawMessage(`{"description":"` + strings.Repeat("x", 16384) + `"}`)}}},
		{Name: "two.parts", Events: events},
		{Name: "hello", Methods: map[string]modkit.Method{"changed": fn}, Events: events},
		{Name: "hello", Methods: map[string]modkit.Method{"bad.name": fn}},
		{Name: "hello", Methods: map[string]modkit.Method{"missing": {}}},
		{Name: "hello", Events: map[string]modkit.Event{strings.Repeat("x", 123): modkit.Emits[string]()}},
		{Name: "hello", Events: map[string]modkit.Event{"bad": modkit.Emits[chan int]()}},
	} {
		if _, err := modkit.Define(d); err == nil {
			t.Errorf("accepted %+v", d)
		}
	}
	if _, err := modkit.Define(modkit.Definition{Name: "events", Events: events}); err != nil {
		t.Fatal(err)
	}
}
