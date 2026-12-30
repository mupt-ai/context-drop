package orgserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/mods"
)

// accountExt reaches people's accounts at NAME:ACCOUNT, and keeps what was sent where. One it is told is
// closed takes nothing.
type accountExt struct {
	*fakeExt
	mu        sync.Mutex
	sent      []string
	recipient string
	closed    string
}

func (e *accountExt) Send(_ context.Context, caller sdk.Caller, target, text, _, _ string) (sdk.SendResult, *sdk.Error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if target == e.closed {
		return sdk.SendResult{}, sdk.Errorf("not_found", "that account is closed")
	}
	e.recipient = caller.Recipient
	e.sent = append(e.sent, target+" "+text)
	return sdk.SendResult{ID: target, Delivered: true, Via: e.name}, nil
}

func (e *accountExt) last() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.sent) == 0 {
		return ""
	}
	return e.sent[len(e.sent)-1]
}

var reachedLink = regexp.MustCompile(`/reached/(\S+)`)

// account adds an account at ext to a person's links, as signing in there does, and returns the token its test
// message carries.
func (l lab) account(b *browser, ext *accountExt, address string) (token string) {
	l.t.Helper()
	r := httptest.NewRequest("GET", l.srv.URL, nil)
	if err := (host{s: l.server, ext: ext.name}).LinkAccount(r, "lab", b.me().User.ID, address, address); err != nil {
		l.t.Fatal(err)
	}
	m := reachedLink.FindStringSubmatch(ext.last())
	if m == nil || !strings.HasPrefix(ext.last(), address+" ") {
		l.t.Fatalf("the test message = %q", ext.last())
	}
	return m[1]
}

func (l lab) links(b *browser) (out []Link) {
	l.t.Helper()
	var page struct {
		Links []Link `json:"links"`
	}
	if code := b.call("GET", "links?org=lab", true, nil, &page); code != http.StatusOK {
		l.t.Fatalf("links: %d", code)
	}
	return page.Links
}

// An account is a person's once they open its test message signed in: once, themselves, and by saying so, not by
// something fetching the link. Whoever proves it next has it instead.
func TestAnAccountIsLinkedByOpeningItsTestMessage(t *testing.T) {
	chat := &accountExt{fakeExt: newFakeExt("chat", "TeamChat")}
	l := newLab(t, chat)
	h := host{s: l.server, ext: "chat"}
	ada, bob := l.ada.me().User.ID, l.bob.me().User.ID
	token := l.account(l.ada, chat, "chat:ada")

	open := func(b *browser, token string) int { return b.call("POST", "reached/"+token, true, nil, nil) }
	if res, err := http.Get(l.srv.URL + "/reached/" + token); err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("the page: %v, %v", res, err)
	}
	if got := h.LinkedPerson("lab", "chat:ada"); got != "" {
		t.Fatalf("looking at the page linked the account to %s", got)
	}
	if code := open(l.bob, token); code != http.StatusGone {
		t.Fatalf("Bob opens Ada's: %d", code)
	}
	if code := open(newBrowser(t, l.srv.URL), token); code != http.StatusUnauthorized {
		t.Fatalf("nobody signed in opens it: %d", code)
	}
	if code := open(l.ada, token); code != http.StatusOK || h.LinkedPerson("lab", "chat:ada") != ada {
		t.Fatalf("Ada opens it: %d, linked to %q", code, h.LinkedPerson("lab", "chat:ada"))
	}
	if code := open(l.ada, token); code != http.StatusGone {
		t.Fatalf("Ada opens it again: %d", code)
	}
	expired := l.account(l.bob, chat, "chat:ada")
	if _, err := l.server.store.db.Exec(`UPDATE links SET token_expires = 1`); err != nil {
		t.Fatal(err)
	}
	if code := open(l.bob, expired); code != http.StatusGone {
		t.Fatalf("a link from an hour ago: %d", code)
	}
	if code := open(l.bob, l.account(l.bob, chat, "chat:ada")); code != http.StatusOK || h.LinkedPerson("lab", "chat:ada") != bob || len(l.links(l.ada)) != 0 {
		t.Fatalf("Bob proves the account is his: %d, linked to %q", code, h.LinkedPerson("lab", "chat:ada"))
	}
	// What is said from it is Bob's own words from then on, in the org's messages as in the agent's prompt.
	desk := &fakeMachine{name: "desk", agents: []pool.Agent{agent("desk", "cc-00000001", "/app", pool.RoleMain, "", "")}}
	c := l.add(l.invite(l.ada), desk, pool.AcceptOrg)
	waitFor(t, "the agent", func() bool { a, _ := c.List(context.Background(), pool.Selector{}); return len(a) == 1 })
	ctx := sdk.WithWords(sdk.WithRequester(context.Background(), h.LinkedPerson("lab", "chat:ada")), "ship it")
	if perr := h.Deliver(ctx, "lab", "desk/cc-00000001", "TeamChat message from Bob: ship it", "Bob on TeamChat"); perr != nil {
		t.Fatal(perr)
	}
	var page messagesPage
	if l.bob.call("GET", "messages?org=lab", true, nil, &page); len(page.Messages) != 0 {
		t.Errorf("linked-account message appeared in web chat: %+v", page.Messages)
	}
	kept, _, _, err := l.server.store.Messages("lab", bob, "", messageWindow{limit: 10})
	if err != nil || len(kept) != 1 || kept[0].Text != "ship it" || !kept[0].Human || kept[0].From.ID != bob {
		t.Errorf("kept = %+v, %v", kept, err)
	}
	if got := desk.sent[0]; !got.Origin.Human || got.Text != "TeamChat message from Bob: ship it" {
		t.Errorf("the agent got %+v", got)
	}
}

