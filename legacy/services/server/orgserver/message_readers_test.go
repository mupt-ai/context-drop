package orgserver

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

// What a person sent or was sent is read by them alone, and what a hire said when it was one person's by that person
// alone, however it is asked for: another member, an owner of the org among them, a machine, and a hire see
// only what agents said to each other.
func TestAMessageIsReadOnlyByWhoItIsFor(t *testing.T) {
	l := newLab(t, &hiresExt{fakeExt: newFakeExt("hires", "Hires")})
	ctx := context.Background()
	desk := &fakeMachine{name: "desk", agents: []agentapi.Agent{agent("desk", "cc-00000001", "/app", agentapi.RoleMain, "", ""), agent("desk", "cx-00000002", "/app", agentapi.RoleMain, "", "")}}
	c := l.add(l.invite(l.bob), desk, agentapi.AcceptOrg)
	waitFor(t, "the agents", func() bool { a, _ := c.List(ctx, agentapi.Selector{}); return len(a) == 2 })
	bob := l.bob.me().User.ID
	send := func(to, text string) {
		t.Helper()
		if _, err := c.Send(ctx, agentapi.SendRequest{To: to, Text: text, Agent: "cc-00000001"}); err != nil {
			t.Fatal(err)
		}
	}
	send("desk/cx-00000002", "secret-public")
	send("bob", "secret-to-bob")
	if code := l.bob.call("POST", "messages?org=lab", true, map[string]string{"to": "desk/cc-00000001", "text": "secret-from-bob"}, nil); code != http.StatusOK {
		t.Fatalf("Bob writes to an agent: %d", code)
	}
	describe := l.server.members("lab")
	toOps := Message{Kind: kindSend, From: describe("desk/cc-00000001"), To: describe("agent-ops/pi-00000001"), Text: "secret-to-ops", Batch: "b1", BatchSize: 1}
	if _, err := insertMessage(l.server.store.db, "lab", toOps, bob, ""); err != nil {
		t.Fatal(err)
	}

	// Even the former owner's private hire traffic stays out of history.
	for _, b := range []*browser{l.ada, l.bob} {
		var page messagesPage
		path := "messages?org=lab&scope=agents&conv=" + conversationID(toOps.From.ID, "desk/cx-00000002")
		if code := b.call("GET", path, true, nil, &page); code != http.StatusOK || len(page.Messages) != 1 || page.Messages[0].Text != "secret-public" {
			t.Fatalf("agent history: %d %+v", code, page)
		}
		for _, route := range []string{"conversations?", "messages/search?q=secret&", "messages/" + page.Messages[0].ID + "?"} {
			var raw json.RawMessage
			if code := b.call("GET", route+"org=lab&scope=agents", true, nil, &raw); code != 200 || !strings.Contains(string(raw), "secret-public") || strings.Contains(string(raw), "secret-to-") || strings.Contains(string(raw), "secret-from-") {
				t.Fatalf("%s: %d %s", route, code, raw)
			}
		}
		for _, route := range []string{"messages/batches/b1?", "messages?conv=" + conversationID(bob, toOps.From.ID) + "&"} {
			var hidden messagesPage
			if code := b.call("GET", route+"org=lab&scope=agents", true, nil, &hidden); code != 200 || len(hidden.Messages) != 0 {
				t.Fatalf("%s: %d %+v", route, code, hidden)
			}
		}
	}
	if code := l.bob.call("GET", "messages?org=outside&scope=agents", true, nil, nil); code != http.StatusForbidden {
		t.Fatalf("outside org: %d", code)
	}
	tool := func(args string) string {
		out, err := l.server.CallTool(ctx, Caller{"lab", sdk.ToolCaller{Name: "ops", ReplyTo: "agent-ops/pi-00000001", Requester: bob}}, "agent_messages", json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	// everything is all a console session can get at, by each way there is to get at it.
	everything := func(b *browser) string {
		var out strings.Builder
		get := func(path string, v any) {
			t.Helper()
			var raw json.RawMessage
			if code := b.call("GET", path, true, nil, &raw); code != http.StatusOK && code != http.StatusNotFound {
				t.Fatalf("%s: %d", path, code)
			}
			out.Write(raw)
			if v != nil {
				_ = json.Unmarshal(raw, v)
			}
		}
		rows, err := l.server.store.db.Query(`SELECT id, conv FROM messages`)
		if err != nil {
			t.Fatal(err)
		}
		var ids [][2]string
		for rows.Next() {
			var m [2]string
			_ = rows.Scan(&m[0], &m[1])
			ids = append(ids, m)
		}
		rows.Close()
		get("conversations?org=lab", nil)
		get("messages?org=lab", nil)
		get("messages/search?org=lab&q=secret", nil)
		get("messages/batches/b1?org=lab", nil)
		for _, m := range ids {
			get("messages/"+m[0]+"?org=lab", nil)
			get("messages?org=lab&conv="+m[1], nil)
		}
		return out.String()
	}
	private, _, _, err := l.server.store.Messages("lab", bob, "", messageWindow{limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(private)
	for who, got := range map[string]struct {
		read string
		mine bool
	}{
		"Bob's original inbox and history": {string(raw), true},
		"Bob's web chat":                   {everything(l.bob), false},
		"Ada, who owns the org":            {everything(l.ada), false},
		"a hire Bob asks":                  {tool(`{}`) + tool(`{"query":"secret"}`), false},
		"Ada's key (ask as API)":           {inbox(t, l, l.makeKeyTo(l.ada, "app", canStart).Key), false},
	} {
		for _, text := range []string{"secret-to-bob", "secret-to-ops"} {
			if strings.Contains(got.read, text) != got.mine {
				t.Errorf("%s reads %s: %t, want %t", who, text, !got.mine, got.mine)
			}
		}
	}
	// Bob's web DM to a coding agent is kept in Bob's own web chat and history, never in Ada's or agent messages.
	if !strings.Contains(everything(l.bob), "secret-from-bob") || !strings.Contains(string(raw), "secret-from-bob") {
		t.Error("Bob's coding agent DM missing from Bob's web chat or history")
	}
	if strings.Contains(everything(l.ada), "secret-public") || strings.Contains(everything(l.ada), "secret-from-bob") {
		t.Error("agent chatter or Bob's coding agent DM entered Ada's web chat")
	}

	// Who writes to whom is told the same way.
	graph := func(key string) (out struct {
		Conversations []apiConversation `json:"conversations"`
	}) {
		l.get(key, "/v1/messages/graph", &out)
		return out
	}
	mine, others := graph(l.makeKey(l.bob, "graph").Key), graph(l.makeKey(l.ada, "graph").Key)
	var machine agentapi.ConversationsResult
	if err := c.Post(ctx, "conversations", agentapi.ConversationsRequest{}, &machine); err != nil || len(others.Conversations) != 1 || len(machine.Conversations) != 1 || len(mine.Conversations) != 1 {
		t.Errorf("conversations: Bob's key %+v, Ada's %+v, a machine %+v, %v", mine, others, machine, err)
	}

	for range messagePage {
		send("desk/cx-00000002", "later")
	}
	var recent, earlier messagesPage
	path := "messages?org=lab&scope=agents"
	if code := l.ada.call("GET", path, true, nil, &recent); code != http.StatusOK || !recent.Older || len(recent.Messages) != messagePage {
		t.Fatalf("recent: %d, %d messages, older=%t", code, len(recent.Messages), recent.Older)
	}
	if code := l.ada.call("GET", path+"&before="+recent.Messages[0].ID, true, nil, &earlier); code != http.StatusOK || earlier.Older || len(earlier.Messages) != 1 || earlier.Messages[0].Text != "secret-public" {
		t.Fatalf("earlier: %d %+v", code, earlier)
	}
}

func inbox(t *testing.T, l lab, key string) string {
	t.Helper()
	var raw json.RawMessage
	if code, _ := l.get(key, "/v1/messages?to=me", &raw); code != http.StatusOK {
		t.Fatalf("inbox: %d", code)
	}
	return string(raw)
}

// On a server with no sign-in a machine's console session reads what agents said, and nobody's own messages.
func TestAMachinesConsoleReadsNobodysMessages(t *testing.T) {
	o, laptop, _, b := messagesOrg(t)
	if err := o.server.store.AddPerson("acme", "u_someone"); err != nil {
		t.Fatal(err)
	}
	if _, err := o.server.store.db.Exec(`INSERT INTO users VALUES ('u_someone', 'some@one.dev', 'Some One', '')`); err != nil {
		t.Fatal(err)
	}
	if _, err := laptop.Send(context.Background(), agentapi.SendRequest{To: "u_someone", Text: "secret", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	var list conversationsPage
	if b.call("GET", "conversations", true, nil, &list); list.Total != 0 {
		t.Fatalf("a machine's session reads %+v", list)
	}
}

// A person's app reads what is sent to them with their key, oldest first; reading on from a message says they
// have it. What it answers is a person's own words, to whoever sent the message.
func TestAPersonReadsAndAnswersWithTheirKey(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	l.server.MessagesKept = 0 // a server that keeps none still keeps what someone has yet to read
	desk := &fakeMachine{name: "desk", agents: []agentapi.Agent{agent("desk", "cc-00000001", "/app", agentapi.RoleMain, "", "")}}
	c := l.add(l.invite(l.bob), desk, agentapi.AcceptOrg)
	waitFor(t, "the agent", func() bool { a, _ := c.List(ctx, agentapi.Selector{}); return len(a) == 1 })
	for _, text := range []string{"one", "two"} {
		res, err := c.Send(ctx, agentapi.SendRequest{To: "ada", Text: text, Agent: "cc-00000001"})
		if err != nil || res.Results[0].Delivered || res.Results[0].Reason != "Ada Lovelace has not set up notifications" || res.Results[0].Message == "" {
			t.Fatalf("send to someone notified nowhere: %+v, %v", res, err)
		}
	}
	key := l.makeKeyTo(l.ada, "app", canMessage).Key
	read := func(query string) (out struct {
		Messages []Message `json:"messages"`
		More     bool      `json:"more"`
	}) {
		t.Helper()
		if code, _ := l.get(key, "/v1/messages?to=me"+query, &out); code != http.StatusOK {
			t.Fatalf("inbox%s: %d", query, code)
		}
		return out
	}
	first := read("&limit=1")
	if len(first.Messages) != 1 || first.Messages[0].Text != "one" || !first.More || first.Messages[0].Human {
		t.Fatalf("the inbox = %+v", first)
	}
	if next := read("&after=" + first.Messages[0].ID); len(next.Messages) != 1 || next.Messages[0].Text != "two" {
		t.Fatalf("after the first = %+v", next)
	}
	if err := l.server.store.sweepMessages(0); err != nil {
		t.Fatal(err)
	}
	if n, _ := l.server.store.Unread("lab", l.ada.me().User.ID); n != 1 {
		t.Errorf("after the sweep %d are left, want the one not read", n)
	}

	two := read("").Messages[0].ID
	if status, _, _ := l.do(key, "POST", "/v1/messages/"+two+"/reply", map[string]string{"text": "ship it"}); status != http.StatusOK {
		t.Fatalf("answer: %d", status)
	}
	got := desk.sent[len(desk.sent)-1]
	if got.Text != "ship it" || got.From != "Ada Lovelace" || got.ReplyTo != "ada" || !got.Origin.Human {
		t.Errorf("the agent got %+v, from %+v", got, got.Origin)
	}
	// Nobody answers a message that was not sent to them.
	if status, _, _ := l.do(l.makeKeyTo(l.bob, "app", canMessage).Key, "POST", "/v1/messages/"+two+"/reply", map[string]string{"text": "no"}); status != http.StatusNotFound {
		t.Errorf("Bob answers Ada's message: %d", status)
	}
}

// Only a person's own words arrive as a person's: not what a machine sends, for whoever is at its terminal, nor
// an agent, whatever name they give.
func TestOnlyAPersonIsHuman(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	desk := &fakeMachine{name: "desk", agents: []agentapi.Agent{agent("desk", "cc-00000001", "/app", agentapi.RoleMain, "", ""), agent("desk", "cc-00000002", "/app", agentapi.RoleMain, "", "")}}
	c := l.add(l.invite(l.ada), desk, agentapi.AcceptOrg)
	waitFor(t, "the agents", func() bool { a, _ := c.List(ctx, agentapi.Selector{}); return len(a) == 2 })
	const to = "desk/cc-00000001"
	human := func(what string, want bool) {
		t.Helper()
		if got := desk.sent[len(desk.sent)-1]; got.Origin.Human != want {
			t.Errorf("%s: human is %t: %+v", what, got.Origin.Human, got)
		}
	}
	for what, req := range map[string]agentapi.SendRequest{"a machine": {To: to, Text: "hi", From: "Ada Lovelace"}, "an agent": {To: to, Text: "hi", Agent: "cc-00000002"}} {
		if _, err := c.Send(ctx, req); err != nil {
			t.Fatal(err)
		}
		human(what, false)
	}
	if perr := (host{s: l.server, ext: "chat"}).Deliver(sdk.WithRequester(ctx, l.ada.me().User.ID), "lab", to, "hi", "Ada on Chat"); perr != nil {
		t.Fatal(perr)
	}
	human("an extension that names someone who linked no account there", false)
	l.ada.call("POST", "messages?org=lab", true, map[string]string{"to": to, "text": "hi"}, nil)
	human("a person in the console", true)
	l.do(l.makeKeyTo(l.ada, "app", canMessage).Key, "POST", "/v1/messages", map[string]string{"to": to, "text": "hi"})
	human("a person's key", true)
}
