package orgserver

import (
	"context"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core/pool"
)

// People are listed beside agents: each with their names, the machines they added, and the agents on them.
func TestPeopleOwnAgents(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "laptop", agents: []pool.Agent{agent("laptop", "cc-00000001", "/work/api", "main", "", "2026-11-17T12:00:00Z")}}, pool.AcceptOrg)
	l.add(l.invite(l.bob), &fakeMachine{name: "bobbox", agents: []pool.Agent{agent("bobbox", "cx-00000002", "/work/web", "main", "", "2026-11-17T11:00:00Z")}}, pool.AcceptOrg)
	waitFor(t, "both machines to report", func() bool { a, _ := laptop.List(ctx, pool.Selector{}); return len(a) == 2 })

	people, err := laptop.People(ctx, pool.PeopleRequest{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]pool.Person{}
	for _, p := range people {
		got[p.Name] = p
	}
	a, b := got["Ada Lovelace"], got["Bob"]
	if !a.You || strings.Join(a.Machines, ",") != "laptop" || len(a.Agents) != 1 || a.Agents[0].ID != "laptop/cc-00000001" || a.Handle != "ada" {
		t.Fatalf("Ada = %+v", a)
	}
	if b.You || len(b.Agents) != 1 || b.Agents[0].ID != "bobbox/cx-00000002" || b.Handle != "bob" {
		t.Fatalf("Bob = %+v", b)
	}

	// Each agent in a list says whose it is.
	list, err := laptop.List(ctx, pool.Selector{})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range list {
		want := map[string]string{"laptop": "Ada Lovelace", "bobbox": "Bob"}[row.Machine]
		if row.Owner == nil || row.Owner.Name != want || !pool.IsPersonID(row.Owner.ID) {
			t.Fatalf("%s's owner = %+v, want %s", row.ID, row.Owner, want)
		}
	}

	// One person, by what people call them.
	for _, name := range []string{"me", "ada", "Ada", "ada@example.com", "ada lovelace"} {
		one, err := laptop.People(ctx, pool.PeopleRequest{Person: name})
		if err != nil || len(one) != 1 || one[0].Name != "Ada Lovelace" {
			t.Fatalf("person %q = %+v, %v", name, one, err)
		}
	}
	if _, err := laptop.People(ctx, pool.PeopleRequest{Person: "carol"}); code(err) != "not_found" {
		t.Fatalf("nobody's name: %v", err)
	}
}

// A name is tried as each kind of name across everyone, the first kind that names someone deciding, so one
// person's full name is never taken for another's first name; a kind that names several is refused.
func TestAPersonIsFoundByTheirName(t *testing.T) {
	people := []pool.Person{
		{ID: "u_1", Name: "Sam Okafor", Email: "sam@acme.dev"},
		{ID: "u_2", Name: "Sam", Email: "s@acme.dev", You: true},
		{ID: "u_3", Name: "Jo Park", Email: "jo@acme.dev"},
		{ID: "u_4", Name: "Jo Price", Email: "jp@acme.dev"},
	}
	for name, want := range map[string]string{
		"sam": "u_2", "Sam Okafor": "u_1", "sam okafor": "u_1", "me": "u_2", "sam@acme.dev": "u_1", "u_3": "u_3", "jo price": "u_4",
	} {
		if p, err := findPerson("acme", people, name); err != nil || p.ID != want {
			t.Errorf("%q = %s, %v; want %s", name, p.ID, err, want)
		}
	}
	for name, want := range map[string]string{"jo": "bad_request", "price": "not_found", "": "bad_request"} {
		if _, err := findPerson("acme", people, name); code(err) != want {
			t.Errorf("%q: %v, want %s", name, err, want)
		}
	}
}