// Two people who prove one account at the same moment both get an answer, and one of them has it.
func TestTwoProveAnAccountAtOnce(t *testing.T) {
	chat := &accountExt{fakeExt: newFakeExt("chat", "TeamChat")}
	l := newLab(t, chat)
	people := []*browser{l.ada, l.bob}
	for range 20 {
		tokens := []string{l.account(l.ada, chat, "chat:shared"), l.account(l.bob, chat, "chat:shared")}
		var wg sync.WaitGroup
		for i, b := range people {
			wg.Go(func() {
				if code := b.call("POST", "reached/"+tokens[i], true, nil, nil); code != http.StatusOK && code != http.StatusGone {
					t.Errorf("proving it: %d", code)
				}
			})
		}
		wg.Wait()
		if n := len(l.links(l.ada)) + len(l.links(l.bob)); n != 1 {
			t.Fatalf("%d people have the account", n)
		}
		if _, err := l.server.store.db.Exec(`DELETE FROM links`); err != nil {
			t.Fatal(err)
		}
	}
}

// Signing in to an account over and over sends its holder only so many test messages, and leaves no link behind.
func TestTestMessagesAreFew(t *testing.T) {
	chat := &accountExt{fakeExt: newFakeExt("chat", "TeamChat")}
	l := newLab(t, chat)
	ada := l.ada.me().User.ID
	link := func() error {
		return host{s: l.server, ext: "chat"}.LinkAccount(httptest.NewRequest("GET", l.srv.URL, nil), "lab", ada, "chat:ada", "Ada")
	}
	for range approvalStarts {
		if err := link(); err != nil {
			t.Fatal(err)
		}
	}
	if err := link(); code(err) != "rate_limited" || len(chat.sent) != approvalStarts || len(l.links(l.ada)) != 0 {
		t.Errorf("one more: %v, %d sent, links %+v", err, len(chat.sent), l.links(l.ada))
	}
	if code := l.ada.call("POST", "links?org=lab", true, map[string]string{"channel": "app"}, nil); code != http.StatusTooManyRequests {
		t.Errorf("another way to be notified: %d", code)
	}
}

// Only a person signed in to the console adds, prefers, and removes how they are notified: an agent, with its
// person's machine credential or a key of theirs, cannot have their messages sent to itself.
func TestOnlyASignedInPersonChangesHowTheyAreNotified(t *testing.T) {
	chat := &accountExt{fakeExt: newFakeExt("chat", "TeamChat")}
	l := newLab(t, chat)
	l.ada.call("POST", "reached/"+l.account(l.ada, chat, "chat:ada"), true, nil, nil)
	link := l.links(l.ada)[0].ID
	m, err := pool.Join(context.Background(), nil, l.srv.URL, l.invite(l.ada), "laptop")
	if err != nil {
		t.Fatal(err)
	}
	key := l.makeKeyTo(l.ada, "app", canManage).Key
	for _, call := range [][2]string{{"GET", "/api/links"}, {"POST", "/api/links"}, {"POST", "/api/links/" + link + "/test"}, {"PUT", "/api/links/" + link + "/prefer"},
		{"DELETE", "/api/links/" + link}, {"POST", "/api/connections/chat/items/account/connect"}, {"POST", "/api/keys"}, {"PUT", "/api/handle"}, {"PUT", "/api/groups/x"}} {
		for _, credential := range []string{m.Credential, key} {
			req, _ := http.NewRequest(call[0], l.srv.URL+call[1]+"?org=lab", strings.NewReader("{}"))
			req.Header.Set("Authorization", "Bearer "+credential)
			req.Header.Set(webHeader, "web")
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s %s with %.4s…: %d", call[0], call[1], credential, res.StatusCode)
			}
		}
	}
	// Nor does one person change another's.
	if code := l.bob.call("DELETE", "links/"+link+"?org=lab", true, nil, nil); code != http.StatusNotFound || len(l.links(l.ada)) != 1 {
		t.Errorf("Bob removes Ada's: %d", code)
	}
}

