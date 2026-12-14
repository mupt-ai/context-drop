package orgserver

import (
	"context"
	"strings"
	"sync"
	"testing"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// reachExt reaches the people whose email it was told of, at chat:NAME, and keeps what was sent where.
type reachExt struct {
	*fakeExt
	reaches map[string]string // email -> handle
	mu      sync.Mutex
	sent    []string
}

func (e *reachExt) Contacts(_ context.Context, _ string, people []extensionapi.PersonInfo) []extensionapi.Contact {
	var out []extensionapi.Contact
	for _, p := range people {
		if h, ok := e.reaches[p.Email]; ok {
			out = append(out, extensionapi.Contact{UserID: p.UserID, Target: "chat:" + h, Handle: h, Linked: true})
		}
	}
	return out
}

func (e *reachExt) sends() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return strings.Join(e.sent, "|")
}

func (e *reachExt) Send(_ context.Context, _ extensionapi.Caller, target, text, _, _ string) (extensionapi.SendResult, *extensionapi.Error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sent = append(e.sent, target+" "+text)
	return extensionapi.SendResult{ID: target, Delivered: true}, nil
}

// People are listed beside agents: each with an address, the machines they added, the agents on them, and
// how the org's extensions reach them; a message to an address goes the way that reaches them.
func TestPeopleOwnAgentsAndAreReachedByAddress(t *testing.T) {
	ext := &reachExt{fakeExt: newFakeExt("chat", "TeamChat"), reaches: map[string]string{"ada@example.com": "ada.l"}}
	l := newLab(t, ext)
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
	if a.Address != "person:ada" || !a.You || strings.Join(a.Machines, ",") != "laptop" || len(a.Agents) != 1 || a.Agents[0].ID != "laptop/cc-00000001" ||
		len(a.Reach) != 1 || a.Reach[0].Target != "chat:ada.l" || a.Reach[0].Title != "TeamChat" {
		t.Fatalf("Ada = %+v", a)
	}
	if b.Address != "person:bob" || b.You || len(b.Agents) != 1 || b.Agents[0].ID != "bobbox/cx-00000002" || len(b.Reach) != 0 {
		t.Fatalf("Bob = %+v", b)
	}

	// Each agent in a list says whose it is.
	list, err := laptop.List(ctx, pool.Selector{})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range list {
		want := map[string]string{"laptop": "person:ada", "bobbox": "person:bob"}[row.Machine]
		if row.Owner == nil || row.Owner.Address != want {
			t.Fatalf("%s's owner = %+v, want %s", row.ID, row.Owner, want)
		}
	}

	// One person, by what people call them.
	for _, name := range []string{"me", "ada", "Ada", "ada@example.com", "person:ada", "ada lovelace"} {
		one, err := laptop.People(ctx, pool.PeopleRequest{Person: name})
		if err != nil || len(one) != 1 || one[0].Name != "Ada Lovelace" {
			t.Fatalf("person %q = %+v, %v", name, one, err)
		}
	}
	if _, err := laptop.People(ctx, pool.PeopleRequest{Person: "carol"}); code(err) != "not_found" {
		t.Fatalf("nobody's name: %v", err)
	}

	// A message to an address goes the way that reaches them, and says it went to them.
	res, err := laptop.Send(ctx, pool.SendRequest{To: "person:ada", Text: "the deploy needs your approval"})
	if err != nil || len(res.Results) != 1 || res.Results[0].ID != "person:ada" || !res.Results[0].Delivered {
		t.Fatalf("send to Ada = %+v, %v", res, err)
	}
	if got := ext.sends(); got != "chat:ada.l the deploy needs your approval" {
		t.Fatalf("sent = %q", got)
	}
	// Someone nothing reaches is told of, and nothing is sent.
	if _, err := laptop.Send(ctx, pool.SendRequest{To: "person:bob", Text: "hello"}); code(err) != "not_found" || !strings.Contains(err.Error(), "Bob") {
		t.Fatalf("send to Bob: %v", err)
	}
	if got := ext.sends(); got != "chat:ada.l the deploy needs your approval" {
		t.Fatalf("sent = %q", got)
	}
}

// Two people whose emails share a name are each addressed by their user ID, never one for both.
func TestAddressesNeverShareAHandle(t *testing.T) {
	got := addressed([]Person{
		{User: User{ID: "u_1", Email: "sam@one.com"}},
		{User: User{ID: "u_2", Email: "sam@two.com"}},
		{User: User{ID: "u_3", Email: "Jo.Doe+cd@x.com"}},
	})
	if got["u_1"].addr != "person:u_1" || got["u_2"].addr != "person:u_2" || got["u_3"].addr != "person:jo.doe-cd" {
		t.Fatalf("addresses = %+v", got)
	}
}

// An address is only ever its own person's, whoever else's name it is too; a bare name goes by the kind of
// name that names someone first, and one that names several is refused.
func TestAnAddressIsNeverAnotherPersonsName(t *testing.T) {
	people := []pool.Person{
		{ID: "u_1", Address: "person:s", Name: "Sam", Email: "s@acme.dev", You: true},
		{ID: "u_2", Address: "person:sam", Name: "Sam Okafor", Email: "sam@acme.dev"},
		{ID: "u_3", Address: "person:jo", Name: "Jo Park", Email: "jo@acme.dev"},
		{ID: "u_4", Address: "person:jp", Name: "Jo Price", Email: "jp@acme.dev"},
	}
	for name, want := range map[string]string{
		"person:sam": "u_2", "sam": "u_2", "Sam Okafor": "u_2", "person:s": "u_1", "me": "u_1", "s@acme.dev": "u_1", "person:u_3": "u_3", "jo": "u_3",
	} {
		if p, err := findPerson("acme", people, name); err != nil || p.ID != want {
			t.Errorf("%q = %s, %v; want %s", name, p.ID, err, want)
		}
	}
	for name, want := range map[string]string{"person:me": "not_found", "person:Sam Okafor": "not_found", "Jo Price": "", "price": "not_found"} {
		_, err := findPerson("acme", people, name)
		if code(err) != want && !(want == "" && err == nil) {
			t.Errorf("%q: %v, want %q", name, err, want)
		}
	}
	// A first name two people share names neither.
	people[3].Name = "Jo"
	people[2].Address = "person:park"
	if _, err := findPerson("acme", people[2:], "jo"); err != nil {
		t.Errorf("full name Jo: %v", err)
	}
	people[3].Name = "Jo Price"
	if _, err := findPerson("acme", people[2:], "jo"); code(err) != "bad_request" {
		t.Errorf("shared first name: %v", err)
	}
}
