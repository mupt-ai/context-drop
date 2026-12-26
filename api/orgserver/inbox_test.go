package orgserver

import (
	"context"
	"encoding/json"
	"net/http"
	"path"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/inbox"
	"contextdrop.dev/context-drop/internal/pool"
)

// appCall is an app's call to the API with a person's key.
func appCall(t *testing.T, base, method, path, key string, in, out any) int {
	t.Helper()
	var body strings.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = *strings.NewReader(string(b))
	}
	req, _ := http.NewRequest(method, base+"/v1/lab/api/"+path, &body)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if out != nil {
		_ = json.NewDecoder(res.Body).Decode(out)
	}
	return res.StatusCode
}

type inboxPage struct {
	Messages []inbox.Message `json:"messages"`
	Next     int64           `json:"next"`
}

// A person with an API key is reached over the API too: once they prefer it, a message an agent sends to their
// ID waits in their inbox, which their app reads with the key, and what the app answers reaches that agent as
// its next prompt, from them. A key reads only its person's inbox and only while it is live and they are in
// the org; with no key left, the API stops reaching them and their messages go the other way.
func TestAPersonIsReachedOverTheAPIByTheirOwnApp(t *testing.T) {
	chat := &reachExt{fakeExt: newFakeExt("chat", "TeamChat"), reaches: map[string]string{"ada@example.com": "ada.l"}}
	l := newLab(t, chat, &inbox.Ext{})
	ctx := context.Background()
	desk := &fakeMachine{name: "laptop", agents: []pool.Agent{agent("laptop", "cc-00000001", "/work/api", "main", "", "2026-12-14T12:00:00Z")}}
	laptop := l.add(l.invite(l.ada), desk, pool.AcceptOrg)
	bobbox := l.add(l.invite(l.bob), &fakeMachine{name: "bobbox"}, pool.AcceptOrg)
	waitFor(t, "the agent to be listed", func() bool { a, _ := laptop.List(ctx, pool.Selector{}); return len(a) == 1 })
	adaID, bobID := l.ada.me().User.ID, l.bob.me().User.ID
	base := l.srv.URL

	// Without a key the API reaches nobody, and a send straight to it is refused.
	if via, _ := firstWay(t, laptop, adaID); via != "chat" {
		t.Fatalf("Ada before a key: %s first", via)
	}
	if _, err := laptop.Send(ctx, pool.SendRequest{To: inbox.Target(adaID), Text: "hi"}); code(err) != "not_found" {
		t.Fatalf("send to the API of someone with no key: %v", err)
	}

	// Ada makes a key from her machine; the API is one more way to reach her, after the one she linked first.
	k, err := laptop.CreatePersonKey(ctx, "phone")
	if err != nil || !strings.HasPrefix(k.Key, "cdpk_"+k.ID+"_") || k.Label != "phone" {
		t.Fatalf("create key = %+v, %v", k, err)
	}
	if _, err := laptop.CreatePersonKey(ctx, "Phone"); code(err) != "bad_request" {
		t.Fatalf("a second key with the same label: %v", err)
	}
	people, err := laptop.People(ctx, pool.PeopleRequest{Person: adaID})
	if err != nil || len(people[0].Reach) != 2 || people[0].Reach[1].Via != "api" || people[0].Reach[1].Title != "API" || people[0].Reach[1].Handle != "phone" {
		t.Fatalf("Ada's ways = %+v, %v", people, err)
	}

	// She prefers it: an agent's message to her ID waits in her inbox, not on chat.
	if p, err := laptop.Prefer(ctx, pool.PreferRequest{Person: "me", Via: "api"}); err != nil || p.Reach[0].Via != "api" {
		t.Fatalf("prefer the API = %+v, %v", p, err)
	}
	if _, err := laptop.Send(ctx, pool.SendRequest{To: adaID, Text: "the deploy needs your approval", Agent: "cc-00000001"}); err != nil {
		t.Fatalf("send to Ada: %v", err)
	}
	if got := chat.sends(); got != "" {
		t.Fatalf("chat got %q", got)
	}
	var page inboxPage
	if status := appCall(t, base, "GET", "messages?after=0", k.Key, nil, &page); status != http.StatusOK || len(page.Messages) != 1 {
		t.Fatalf("Ada's app reads = %d %+v", status, page)
	}
	m := page.Messages[0]
	if m.Text != "the deploy needs your approval" || m.Agent != "laptop/cc-00000001" || m.Seq != 1 || page.Next != 1 {
		t.Fatalf("the message = %+v", m)
	}
	if status := appCall(t, base, "GET", "messages?after=1", k.Key, nil, &page); status != http.StatusOK || len(page.Messages) != 0 || page.Next != 1 {
		t.Fatalf("reading after it = %d %+v", status, page)
	}

	// Her app answers it: the agent that sent it gets the answer, from her, with how to reply.
	if status := appCall(t, base, "POST", "messages/"+m.ID+"/reply", k.Key, map[string]string{"text": "approved"}, nil); status != http.StatusOK {
		t.Fatalf("answer: %d", status)
	}
	desk.mu.Lock()
	last := desk.sent[len(desk.sent)-1]
	desk.mu.Unlock()
	if last.ID != "cc-00000001" || !strings.Contains(last.Text, "Ada Lovelace answered your message over the API (phone)") ||
		!strings.Contains(last.Text, "approved") || !strings.Contains(last.Text, "cdrop reply "+adaID) {
		t.Fatalf("the agent got %+v", last)
	}

	// A message nobody waits on, as from a terminal, takes no answer; a message not in her inbox is not found.
	if _, err := laptop.Send(ctx, pool.SendRequest{To: adaID, Text: "fyi"}); err != nil {
		t.Fatal(err)
	}
	appCall(t, base, "GET", "messages?after=1", k.Key, nil, &page)
	if len(page.Messages) != 1 || page.Messages[0].Agent != "" {
		t.Fatalf("the second message = %+v", page)
	}
	if status := appCall(t, base, "POST", "messages/"+page.Messages[0].ID+"/reply", k.Key, map[string]string{"text": "ok"}, nil); status != http.StatusBadRequest {
		t.Fatalf("answering a message nobody waits on: %d", status)
	}

	// Bob's key reads his inbox alone, answers none of Ada's messages, and revokes none of her keys.
	bk, err := bobbox.CreatePersonKey(ctx, "laptop")
	if err != nil {
		t.Fatal(err)
	}
	if status := appCall(t, base, "GET", "messages", bk.Key, nil, &page); status != http.StatusOK || len(page.Messages) != 0 {
		t.Fatalf("Bob's app reads = %d %+v", status, page)
	}
	if status := appCall(t, base, "POST", "messages/"+m.ID+"/reply", bk.Key, map[string]string{"text": "approved"}, nil); status != http.StatusNotFound {
		t.Fatalf("Bob answering Ada's message: %d", status)
	}
	if _, err := bobbox.RevokePersonKey(ctx, k.ID); code(err) != "not_found" {
		t.Fatalf("Bob revoking Ada's key: %v", err)
	}
	if keys, err := bobbox.PersonKeys(ctx); err != nil || len(keys) != 1 || keys[0].ID != bk.ID {
		t.Fatalf("Bob's keys = %+v, %v", keys, err)
	}

	// A wrong secret, a key of no one, and no key are refused alike.
	for _, bad := range []string{strings.TrimSuffix(k.Key, k.Key[len(k.Key)-4:]) + "AAAA", "cdpk_0000000000000000_x", ""} {
		if status := appCall(t, base, "GET", "messages", bad, nil, nil); status != http.StatusUnauthorized {
			t.Fatalf("key %q: %d", bad, status)
		}
	}

	// Bob leaves the org's people: his key stops working, and stays stopped when he joins again, when a key
	// he makes reads a new inbox, without what came for him before.
	if _, err := laptop.Send(ctx, pool.SendRequest{To: inbox.Target(bobID), Text: "before you left"}); err != nil {
		t.Fatalf("send to Bob's API: %v", err)
	}
	if status := l.ada.call("DELETE", "people/"+bobID+"?org=lab", true, nil, nil); status != http.StatusNoContent {
		t.Fatalf("remove Bob: %d", status)
	}
	if status := appCall(t, base, "GET", "messages", bk.Key, nil, nil); status != http.StatusUnauthorized {
		t.Fatalf("a removed person's key: %d", status)
	}
	var link struct {
		URL string `json:"url"`
	}
	l.ada.call("POST", "people/invite?org=lab", true, nil, &link)
	if status := l.bob.call("POST", "join/"+path.Base(link.URL), true, nil, nil); status != http.StatusOK {
		t.Fatalf("Bob joining again: %d", status)
	}
	if status := appCall(t, base, "GET", "messages", bk.Key, nil, nil); status != http.StatusUnauthorized {
		t.Fatalf("the key of a person who left, once they joined again: %d", status)
	}
	if _, err := laptop.Send(ctx, pool.SendRequest{To: inbox.Target(bobID), Text: "hi"}); code(err) != "not_found" {
		t.Fatalf("send to the API of someone whose keys are from before they joined: %v", err)
	}
	bobbox2 := l.add(l.invite(l.bob), &fakeMachine{name: "bobbox2"}, pool.AcceptOrg)
	if keys, err := bobbox2.PersonKeys(ctx); err != nil || len(keys) != 0 {
		t.Fatalf("Bob's keys once he joined again = %+v, %v", keys, err)
	}
	bk2, err := bobbox2.CreatePersonKey(ctx, "laptop")
	if err != nil {
		t.Fatalf("Bob's new key with his old label: %v", err)
	}
	if status := appCall(t, base, "GET", "messages", bk2.Key, nil, &page); status != http.StatusOK || len(page.Messages) != 0 {
		t.Fatalf("Bob's new inbox = %d %+v", status, page)
	}

	// Ada revokes her key, by label: it stops at once, the API no longer reaches her, and her messages take chat,
	// her choice standing for a key she makes later, whose inbox starts empty.
	if gone, err := laptop.RevokePersonKey(ctx, "PHONE"); err != nil || gone.ID != k.ID {
		t.Fatalf("revoke = %+v, %v", gone, err)
	}
	if status := appCall(t, base, "GET", "messages", k.Key, nil, nil); status != http.StatusUnauthorized {
		t.Fatalf("a revoked key: %d", status)
	}
	if via, prefer := firstWay(t, laptop, adaID); via != "chat" || prefer != "api" {
		t.Fatalf("Ada after revoking: %s first, prefers %q", via, prefer)
	}
	if _, err := laptop.Send(ctx, pool.SendRequest{To: adaID, Text: "still there?"}); err != nil || chat.sends() != "chat:ada.l still there?" {
		t.Fatalf("send after revoking: %q, %v", chat.sends(), err)
	}
	k2, err := laptop.CreatePersonKey(ctx, "phone")
	if err != nil {
		t.Fatal(err)
	}
	if status := appCall(t, base, "GET", "messages", k2.Key, nil, &page); status != http.StatusOK || len(page.Messages) != 0 {
		t.Fatalf("a new key's inbox = %d %+v", status, page)
	}
}

// firstWay is the way a message to a person goes first, and the way they prefer.
func firstWay(t *testing.T, d daemon, id string) (string, string) {
	t.Helper()
	people, err := d.People(context.Background(), pool.PeopleRequest{Person: id})
	if err != nil || len(people) != 1 || len(people[0].Reach) == 0 {
		t.Fatalf("people %s = %+v, %v", id, people, err)
	}
	return people[0].Reach[0].Via, people[0].Prefer
}
