package orgserver

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"contextdrop.dev/context-drop/core/plugin"
	"contextdrop.dev/context-drop/mods"
)

type recordingModClient struct {
	mods.ModsClient
	err       error
	org, name string
	input     json.RawMessage
	caller    mods.Caller
	depth     int
}

func (m *recordingModClient) Call(ctx context.Context, org, name string, input json.RawMessage, caller mods.Caller, depth int) (json.RawMessage, error) {
	m.org, m.name, m.input, m.caller, m.depth = org, name, input, caller, depth
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if m.err != nil {
		return nil, m.err
	}
	return json.RawMessage("42"), nil
}

func TestModsPluginPreservesNestedGrant(t *testing.T) {
	s := newOrg(t).server
	client := &recordingModClient{}
	s.Mods = client
	who := mods.Caller{Kind: "mod", Mod: "parent", OriginHost: "host", OriginMachine: "worker", BlockedCaps: []string{"owner-only"}}
	input := json.RawMessage(`{"org":"other","caller":{"kind":"person"},"depth":0,"blocked_caps":[]}`)
	out, err := s.runMod(t.Context(), "acme", "child", input, who, 3)
	if err != nil || string(out) != "42" {
		t.Fatalf("runMod = %s, %v", out, err)
	}
	if client.org != "acme" || client.name != "child" || string(client.input) != string(input) || !reflect.DeepEqual(client.caller, who) || client.depth != 3 {
		t.Fatalf("mods service received %+v", client)
	}
}

func TestModsPluginRunsDeployedMod(t *testing.T) {
	o := withMods(t)
	events := make(chan plugin.Event, 2)
	o.server.PluginEvent = func(e plugin.Event) { events <- e }
	c := o.join(&fakeMachine{name: "laptop"})
	const source = `import { mod } from "@contextdrop/mod"
export default mod({ name: "identity", description: "Returns the caller", async run(_, cd) { return cd.caller } })`
	if _, err := deploy(t, c, source); err != nil {
		t.Fatal(err)
	}
	out, err := call(c, "identity", map[string]any{"caller": map[string]string{"kind": "person"}})
	var who mods.Caller
	if err != nil || json.Unmarshal(out, &who) != nil || who.Kind != "machine" || who.Machine != "laptop" {
		t.Fatalf("identity = %s, %v", out, err)
	}

	select {
	case e := <-events:
		if e.Org != "acme" || e.Actor != "laptop" || e.Plugin != "mods" || e.Action != "call" || e.Name != "called" {
			t.Fatalf("event = %+v", e)
		}
	default:
		t.Fatal("missing mod call event")
	}
}

func TestModsPluginPreservesFailures(t *testing.T) {
	s := newOrg(t).server
	s.PluginEvent = func(e plugin.Event) { t.Errorf("event on failed call: %+v", e) }
	want := mods.Errorf("not_found", "no such mod")
	client := &recordingModClient{err: want}
	s.Mods = client
	who := mods.Caller{Kind: kindPerson, Person: "person-id"}
	_, err := s.runMod(t.Context(), "acme", "missing", nil, who, 0)
	var got *mods.Error
	if !errors.As(err, &got) || got.Code != "not_found" || !reflect.DeepEqual(client.caller, who) {
		t.Fatalf("caller = %+v, error = %v", client.caller, err)
	}
	client.err = nil
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.runMod(ctx, "acme", "child", nil, who, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled call = %v", err)
	}
}
