package orgserver

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
)

// A personal hire's conversation is its person's to read: from the machines they added and in the
// console signed in as them. Nobody else reads it, by any route; the org's hires are read as before.
func TestAPersonalHireIsReadOnlyByItsPerson(t *testing.T) {
	l, _, _, laptop, desk := staffedLab(t)
	ctx := context.Background()
	bob, ops := hireapi.Machine("robbie"), hireapi.Machine("ops")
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

// Another hire does not read a personal hire's conversation through its tools either.
func TestAPersonalHireIsNotReadByAnotherHire(t *testing.T) {
	o := staffedOrg(t)
	o.people(t)
	ops := o.ops(t)
	ada := o.create(t, o.c, hireapi.Settings{Name: "ada", People: "org"})
	tell(t, o.c, ops, `call read_agent {"id":"`+ada+`"}`)
	if got := said(t, o.c, ops, "tool read_agent:"); !strings.Contains(got, "only they read its conversation") {
		t.Fatalf("the org's agent reading Ada's own: %q, want it refused", got)
	}
}
