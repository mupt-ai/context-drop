package orgserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/local"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/hireapi"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

type paneMachine struct {
	*fakeMachine
	pressed []agentapi.LocalKeys
}

func (m *paneMachine) Peek(_ context.Context, in agentapi.PeekRequest) (agentapi.PeekResult, error) {
	return agentapi.PeekResult{Screen: "screen of " + in.ID}, nil
}
func (m *paneMachine) Keys(_ context.Context, in agentapi.LocalKeys) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pressed = append(m.pressed, in)
	return nil
}
func (m *paneMachine) Start(context.Context, agentapi.LocalStart) (agentapi.StartResult, error) {
	return agentapi.StartResult{Status: "not_registered", Screen: "update available", Mux: "tmux", Pane: "%991"}, nil
}

func TestPaneCallsThroughOrg(t *testing.T) {
	o := newOrg(t)
	const id = "box/cc-00000001"
	box := &paneMachine{fakeMachine: &fakeMachine{name: "box", agents: []agentapi.Agent{{ID: id, Cwd: "/work"}}}}
	const me = "agent-ops/pi-00112233"
	shared := local.Shared{Local: box, Machine: "box", AllowStart: []string{"desk", me}, Folders: func() []string { return []string{"/work"} }}
	o.joinAs("box", shared)
	desk := o.join(&fakeMachine{name: "desk"})
	other := o.join(&fakeMachine{name: "other"})
	ctx := t.Context()
	waitFor(t, "box to connect", func() bool { _, err := desk.Peek(ctx, agentapi.PeekRequest{ID: id}); return code(err) != "offline" })
	if out, err := other.Peek(ctx, agentapi.PeekRequest{ID: id}); err != nil || out.Screen != "screen of cc-00000001" {
		t.Fatal(out, err)
	}
	if _, err := desk.Peek(ctx, agentapi.PeekRequest{ID: "box/cc-00000002"}); code(err) != "not_found" {
		t.Fatal(err)
	}
	requiretest.Equal(t, code(other.Post(ctx, "keys", map[string]any{"id": id, "key": "enter", "origin": agentapi.Origin{Machine: "desk", SameOwner: true}}, nil)), "forbidden")
	requiretest.NoError(t, desk.Keys(ctx, agentapi.KeysRequest{ID: id, Key: "ctrl+]"}))
	requiretest.Equal(t, code(desk.Keys(ctx, agentapi.KeysRequest{ID: "box/cc-00000002", Key: "enter"})), "not_found")
	requiretest.Equal(t, code(desk.Keys(ctx, agentapi.KeysRequest{ID: "offline/cc-00000001", Key: "alt+m"})), "bad_request")
	for _, target := range []string{"%3", "box/block:1", "box/cc-0000", "agent-ops", me} {
		if _, err := desk.Peek(ctx, agentapi.PeekRequest{ID: target}); code(err) != "bad_request" {
			t.Errorf("read %s: %v", target, err)
		}
	}
	for _, lines := range []any{0, 201, -1, 2.5, "20", nil} {
		if err := desk.Post(ctx, "peek", map[string]any{"id": "offline/cc-00000001", "lines": lines}, nil); code(err) != "bad_request" {
			t.Errorf("invalid lines %v: %v", lines, err)
		}
	}
	waitFor(t, "older machine to connect", func() bool {
		_, err := desk.Peek(ctx, agentapi.PeekRequest{ID: "other/cc-00000001"})
		return code(err) == "unsupported"
	})
	requiretest.Equal(t, code(desk.Keys(ctx, agentapi.KeysRequest{ID: "other/cc-00000001", Key: "enter"})), "unsupported")

	caller := Caller{"acme", sdk.ToolCaller{Name: "ops", ReplyTo: me, Machines: []string{"box"}, Starts: true, ByName: true}}
	call := func(c Caller, tool string, args string) (string, error) {
		return o.server.CallTool(ctx, c, tool, json.RawMessage(args))
	}
	param := `{"id":"box/cc-00000001","key":"escape"}`
	if s, err := call(caller, "peek_pane", param); err != nil || !strings.HasPrefix(s, "screen of") {
		t.Fatal(s, err)
	}
	if _, err := call(caller, "send_keys", param); err != nil {
		t.Fatal(err)
	}
	if s, err := call(caller, "start_agent", `{"machine":"box","harness":"claude","name":"Test Agent","prompt":"work"}`); err != nil || !strings.Contains(s, "update available") || strings.Contains(s, "%991") {
		t.Fatal(s, err)
	}
	caller.Starts = false
	if _, err := call(caller, "send_keys", param); err == nil {
		t.Fatal("keys without start identity")
	}
	caller.Machines = []string{"other"}
	if _, err := call(caller, "peek_pane", param); err == nil {
		t.Fatal("read outside machine grant")
	}
	box.mu.Lock()
	defer box.mu.Unlock()
	requiretest.That(t, len(box.pressed) == 2 && box.pressed[0].Origin.Machine == "desk" && box.pressed[1].Origin.Agent == me, "pressed: %+v", box.pressed)
}

func TestKeysOnlyGrantCannotListSessions(t *testing.T) {
	o := staffedOrg(t)
	ops := o.create(t, o.c, hireapi.Settings{Name: "ops", Deny: []string{"start_agent", "stop_agent"}})
	const id = "box/cc-00000001"
	box := &paneMachine{fakeMachine: &fakeMachine{name: "box", agents: []agentapi.Agent{{ID: id, Role: agentapi.RoleMain, Status: "idle"}}}}
	o.joinAs("box", local.Shared{Machine: "box", Local: box, All: true, AllowStart: []string{ops}})
	waitFor(t, "the shared agent", func() bool {
		for _, a := range o.server.agents("acme") {
			if a.ID == id {
				return true
			}
		}
		return false
	})
	tell(t, o.c, ops, `call send_keys {"id":"box/cc-00000001","key":"escape"}`)
	said(t, o.c, ops, "Sent escape to "+id)
	tell(t, o.c, ops, "sessions on box")
	if got := said(t, o.c, ops, "tool list_sessions:"); !strings.Contains(got, "ops cannot start or stop agents") {
		t.Fatalf("keys-only list_sessions: %q", got)
	}
}
