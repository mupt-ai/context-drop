package orgserver

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/persistent"
	"contextdrop.dev/context-drop/internal/pool"
)

// A personal persistent agent's conversation is its person's to read: from the machines they added and in the
// console signed in as them. Nobody else reads it, by any route; the org's persistent agents are read as before.
func TestAPersonalPersistentAgentIsReadOnlyByItsPerson(t *testing.T) {
	l, _, _, laptop, desk := staffedLab(t)
	ctx := context.Background()
	bob, ops := persistent.AgentID("lab", "bob"), persistent.AgentID("lab", "ops")
	if _, err := desk.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: bob}, Text: "placeholder note"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "bob to take Bob's message", func() bool { return handledOnce(desk.Client, bob, "placeholder note") })

	if _, err := laptop.Read(ctx, bob, pool.ReadOptions{}); code(err) != "forbidden" {
		t.Fatalf("Ada's machine reading Bob's own agent: %v, want it refused", err)
	}
	read := func(b *browser, id string) int {
		return b.call("POST", "read?org=lab", true, map[string]string{"id": id}, nil)
	}
	if got := read(l.ada, bob); got != http.StatusForbidden {
		t.Fatalf("Ada reading Bob's own agent in the console: %d, want 403", got)
	}
	if got := read(l.bob, bob); got != http.StatusOK {
		t.Fatalf("Bob reading his own agent in the console: %d", got)
	}
	for _, c := range []pool.Client{laptop.Client, desk.Client} {
		if _, err := c.Read(ctx, ops, pool.ReadOptions{}); err != nil {
			t.Fatalf("reading the org's agent: %v", err)
		}
	}
	for _, b := range []*browser{l.ada, l.bob} {
		if got := read(b, ops); got != http.StatusOK {
			t.Fatalf("reading the org's agent in the console: %d", got)
		}
	}
}

// Through the org's tools, a personal persistent agent's conversation is read only by its person's callers. A
// message to it from anyone else it takes is delivered, and its answer is not read back to them.
func TestAPersonalPersistentAgentIsReadThroughToolsOnlyByItsPerson(t *testing.T) {
	o := staffedOrg(t)
	o.people(t)
	ops := o.ops(t)
	ada := o.create(t, o.c, persistent.Settings{Name: "ada", Personal: true, People: "org"})
	ctx := context.Background()
	args := func(v map[string]any) json.RawMessage { raw, _ := json.Marshal(v); return raw }
	connector := func(user, name string) Caller {
		return Caller{Org: "acme", Name: "Claude", UserID: user, For: name, Access: AccessSend}
	}

	tell(t, o.c, ops, `call read_agent {"id":"`+ada+`"}`)
	if got := said(t, o.c, ops, "tool read_agent:"); !strings.Contains(got, "only they read its conversation") {
		t.Fatalf("the org's agent reading Ada's own: %q, want it refused", got)
	}
	if _, _, err := o.server.CallTool(ctx, connector("u_bob", "Bob"), "read_agent", args(map[string]any{"id": ada})); err == nil || !strings.Contains(err.Error(), "only they read") {
		t.Fatalf("Bob's connector reading Ada's own agent: %v, want it refused", err)
	}
	if _, _, err := o.server.CallTool(ctx, connector("u_ada", "Ada"), "read_agent", args(map[string]any{"id": ada})); err != nil {
		t.Fatalf("Ada's connector reading her own agent: %v", err)
	}

	text, _, err := o.server.CallTool(ctx, connector("u_bob", "Bob"), "send_to_agent", args(map[string]any{"id": ada, "text": "placeholder request", "wait_seconds": 5}))
	if err != nil || !strings.Contains(text, "Delivered to "+ada) || !strings.Contains(text, "not yours to read") || strings.Contains(text, "handled:") {
		t.Fatalf("Bob's connector messaging Ada's own agent: %q, %v", text, err)
	}
	waitFor(t, "Ada's agent to take Bob's message", func() bool { return handledOnce(o.c, ada, "placeholder request") })
}