// Only a verified, permitted link on the preferred channel can notify someone.
func TestAPersonIsNotifiedWhereTheySaid(t *testing.T) {
	chat, mail := &accountExt{fakeExt: newFakeExt("chat", "TeamChat")}, &accountExt{fakeExt: newFakeExt("mail", "Mail")}
	l := newLab(t, chat, mail)
	ctx := context.Background()
	c := l.add(l.invite(l.bob), &fakeMachine{name: "laptop"}, pool.AcceptOrg)
	send := func() pool.SendResult {
		t.Helper()
		res, err := c.Send(ctx, pool.SendRequest{To: "ada", Text: "ready?"})
		if err != nil || len(res.Results) != 1 {
			t.Fatalf("send: %+v, %v", res, err)
		}
		return res.Results[0]
	}
	token := l.account(l.ada, chat, "chat:ada")
	if got := send(); got.Delivered || got.Reason == "" || strings.Contains(chat.last(), "ready?") {
		t.Fatalf("over a link she has not opened: %+v", got)
	}
	l.ada.call("POST", "reached/"+token, true, nil, nil)
	if _, err := l.server.store.db.Exec(`UPDATE links SET created = 1`); err != nil { // before the next, not in the same moment
		t.Fatal(err)
	}
	l.ada.call("POST", "reached/"+l.account(l.ada, mail, "mail:ada"), true, nil, nil)
	if got := send(); !got.Delivered || got.Via != "chat" || chat.last() != "chat:ada ready?" {
		t.Fatalf("over the first: %+v", got)
	}
	links := l.links(l.ada)
	i := slices.IndexFunc(links, func(k Link) bool { return k.Channel == "mail" })
	if code := l.ada.call("PUT", "links/"+links[i].ID+"/prefer?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatalf("prefer Mail: %d", code)
	}
	if got := send(); got.Via != "mail" {
		t.Fatalf("over the one she prefers: %+v", got)
	}
	mail.closed = "mail:ada"
	before := len(chat.sent)
	if got := send(); got.Delivered || got.Message == "" || got.Reason == "" || len(chat.sent) != before {
		t.Fatalf("failed preferred delivery crossed apps or lost the saved message: %+v", got)
	}

	mod := func(can ...string) (pool.SendResponse, *pool.Error) {
		g := &mods.Grant{Org: "lab", Mod: "pager", Can: map[string]bool{}}
		for _, name := range can {
			g.Can[name] = true
		}
		return l.server.sendTo(ctx, l.server.author(nil, caller{org: "lab", mod: g}, "", ""), "ada", Message{Text: "page"}, "")
	}
	if _, perr := mod("chat"); perr == nil || perr.Code != "forbidden" {
		t.Errorf("a mod without send: %v", perr)
	}
	if _, perr := l.server.sendTo(ctx, l.server.author(nil, caller{org: "lab", mod: &mods.Grant{Org: "lab", Mod: "pager", Can: map[string]bool{"send": true}}}, "", ""), " chat:ops ", Message{Text: "page"}, ""); perr == nil || perr.Code != "forbidden" {
		t.Errorf("a mod that was not given TeamChat, to a place there: %v", perr)
	}
	if sent, perr := mod("send"); perr != nil || sent.Results[0].Delivered || strings.Contains(chat.last(), "page") {
		t.Errorf("a mod that was not given TeamChat: %+v, %v", sent, perr)
	}
	if sent, perr := mod("send", "chat"); perr != nil || sent.Results[0].Delivered {
		t.Errorf("a mod bypassed the preferred channel: %+v, %v", sent, perr)
	}
	i = slices.IndexFunc(links, func(k Link) bool { return k.Channel == "chat" })
	if code := l.ada.call("PUT", "links/"+links[i].ID+"/prefer?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatal(code)
	}
	if sent, perr := mod("send", "chat"); perr != nil || sent.Results[0].Via != "chat" {
		t.Errorf("a mod that was: %+v, %v", sent, perr)
	}
}

// Each level of a key includes those before it. Only an owner makes one that manages the org, and it does so only
// while they are one.
func TestAKeyManagesOnlyWhileItsPersonOwnsTheOrg(t *testing.T) {
	l := newLab(t)
	if code := l.bob.call("POST", "keys?org=lab", true, map[string]string{"label": "ci", "can": canManage}, nil); code != http.StatusForbidden {
		t.Errorf("a member makes a key that manages the org: %d", code)
	}
	key := l.makeKeyTo(l.ada, "ci", canManage).Key
	for role, manages := range map[string]bool{roleOwner: true, roleMember: false} {
		if _, err := l.server.store.db.Exec(`UPDATE org_members SET role = ? WHERE user_id = ?`, role, l.ada.me().User.ID); err != nil {
			t.Fatal(err)
		}
		c, ok, err := l.server.store.apiKey(key)
		if !ok || err != nil || c.may(canManage) != manages || !c.may(canStart) || !c.may(canRead) {
			t.Errorf("as a %s: %+v, %t, %v", role, c, ok, err)
		}
	}
}
