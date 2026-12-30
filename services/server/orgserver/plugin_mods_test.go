package orgserver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core/agentapi"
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
		if e.Org != "acme" || e.Actor != "laptop" || e.Plugin != "mod.identity" || e.Action != "run" || e.Name != "called" {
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

func TestModMorningBriefing(t *testing.T) {
	o := withMods(t)
	blocked := agent("laptop", "cc-00000001", "/work/app", "main", "", "2026-11-17T10:00:00Z")
	blocked.Status = "blocked"
	idle := agent("laptop", "cc-00000002", "/work/app", "main", "", "2026-11-17T10:00:00Z")
	c := o.join(&fakeMachine{name: "laptop", agents: []agentapi.Agent{blocked, idle}})
	ctx := t.Context()
	waitFor(t, "agents to report", func() bool { agents, _ := c.List(ctx, agentapi.Selector{}); return len(agents) == 2 })
	src, err := os.ReadFile("../../mods/examples/briefing.ts")
	if err != nil {
		t.Fatal(err)
	}
	m, err := deploy(t, c, string(src))
	if err != nil || m.Name != "morning-briefing" || m.Panel == nil || m.Panel.Title != "Morning briefing" || !reflect.DeepEqual(m.Can, []string{"list"}) {
		t.Fatalf("deploy = %+v, %v", m, err)
	}
	details, err := o.server.Mods.Details(ctx, "acme")
	if err != nil || len(details) != 1 || !reflect.DeepEqual(details[0].Panel, m.Panel) || details[0].Calls != 0 {
		t.Fatalf("details = %+v, %v", details, err)
	}
	if other, err := o.server.Mods.List(ctx, "other"); err != nil || len(other) != 0 {
		t.Fatalf("other org = %+v, %v", other, err)
	}
	out, err := call(c, m.Name, map[string]any{})
	var panel string
	if err != nil || json.Unmarshal(out, &panel) != nil || panel != "1 of 2 agents waiting for input\n"+blocked.ID {
		t.Fatalf("briefing = %s, %v", out, err)
	}
	// Declaring a panel does not grant list access.
	if _, err := deploy(t, c, strings.Replace(string(src), `can: ["list"]`, `can: []`, 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := call(c, m.Name, nil); err == nil || !strings.Contains(err.Error(), `needs "list"`) {
		t.Fatalf("briefing without list = %v", err)
	}
}

func TestPanelCallPinsDeployedSnapshot(t *testing.T) {
	if _, err := exec.LookPath("deno"); err != nil {
		t.Skip("deno is not installed")
	}
	l := newLab(t)
	l.runMods()
	const src = `import {mod} from "@contextdrop/mod"
 export default mod({name:"demo",description:"",panel:{title:"Demo"},async run(_,cd){return ["A",cd.caller.kind]}})`
	put := func(source string) string {
		t.Helper()
		var m mods.Summary
		labCall(t, l.ada, "PUT", "mods/demo", map[string]string{"source": source}, &m, 200)
		return m.Deployed.Format(time.RFC3339Nano)
	}
	run := func(version string, status int) string {
		t.Helper()
		var out struct{ Output json.RawMessage }
		labCall(t, l.bob, "POST", "mods/demo/call", map[string]any{"version": version, "input": map[string]any{}}, &out, status)
		return string(out.Output)
	}
	a := put(src)
	labCall(t, l.bob, "POST", "mods/demo/call", map[string]any{"version": a, "input": map[string]any{"optional": true}}, nil, 400)
	if got := run(a, 200); got != `["A","person"]` {
		t.Fatal(got)
	}
	b := put(strings.Replace(src, `"A"`, `"B"`, 1))
	run(a, 409)
	run("", 409)
	if got := run(b, 200); got != `["B","person"]` {
		t.Fatal(got)
	}
	run(put(strings.Replace(src, `panel:{title:"Demo"},`, "", 1)), 409)
	h, err := l.server.Mods.History(t.Context(), "lab", "demo")
	if err != nil || h.Calls != 2 {
		t.Fatalf("calls = %d, %v", h.Calls, err)
	}
}
