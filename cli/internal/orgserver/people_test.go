package orgserver

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/mods"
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
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []extensionapi.Contact
	for _, p := range people {
		if h, ok := e.reaches[p.Email]; ok {
			out = append(out, extensionapi.Contact{UserID: p.UserID, Target: e.name + ":" + h, Handle: h, Linked: true})
		}
	}
	return out
}

// stopReaching makes the extension no longer reach the person with this email.
func (e *reachExt) stopReaching(email string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.reaches, email)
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

// People are listed beside agents: each with their ID and name, the machines they added, the agents on them,
// and how the org's extensions reach them; a message to a person, by their ID, goes the way that reaches them.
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
	if !a.You || strings.Join(a.Machines, ",") != "laptop" || len(a.Agents) != 1 || a.Agents[0].ID != "laptop/cc-00000001" ||
		len(a.Reach) != 1 || a.Reach[0].Target != "chat:ada.l" || a.Reach[0].Title != "TeamChat" {
		t.Fatalf("Ada = %+v", a)
	}
	if b.You || len(b.Agents) != 1 || b.Agents[0].ID != "bobbox/cx-00000002" || len(b.Reach) != 0 {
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

	// A message to a person, by their ID, goes the way that reaches them, and says it went to them.
	res, err := laptop.Send(ctx, pool.SendRequest{To: a.ID, Text: "the deploy needs your approval"})
	if err != nil || len(res.Results) != 1 || res.Results[0].ID != a.ID || !res.Results[0].Delivered {
		t.Fatalf("send to Ada = %+v, %v", res, err)
	}
	if got := ext.sends(); got != "chat:ada.l the deploy needs your approval" {
		t.Fatalf("sent = %q", got)
	}
	// Someone nothing reaches is told of, and nothing is sent.
	if _, err := laptop.Send(ctx, pool.SendRequest{To: b.ID, Text: "hello"}); code(err) != "not_found" || !strings.Contains(err.Error(), "Bob") {
		t.Fatalf("send to Bob: %v", err)
	}
	if got := ext.sends(); got != "chat:ada.l the deploy needs your approval" {
		t.Fatalf("sent = %q", got)
	}
}

// A mod looks a person up only with list, as it lists people only with it: without it, a send to a person is
// refused before anything about the org's people is said, even with the extension's capability.
func TestAModNeedsListToSendToAPerson(t *testing.T) {
	ext := &reachExt{fakeExt: newFakeExt("chat", "TeamChat"), reaches: map[string]string{"ada@example.com": "ada.l"}}
	l := newLab(t, ext)
	ctx := context.Background()
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, pool.AcceptOrg)
	waitFor(t, "the machine to join", func() bool { _, err := laptop.List(ctx, pool.Selector{}); return err == nil })
	// The mod as the mods service keeps it may use both; each call's grant says what that call may.
	fakeMods := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/orgs/lab/mods":
			_, _ = w.Write([]byte(`[{"name":"pager","description":"Pages","can":["chat","list"],"author":"laptop"}]`))
		case "/v1/orgs/lab/mods/pager":
			_, _ = w.Write([]byte(`{"mod":{"name":"pager","description":"Pages","can":["chat","list"],"author":"laptop"},"source":"src"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(fakeMods.Close)
	const secret = "test-secret"
	l.server.ModsSecret = secret
	l.server.Mods = &mods.HTTPClient{BaseURL: fakeMods.URL, Secret: secret, APIBase: l.srv.URL}
	if err := l.server.store.BeatModInstance("inst-1", false); err != nil {
		t.Fatal(err)
	}
	send := func(call string, can map[string]bool, to string) (int, string) {
		tok, err := mods.SignGrant(secret, mods.Grant{CallID: call, InstanceID: "inst-1", Org: "lab", Mod: "pager", Can: can}, time.Now().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, l.srv.URL+"/v1/lab/send", strings.NewReader(`{"to":"`+to+`","text":"page"}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(body)
	}
	adaID := l.ada.me().User.ID
	for _, to := range []string{adaID, "u_000000000000000000000000", "Ada"} {
		status, body := send("call-1", map[string]bool{"chat": true}, to)
		if status != http.StatusForbidden || !strings.Contains(body, `\"list\"`) || strings.Contains(body, "example.com") || strings.Contains(body, "Lovelace") {
			t.Fatalf("send to %s without list = %d %s", to, status, body)
		}
	}
	if got := ext.sends(); got != "" {
		t.Fatalf("sent without list: %q", got)
	}
	if status, body := send("call-2", map[string]bool{"chat": true, "list": true}, adaID); status != http.StatusOK {
		t.Fatalf("send to Ada with list = %d %s", status, body)
	}
	if got := ext.sends(); got != "chat:ada.l page" {
		t.Fatalf("sent = %q", got)
	}
}

