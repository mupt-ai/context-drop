package orgserver

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/server/orgserver/logintest"
)

// hiresExt has one hire, ops, that keeps its history to its owner.
type hiresExt struct {
	*fakeExt
	owner string
}

func (e *hiresExt) Address(_, address string) (string, bool, *sdk.Error) {
	if !pool.IsAgentAddress(address) {
		return "", false, nil
	}
	if address != "agent-ops" {
		return "", true, sdk.Errorf("not_found", "no agent %s", address)
	}
	return "agent-ops/pi-00000001", true, nil
}
func (e *hiresExt) AgentOwners(string) map[string]string {
	return map[string]string{"agent-ops": e.owner}
}
func (e *hiresExt) KeyTo(sdk.WebCaller, string) error { return nil }
func (e *hiresExt) KeyRevoked(string, string)         {}
func (e *hiresExt) PrivateTo(_, machine string) (string, error) {
	if machine != "agent-ops" {
		return "", nil
	}
	return e.owner, nil
}

// A handle comes from an email, is one person's, and is never a word that means something else or a hire's name.
func TestAHandleIsMadeFromAnEmailAndNobodyElses(t *testing.T) {
	l := newLab(t, &hiresExt{fakeExt: newFakeExt("hires", "Hires")})
	join := func(who logintest.Person) {
		_, u := signInAs(t, l.org, l.p, who)
		if err := l.server.store.AddPerson("lab", u.ID); err != nil {
			t.Fatal(err)
		}
	}
	for i, email := range []string{"ada@elsewhere.com", "Me@example.com", "ops@example.com", "agent@example.com", "J.R._O'Neil+x@example.com"} {
		join(logintest.Person{ID: fmt.Sprint(2000 + i), Email: email, Name: email, Verified: true})
	}
	got := map[string]string{}
	st := l.state(l.ada)
	for _, p := range st.People {
		got[p.Email] = st.Handles[p.ID]
	}
	for email, want := range map[string]string{"ada@example.com": "ada", "bob@example.com": "bob", "ada@elsewhere.com": "ada-2", "me@example.com": "me-2",
		"ops@example.com": "ops-2", "agent@example.com": "person", "j.r._o'neil+x@example.com": "j-r-o-neil-x"} {
		if got[email] != want {
			t.Errorf("%s goes by %q, want %q", email, got[email], want)
		}
	}

	// Bob takes another, which must be free too.
	for name, want := range map[string]int{"robert": http.StatusNoContent, "ada": http.StatusConflict, "ops": http.StatusBadRequest, "all": http.StatusBadRequest,
		"agent-x": http.StatusBadRequest, "cc-00000001": http.StatusBadRequest, "Bob!": http.StatusBadRequest} {
		if code := l.bob.call("PUT", "handle?org=lab", true, map[string]string{"name": name}, nil); code != want {
			t.Errorf("Bob takes %q: %d, want %d", name, code, want)
		}
	}
	if st := l.state(l.bob); st.Handles[l.bob.me().User.ID] != "robert" {
		t.Errorf("Bob goes by %q", st.Handles[l.bob.me().User.ID])
	}
}

// A message to a group goes to each member but its sender, each with a result, and one that cannot be reached
// does not stop the others. An agent keeps its place in one as it goes on to another session.
func TestAGroupIsSentToMemberByMember(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	desk := &fakeMachine{name: "desk"}
	run := func(session string) {
		a := agent("desk", session, "/app", pool.RoleMain, "", "")
		a.Process = "42"
		desk.run(a)
	}
	run("cc-00000001")
	c := l.add(l.invite(l.ada), desk, pool.AcceptOrg)
	away := l.add(l.invite(l.ada), &fakeMachine{name: "away", agents: []pool.Agent{agent("away", "cc-00000009", "/app", pool.RoleMain, "", "")}}, pool.AcceptNone)
	waitFor(t, "the agents", func() bool { a, _ := c.List(ctx, pool.Selector{}); return len(a) == 2 })

	put := func(b *browser, name string, members ...string) int {
		return b.call("PUT", "groups/"+name+"?org=lab", true, map[string]any{"members": members}, nil)
	}
	if code := put(l.bob, "eng", "ada", "me", "desk/cc-00000001", "away/cc-00000009"); code != http.StatusOK {
		t.Fatalf("make a group: %d", code)
	}
	for name, members := range map[string][]string{"ada": {"bob"}, "all": {"bob"}, "nobody": {"carol"}, "empty": nil} {
		if code := put(l.bob, name, members...); code == http.StatusOK {
			t.Errorf("made a group %s of %v", name, members)
		}
	}
	// Neither a machine nor an agent on it makes one.
	if err := c.Post(ctx, "groups/x", map[string]any{"members": []string{"ada"}}, nil); err == nil {
		t.Error("a machine made a group")
	}

	run("cc-00000002")
	waitFor(t, "the agent's next session", func() bool {
		a, _ := c.List(ctx, pool.Selector{Machine: "desk"})
		return len(a) == 1 && a[0].ID == "desk/cc-00000002"
	})
	res, err := away.Send(ctx, pool.SendRequest{To: "eng", Text: "standup", Agent: "cc-00000009"})
	if err != nil || len(res.Results) != 3 {
		t.Fatalf("send to the group: %+v, %v", res, err)
	}
	if desk.sentCount() != 1 || desk.sent[0].ID != "cc-00000002" {
		t.Errorf("the agent got %+v", desk.sent)
	}
	res, err = c.Send(ctx, pool.SendRequest{To: "eng", Text: "and you?", Agent: "cc-00000002"})
	if err != nil || len(res.Results) != 3 {
		t.Fatalf("send to the group: %+v, %v", res, err)
	}
	for _, r := range res.Results {
		if refused := r.Error != nil; refused != (r.ID == "away/cc-00000009") {
			t.Errorf("result = %+v", r)
		}
	}

	// Someone who leaves the org is in no group of it, goes by no name, and is notified nowhere.
	bob := l.bob.me().User.ID
	if _, err := l.server.store.addLink("lab", bob, channelApp, "", "", "phone"); err != nil {
		t.Fatal(err)
	}
	key := l.makeKey(l.bob, "phone").Key
	if code := l.ada.call("DELETE", "people/"+bob+"?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatalf("remove Bob: %d", code)
	}
	groups, _ := l.server.store.Groups("lab")
	name, _ := l.server.store.named("lab", "bob")
	var links int
	_ = l.server.store.db.QueryRow(`SELECT count(*) FROM links`).Scan(&links)
	if len(groups) != 1 || slices.Contains(groups[0].Members, bob) || name != "" || links != 0 {
		t.Errorf("after Bob left: groups %+v, name %q, %d links", groups, name, links)
	}
	if code, _ := l.get(key, "/v1/messages?to=me", nil); code != http.StatusUnauthorized {
		t.Errorf("Bob's key after he left: %d", code)
	}
	if code := l.ada.call("DELETE", "groups/eng?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Errorf("delete the group: %d", code)
	}
	if _, err := c.Send(ctx, pool.SendRequest{To: "eng", Text: "anyone?"}); code(err) != "not_found" {
		t.Errorf("send to a deleted group: %v", err)
	}
}
