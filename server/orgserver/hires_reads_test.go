package orgserver

import (
	"context"
	"net/http"
	"testing"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/core/requiretest"
)

// A personal hire's conversation is its person's to read: from the machines they added and in the
// console signed in as them. Nobody else reads it, by any route; the org's hires are read as before.
func TestAPersonalHireIsReadOnlyByItsPerson(t *testing.T) {
	l, _, _, laptop, desk := staffedLab(t)
	ctx := context.Background()
	bob, ops := hireapi.Machine("robbie"), hireapi.Machine("ops")
	tell(t, desk.Client, bob, "placeholder note")
	waitFor(t, "bob to take Bob's message", func() bool { return handledOnce(desk.Client, bob, "placeholder note") })

	if _, err := laptop.Read(ctx, bob, pool.ReadOptions{}); code(err) != "forbidden" {
		t.Fatalf("Ada's machine reading Bob's own agent: %v, want it refused", err)
	}
	read := func(b *browser, id string) int {
		return b.call("POST", "read?org=lab", true, map[string]string{"id": id}, nil)
	}
	requiretest.Equal(t, read(l.ada, bob), http.StatusForbidden)
	requiretest.Equal(t, read(l.bob, bob), http.StatusOK)
	for _, c := range []pool.Client{laptop.Client, desk.Client} {
		_, err := c.Read(ctx, ops, pool.ReadOptions{})
		requiretest.NoError(t, err)
	}
	for _, b := range []*browser{l.ada, l.bob} {
		requiretest.Equal(t, read(b, ops), http.StatusOK)
	}
}

// Another hire does not read a personal hire's conversation through its tools either.
func TestAPersonalHireIsNotReadByAnotherHire(t *testing.T) {
	o := staffedOrg(t)
	o.people(t)
	ops := o.ops(t)
	ada := o.create(t, o.c, hireapi.Settings{Name: "ada", People: "org"})
	tell(t, o.c, ops, `call read_agent {"id":"`+ada+`"}`)
	requiretest.Contains(t, said(t, o.c, ops, "tool read_agent:"), "only they read its conversation")
}