// A person is sent to by their ID, exactly, and only someone in the sender's org: never by a name, which can be
// shared or changed; an ID nobody in the org has, another org's person's included, is refused, and nothing is
// sent. Two people who share a name, or one who is renamed, are each reached by their own ID.
func TestAPersonIsSentToByTheirIDOnly(t *testing.T) {
	ext := &reachExt{fakeExt: newFakeExt("chat", "TeamChat"), reaches: map[string]string{"ada@example.com": "ada.l", "bob@example.com": "bob.b", "mallory@example.com": "mal"}}
	l := newLab(t, ext)
	ctx := context.Background()
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, pool.AcceptOrg)
	waitFor(t, "the machine to join", func() bool { _, err := laptop.List(ctx, pool.Selector{}); return err == nil })
	adaID, bobID := l.ada.me().User.ID, l.bob.me().User.ID
	// Mallory is in another org only.
	m, malloryUser := signInAs(t, l.org, l.p, mallory)
	if code := m.call("POST", "orgs", true, map[string]string{"name": "elsewhere"}, nil); code != http.StatusCreated {
		t.Fatalf("create elsewhere: %d", code)
	}
	// Bob is renamed to Ada's name: the two now share it.
	if _, err := l.server.store.db.Exec(`UPDATE users SET name = ? WHERE id = ?`, "Ada Lovelace", bobID); err != nil {
		t.Fatal(err)
	}
	send := func(to string) error {
		_, err := laptop.Send(ctx, pool.SendRequest{To: to, Text: "hi " + to})
		return err
	}
	for _, id := range []string{adaID, bobID} {
		if err := send(id); err != nil {
			t.Fatalf("send to %s: %v", id, err)
		}
	}
	if got, want := ext.sends(), "chat:ada.l hi "+adaID+"|chat:bob.b hi "+bobID; got != want {
		t.Fatalf("sent = %q, want %q", got, want)
	}
	for to, want := range map[string]string{
		"Ada Lovelace": "bad_request", "ada": "bad_request", "ada@example.com": "bad_request", "me": "bad_request", // names, never guessed at
		malloryUser.ID:               "not_found",   // another org's person
		"u_000000000000000000000000": "not_found",   // nobody's
		strings.ToUpper(adaID):       "bad_request", // an ID is exact
	} {
		if err := send(to); code(err) != want || strings.Contains(err.Error(), "bob@example.com") {
			t.Errorf("send to %q: %v, want %s", to, err, want)
		}
	}
	if got := ext.sends(); strings.Count(got, "|") != 1 {
		t.Fatalf("something more was sent: %q", got)
	}
	// Looking people up by the shared name is refused with each one's ID, to send by.
	if _, err := laptop.People(ctx, pool.PeopleRequest{Person: "Ada Lovelace"}); code(err) != "bad_request" || !strings.Contains(err.Error(), adaID) || !strings.Contains(err.Error(), bobID) {
		t.Fatalf("people Ada Lovelace: %v", err)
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

// Someone reached more than one way chooses the way a message to them goes first, from their machine or the
// console, and an owner chooses it for anyone; a member chooses no one else's. Only a way that reaches them is
// taken, by its extension's name or title. While the way chosen stops reaching them, the others are taken as if
// they had not chosen, and clearing it goes back to the server's order.
func TestAPersonChoosesTheWayAMessageReachesThemFirst(t *testing.T) {
	both := func() map[string]string {
		return map[string]string{"ada@example.com": "ada.l", "bob@example.com": "bob.b"}
	}
	chat := &reachExt{fakeExt: newFakeExt("chat", "TeamChat"), reaches: both()}
	mail := &reachExt{fakeExt: newFakeExt("mail", "Mail"), reaches: both()}
	l := newLab(t, chat, mail)
	ctx := context.Background()
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, pool.AcceptOrg)
	bobbox := l.add(l.invite(l.bob), &fakeMachine{name: "bobbox"}, pool.AcceptOrg)
	waitFor(t, "the machines to join", func() bool { a, err := laptop.List(ctx, pool.Selector{}); return err == nil && a != nil })
	adaID, bobID := l.ada.me().User.ID, l.bob.me().User.ID
	first := func(id string) (string, string) {
		t.Helper()
		people, err := laptop.People(ctx, pool.PeopleRequest{Person: id})
		if err != nil || len(people) != 1 || len(people[0].Reach) == 0 {
			t.Fatalf("people %s = %+v, %v", id, people, err)
		}
		return people[0].Reach[0].Via, people[0].Prefer
	}

	// Nobody chose: the server's order, chat first.
	if via, prefer := first(adaID); via != "chat" || prefer != "" {
		t.Fatalf("Ada before choosing: first %s, prefers %q", via, prefer)
	}

	// Ada chooses Mail for herself, by its title.
	p, err := laptop.Prefer(ctx, pool.PreferRequest{Person: "me", Via: "MAIL"})
	if err != nil || p.ID != adaID || !p.You || p.Prefer != "mail" || p.Reach[0].Target != "mail:ada.l" {
		t.Fatalf("Ada prefers Mail = %+v, %v", p, err)
	}
	if _, err := laptop.Send(ctx, pool.SendRequest{To: adaID, Text: "to ada"}); err != nil || mail.sends() != "mail:ada.l to ada" || chat.sends() != "" {
		t.Fatalf("send to Ada: chat %q, mail %q, %v", chat.sends(), mail.sends(), err)
	}

	// Bob, a member, chooses nobody's but his own, only a way that reaches him, and names people by ID.
	for req, want := range map[pool.PreferRequest]string{
		{Person: adaID, Via: "chat"}:                        "forbidden",
		{Person: "me", Via: "pager"}:                        "bad_request",
		{Person: "Bob", Via: "chat"}:                        "bad_request",
		{Person: "u_000000000000000000000000", Via: "chat"}: "not_found",
	} {
		if _, err := bobbox.Prefer(ctx, req); code(err) != want {
			t.Errorf("Bob's %+v: %v, want %s", req, err, want)
		}
	}
	if _, err := bobbox.Prefer(ctx, pool.PreferRequest{Person: "me", Via: "pager"}); err == nil || !strings.Contains(err.Error(), "chat, mail") {
		t.Fatalf("a way that does not reach Bob says which do: %v", err)
	}
	if via, prefer := first(adaID); via != "mail" || prefer != "mail" {
		t.Fatalf("Ada after Bob tried: first %s, prefers %q", via, prefer)
	}

	// Ada, an owner, chooses for Bob; in the console Bob chooses his own again, and nobody else's.
	if p, err := laptop.Prefer(ctx, pool.PreferRequest{Person: bobID, Via: "mail"}); err != nil || p.You || p.Prefer != "mail" {
		t.Fatalf("Ada chooses Mail for Bob = %+v, %v", p, err)
	}
	if code := l.bob.call("POST", "people/"+adaID+"/prefer?org=lab", true, map[string]string{"via": "chat"}, nil); code != http.StatusForbidden {
		t.Fatalf("Bob choosing Ada's way in the console: %d", code)
	}
	if code := l.bob.call("POST", "people/"+bobID+"/prefer?org=lab", true, map[string]string{"via": "chat"}, nil); code != http.StatusOK {
		t.Fatalf("Bob choosing his own way in the console: %d", code)
	}
	var state struct {
		Reach map[string][]pool.Reach `json:"reach"`
	}
	if code := l.bob.call("GET", "state?org=lab", true, nil, &state); code != http.StatusOK {
		t.Fatalf("state: %d", code)
	}
	if r := state.Reach[bobID]; len(r) != 2 || r[0].Via != "chat" {
		t.Fatalf("the console's reach for Bob = %+v", r)
	}
	if r := state.Reach[adaID]; len(r) != 2 || r[0].Via != "mail" {
		t.Fatalf("the console's reach for Ada = %+v", r)
	}

	// Mail stops reaching Ada: a message to her takes chat, and her choice stands for when it reaches her again.
	mail.stopReaching("ada@example.com")
	if _, err := laptop.Send(ctx, pool.SendRequest{To: adaID, Text: "still there?"}); err != nil || chat.sends() != "chat:ada.l still there?" {
		t.Fatalf("send to Ada once Mail stops reaching her: chat %q, %v", chat.sends(), err)
	}
	if via, prefer := first(adaID); via != "chat" || prefer != "mail" {
		t.Fatalf("Ada once Mail stops reaching her: first %s, prefers %q", via, prefer)
	}

	// Clearing goes back to the server's order.
	if p, err := laptop.Prefer(ctx, pool.PreferRequest{Person: bobID}); err != nil || p.Prefer != "" || p.Reach[0].Via != "chat" {
		t.Fatalf("clearing Bob's choice = %+v, %v", p, err)
	}
}
