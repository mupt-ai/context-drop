package orgserver

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/require"

	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
)

// A personal hire's conversation is its person's to read: from the machines they added and in the
// console signed in as them. Nobody else reads it, by any route; the org's hires are read as before.
func TestAPersonalHireIsReadOnlyByItsPerson(t *testing.T) {
	l, _, _, laptop, desk := staffedLab(t)
	ctx := context.Background()
	bob, ops := hires.Machine("bob"), hires.Machine("ops")
	tell(t, desk.Client, bob, "placeholder note")
	waitFor(t, "bob to take Bob's message", func() bool { return handledOnce(desk.Client, bob, "placeholder note") })

	if _, err := laptop.Read(ctx, bob, pool.ReadOptions{}); code(err) != "forbidden" {
		t.Fatalf("Ada's machine reading Bob's own agent: %v, want it refused", err)
	}
	read := func(b *browser, id string) int {
		return b.call("POST", "read?org=lab", true, map[string]string{"id": id}, nil)
	}
	require.Equal(t, read(l.ada, bob), http.StatusForbidden)
	require.Equal(t, read(l.bob, bob), http.StatusOK)
	for _, c := range []pool.Client{laptop.Client, desk.Client} {
		_, err := c.Read(ctx, ops, pool.ReadOptions{})
		require.NoError(t, err)
	}
	for _, b := range []*browser{l.ada, l.bob} {
		require.Equal(t, read(b, ops), http.StatusOK)
	}
}

// Through the org's tools, a personal hire's conversation is read only by its person's callers. A
// message to it from anyone else it takes is delivered, and its answer is not read back to them.
func TestAPersonalHireIsReadThroughToolsOnlyByItsPerson(t *testing.T) {
	o := staffedOrg(t)
	o.people(t)
	ops := o.ops(t)
	ada := o.create(t, o.c, hires.Settings{Name: "ada", People: "org"})
	ctx := context.Background()
	args := func(v map[string]any) json.RawMessage { raw, _ := json.Marshal(v); return raw }
	connector := func(user, name string) Caller {
		return Caller{Org: "acme", Name: "Claude", UserID: user, For: name, Access: AccessSend}
	}

	tell(t, o.c, ops, `call read_agent {"id":"`+ada+`"}`)
	require.Contains(t, said(t, o.c, ops, "tool read_agent:"), "only they read its conversation")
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
	waitFor(t, "Ada's agent to take Bob's message", func() bool { return fixtureHandledOnce(t, o.org, "acme", ada, "placeholder request") })
}
