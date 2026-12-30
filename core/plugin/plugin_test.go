package plugin_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core/plugin"
)

func Example() {
	p := plugin.New("standup", "Standup")
	greet := plugin.Bind(p, plugin.Action{ID: "greet", Event: "greeted"}, func(_ context.Context, call plugin.Call, who string) (string, error) {
		return "Welcome to " + call.Org + ", " + who, nil
	})
	host := plugin.Host{Registry: plugin.Register(p), Call: plugin.Call{Org: "team", Actor: "ada"}}
	result, err := greet.Run(context.Background(), host, "Lee")
	fmt.Println(result, err)
	// Output: Welcome to team, Lee <nil>
}

func echo(_ context.Context, _ plugin.Call, v string) (string, error) { return v, nil }

func TestInvalidDeclarations(t *testing.T) {
	fresh := func() *plugin.Plugin { return plugin.New("demo", "Demo") }
	for message, run := range map[string]func(){
		"nil plugin registration": func() { plugin.Register(nil) },
		"nil plugin binding":      func() { plugin.Bind(nil, plugin.Action{ID: "run"}, echo) },
		"missing title":           func() { plugin.New("demo", "") },
		"invalid plugin":          func() { plugin.New("!", "Demo") },
		"duplicate plugin":        func() { plugin.Register(fresh(), fresh()) },
		"duplicate action": func() {
			p := fresh()
			for range 2 {
				plugin.Bind(p, plugin.Action{ID: "run"}, echo)
			}
		},
		"late action":          func() { p := fresh(); plugin.Register(p); plugin.Bind(p, plugin.Action{ID: "run"}, echo) },
		"invalid event":        func() { plugin.Bind(fresh(), plugin.Action{ID: "run", Event: "!"}, echo) },
		"invalid input schema": func() { plugin.Bind(fresh(), plugin.Action{ID: "run", Input: []byte("{")}, echo) },
		"unknown slot":         func() { plugin.Register(fresh().Fill("host.menu", "page")) },
		"invalid target":       func() { plugin.Register(plugin.New("host", "Host", "menu"), fresh().Fill("host.menu", "/")) },
		"duplicate fill": func() {
			plugin.Register(plugin.New("host", "Host", "menu"), fresh().Fill("host.menu", "page").Fill("host.menu", "page"))
		},
	} {
		t.Run(message, func(t *testing.T) {
			defer func() {
				if v := recover(); !strings.Contains(fmt.Sprint(v), message) {
					t.Fatalf("panic = %v", v)
				}
			}()
			run()
		})
	}
}

func TestRegistry(t *testing.T) {
	p := plugin.New("demo", "Demo", "menu").Fill("demo.menu", "page")
	schema := []byte("{}")
	fail := errors.New("failed")
	action := plugin.Bind(p, plugin.Action{ID: "run", Input: schema, Event: "ran"}, func(_ context.Context, c plugin.Call, v string) (string, error) {
		if v == "" {
			return "", fail
		}
		return c.Org + v, nil
	})
	r := plugin.Register(p)
	schema[0] = '!'
	copy := r.Catalog()[0]
	copy.Actions[0].Input[0] = '?'
	copy.Fills[0].Target = "unknown"
	copy.Slots[0] = "changed"
	if m := r.Catalog()[0]; string(m.Actions[0].Input) != "{}" || m.Fills[0].Target != "page" || m.Slots[0] != "menu" {
		t.Fatalf("mutated: %+v", m)
	}
	var audits, events int
	h := plugin.Host{Registry: r, Audit: func(plugin.Event, error) { audits++ }, Publish: func(plugin.Event) { events++ }}
	if _, err := action.Run(t.Context(), h, "x"); err == nil || !strings.Contains(err.Error(), "missing org") {
		t.Fatal(err)
	}
	h.Call = plugin.Call{Org: "acme", Actor: "ada"}
	other := plugin.Bind(plugin.New("demo", "Demo"), plugin.Action{ID: "run"}, echo)
	if _, err := other.Run(t.Context(), h, "x"); err == nil || !strings.Contains(err.Error(), "unregistered") {
		t.Fatal(err)
	}
	if _, err := action.Run(t.Context(), h, ""); err != fail {
		t.Fatal(err)
	}
	if got, err := action.Run(t.Context(), h, "!"); err != nil || got != "acme!" || audits != 2 || events != 1 {
		t.Fatalf("%s %v audits=%d events=%d", got, err, audits, events)
	}
}
