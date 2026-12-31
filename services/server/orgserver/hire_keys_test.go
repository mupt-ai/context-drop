package orgserver

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
	"contextdrop.dev/context-drop/mods/hires/hireapi"
	"contextdrop.dev/context-drop/shared/requiretest"
)

// app is a program with a key to one hire.
type app struct {
	t         *testing.T
	base, key string
}

// hireKey makes a key to a hire in the console.
func (b *browser) hireKey(path, hire, label string) (Key, int) {
	b.t.Helper()
	var k Key
	code := b.call("POST", path+"hire="+hire, true, map[string]string{"label": label}, &k)
	return k, code
}

func (l lab) hireApp(b *browser, hire, label string) (app, Key) {
	l.t.Helper()
	k, code := b.hireKey("keys?org=lab&", hire, label)
	requiretest.Equal(l.t, code, http.StatusCreated)
	return app{l.t, l.srv.URL, k.Key}, k
}

func (a app) call(method, path string, in, out any, header ...string) int {
	a.t.Helper()
	raw, _ := json.Marshal(in)
	req, _ := http.NewRequest(method, a.base+path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+a.key)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	requiretest.NoError(a.t, err)
	defer res.Body.Close()
	if out != nil && res.StatusCode < 300 {
		requiretest.NoError(a.t, json.NewDecoder(res.Body).Decode(out))
	}
	return res.StatusCode
}

type appMessage struct {
	To     string `json:"to,omitempty"`
	Text   string `json:"text"`
	Thread string `json:"thread,omitempty"`
}

// send sends the hire a message, and returns its ID.
func (a app) send(m appMessage) string {
	a.t.Helper()
	var sent agentapi.SendResponse
	requiretest.Equal(a.t, a.call("POST", "/v1/messages", m, &sent), http.StatusOK)
	requiretest.That(a.t, len(sent.Results) == 1 && sent.Results[0].Delivered && sent.Results[0].Message != "", "sent %+v", sent)
	return sent.Results[0].Message
}

func (a app) inbox(query string) []Message {
	a.t.Helper()
	var page struct{ Messages []Message }
	requiretest.Equal(a.t, a.call("GET", "/v1/messages?to=me"+query, nil, &page), http.StatusOK)
	return page.Messages
}

// answers waits for the hire to be done with a message, and returns what it said to it, then the closing message.
func (a app) answers(message string) []Message {
	a.t.Helper()
	var got []Message
	waitFor(a.t, "the hire to be done with "+message, func() bool {
		got = slices.DeleteFunc(a.inbox(""), func(m Message) bool { return m.ReplyTo != message })
		return len(got) > 0 && got[len(got)-1].Kind == kindDone
	})
	return got
}

func said1(t *testing.T, got []Message, text string) {
	t.Helper()
	requiretest.That(t, len(got) == 2 && got[0].Text == text && got[0].Kind == kindSend && got[1].Error == nil, "answers %+v, want %q and the end", got, text)
}

// An app with a key to a hire messages it, and polls for the answer and the end of its message, in its own
// conversation, whatever the server keeps. Sent again under its Idempotency-Key, a message is the same one.
func TestAnAppAndAHireMessageEachOther(t *testing.T) {
	l, _, _, laptop, _ := staffedLab(t)
	a, _ := l.hireApp(l.ada, "ops", "billing")
	b, _ := l.hireApp(l.ada, "ops", "support")

	first := a.send(appMessage{To: "ops", Text: "what shipped?", Thread: "cust-42"})
	got := a.answers(first)
	said1(t, got, "you said: what shipped?")
	requiretest.That(t, got[0].Thread == "cust-42" && got[1].Thread == "cust-42" && !got[0].Human, "the answer is not in the app's conversation: %+v", got)
	requiretest.Equal(t, len(a.inbox("&after="+got[1].ID)), 0)
	var both struct{ Messages []Message }
	requiretest.Equal(t, a.call("GET", "/v1/messages?thread=cust-42", nil, &both), http.StatusOK)
	requiretest.That(t, len(both.Messages) == 3 && both.Messages[0].ID == first && strings.HasPrefix(both.Messages[1].From.ID, hirePrefix), "the conversation: %+v", both.Messages)

	// It names the hire however it likes, or not at all, and answers an answer in the same conversation.
	for _, to := range []string{"", "agent-ops", "OPS", hireOf(t, l.ada, "ops").Agent} {
		said1(t, a.answers(a.send(appMessage{To: to, Text: "hi"})), "you said: hi")
	}
	var answer agentapi.SendResponse
	requiretest.Equal(t, a.call("POST", "/v1/messages/"+got[0].ID+"/reply", appMessage{Text: "thanks"}, &answer), http.StatusOK)
	again := a.answers(answer.Results[0].Message)
	requiretest.Equal(t, again[0].Thread, "cust-42")

	var sent [2]agentapi.SendResponse
	for i := range sent {
		requiretest.Equal(t, a.call("POST", "/v1/messages", appMessage{Text: "once"}, &sent[i], "Idempotency-Key", "k"), http.StatusOK)
	}
	requiretest.That(t, sent[1].Duplicate && sent[1].Results[0].Message == sent[0].Results[0].Message, "sent again: %+v", sent)
	a.answers(sent[0].Results[0].Message)
	requiretest.Equal(t, a.call("POST", "/v1/messages", appMessage{Text: "other"}, nil, "Idempotency-Key", "k"), http.StatusConflict)

	// Nobody else hears of it: not another app of the hire's, by the same thread, nor anyone in the org.
	requiretest.Equal(t, len(b.inbox("")), 0)
	said1(t, b.answers(b.send(appMessage{Text: "hello from b", Thread: "cust-42"})), "you said: hello from b")
	var seen json.RawMessage
	requiretest.Equal(t, l.ada.call("GET", "messages/"+first+"?org=lab", true, nil, nil), http.StatusNotFound)
	for _, path := range []string{"messages", "messages/search?q=shipped", "conversations"} {
		sep := map[bool]string{true: "&", false: "?"}[strings.Contains(path, "?")]
		requiretest.Equal(t, l.ada.call("GET", path+sep+"org=lab", true, nil, &seen), http.StatusOK)
		requiretest.That(t, !strings.Contains(string(seen), "shipped"), "%s shows Ada the app's messages: %s", path, seen)
	}
	res, err := laptop.Read(t.Context(), "agent-ops", agentapi.ReadOptions{All: true})
	requiretest.NoError(t, err)
	raw, _ := json.Marshal(res.Entries)
	requiretest.That(t, !strings.Contains(string(raw), "shipped"), "the hire's transcript shows the app's conversation: %s", raw)

	// Outside an app's message, reply answers nobody.
	ops := hireOf(t, l.ada, "ops").Agent
	tell(t, laptop.Client, ops, "force app: to whoever")
	said(t, laptop.Client, ops, "refused: reply answers only the app")
}

// The hire is told an app is no person, and is given nothing of whoever's key it is: no owner, and nobody to work for.
func TestAnAppSpeaksForNobody(t *testing.T) {
	l, _, _, _, _ := staffedLab(t)
	a, k := l.hireApp(l.ada, "robbie", "billing")
	c, ok, err := l.server.store.apiKey(k.Key)
	requiretest.That(t, ok && err == nil && c.user == "" && c.name == "" && c.only == hireOf(t, l.bob, "robbie").Agent, "the key is %+v, %v", c, err)
	from, err := l.server.keyAuthor(nil, c)
	requiretest.NoError(t, err)
	requiretest.Equal(t, *from.origin("agent-robbie"), agentapi.Origin{APIKey: k.ID})
	requiretest.That(t, !from.human && from.replyTo == "", "an app sends as %+v", from)

	a.answers(a.send(appMessage{Text: "tell desk/cc-00000001: the deploy is done"}))
	entries := scopedEntries(t, l.org, "lab", c.only)
	requiretest.That(t, len(entries) > 0 && strings.Contains(entries[0].Text, `Not from a person in the org but from the app "billing"`), "the hire was told %+v", entries)
}

// A key to a hire does nothing but message that hire and read its answers, whoever made it.
func TestAKeyToAHireReachesNothingElse(t *testing.T) {
	l, _, _, _, _ := staffedLab(t)
	a, _ := l.hireApp(l.ada, "ops", "billing")
	for _, to := range []string{"robbie", "bob", "me", "ada", "#deploys", "laptop/cc-00000001", "nobody", "all"} {
		requiretest.Equal(t, a.call("POST", "/v1/messages", appMessage{To: to, Text: "hi"}, nil), http.StatusForbidden)
	}
	for _, m := range []appMessage{{Text: " "}, {Text: "hi", Thread: "a/b"}, {Text: strings.Repeat("x", maxAPIText+1)}} {
		requiretest.Equal(t, a.call("POST", "/v1/messages", m, nil), http.StatusBadRequest)
	}
	mine := app{t, l.srv.URL, l.makeKeyTo(l.ada, "mine", canMessage).Key}
	requiretest.Equal(t, mine.call("POST", "/v1/messages", appMessage{To: "ops", Text: "hi", Thread: "t"}, nil), http.StatusBadRequest)
	for _, path := range []string{"/v1/machines", "/v1/members", "/v1/members/ops/events", "/v1/messages/graph", "/v1/approvals", "/v1/hires", "/v1/org"} {
		requiretest.Equal(t, a.call("GET", path, nil, nil), http.StatusForbidden)
	}
	for _, more := range []map[string]any{{"label": "x", "can": canStart}, {"label": "x", "can": canManage}, {"label": "x", "can": canRead}, {"label": "x", "approve": true}} {
		requiretest.Equal(t, l.ada.call("POST", "keys?org=lab&hire=ops", true, more, nil), http.StatusBadRequest)
	}
}

// An owner makes, sees, and revokes the keys to a hire, and nobody else does. A hire each sender pays for
// has none.
func TestAnOwnerMakesAHiresKeys(t *testing.T) {
	l, _, _, _, _ := staffedLab(t)
	_, ops := l.hireApp(l.ada, "ops", "billing")
	_, code := l.bob.hireKey("keys?org=lab&", "ops", "x")
	requiretest.Equal(t, code, http.StatusForbidden)
	requiretest.Equal(t, l.bob.call("GET", "keys?org=lab&hire=ops", true, nil, nil), http.StatusForbidden)
	requiretest.Equal(t, l.bob.call("DELETE", "keys/"+ops.ID+"?org=lab&hire=ops", true, nil, nil), http.StatusForbidden)
	_, code = l.ada.hireKey("keys?org=lab&", "nobody", "x")
	requiretest.Equal(t, code, http.StatusNotFound)
	// A hire's keys are its own, not among whoever made them's, where they are neither listed nor revoked.
	var page struct{ Keys []Key }
	requiretest.Equal(t, l.ada.call("GET", "keys?org=lab", true, nil, &page), http.StatusOK)
	requiretest.Equal(t, len(page.Keys), 0)
	l.ada.call("DELETE", "keys/"+ops.ID+"?org=lab", true, nil, nil)
	requiretest.Equal(t, l.ada.call("GET", "keys?org=lab&hire=ops", true, nil, &page), http.StatusOK)
	requiretest.That(t, len(page.Keys) == 1 && page.Keys[0].ID == ops.ID && page.Keys[0].Key == "", "ops's keys %+v", page.Keys)

	paid, _, _ := senderPlanLab(t)
	_, code = paid.ada.hireKey("keys?org=lab&", "team", "x")
	requiretest.Equal(t, code, http.StatusBadRequest)
}

// On a server without sign-in, the console is a machine's, and makes keys to the org's hires, but none of its own.
func TestAMachinesConsoleMakesKeysToHires(t *testing.T) {
	o := staffedOrg(t)
	o.ops(t)
	b := o.console(o.c)
	k, code := b.hireKey("keys?", "ops", "billing")
	requiretest.Equal(t, code, http.StatusCreated)
	a := app{t, o.srv.URL, k.Key}
	said1(t, a.answers(a.send(appMessage{Text: "hi"})), "you said: hi")
	requiretest.Equal(t, b.call("POST", "keys", true, map[string]string{"label": "x"}, nil), http.StatusForbidden)
}

// A revoked key stops its message in progress, since the hire's computer is reached without the server, and what its
// app was told goes with it. The hire goes on with the next message.
func TestRevokingAKeyStopsItsMessageInProgress(t *testing.T) {
	ext, w := steeringAgents(t)
	ext.TurnTimeout = time.Hour // only the revocation ends the stalled message
	o := staffedOrg(t, ext)
	agent := o.ops(t)
	b := o.console(o.c)
	k, _ := b.hireKey("keys?", "ops", "terminal")
	a := app{t, o.srv.URL, k.Key}
	stalledOn(t, w, func() { a.send(appMessage{Text: "stall once"}) })
	turn := w.Given()[0]
	tool := app{t, o.srv.URL, turn.Token}
	call := map[string]any{"tool": "members", "turn": turn.ID, "scope": turn.Scope}
	requiretest.Equal(t, tool.call("POST", "/v1/acme/agents/tool", call, nil), http.StatusOK)
	requiretest.Equal(t, b.call("DELETE", "keys/"+k.ID+"?hire=ops", true, nil, nil), http.StatusNoContent)
	requiretest.Equal(t, tool.call("POST", "/v1/acme/agents/tool", call, nil), http.StatusForbidden)
	tell(t, o.c, agent, "are you free?")
	waitFor(t, "the hire to answer the next message", func() bool { return handledOnce(o.c, agent, "are you free?") })
	requiretest.Equal(t, a.call("GET", "/v1/messages?to=me", nil, nil), http.StatusUnauthorized)
	requiretest.That(t, !slices.ContainsFunc(scopedEntries(t, o.org, "acme", agent), func(e scopedEntry) bool { return e.Scope == turn.Scope && e.Role != "user" }), "the revoked key's message ran on")
	requiretest.Equal(t, keptFor(t, o.org, k.ID), 0)
}

// keptFor is how many messages an app sent or got, and receipts of them, are left.
func keptFor(t *testing.T, o *org, key string) (n int) {
	t.Helper()
	requiretest.NoError(t, o.server.store.db.QueryRow(`SELECT (SELECT count(*) FROM messages WHERE ? IN (sender, recipient)) + (SELECT count(*) FROM keys WHERE id = ?)
		+ (SELECT count(*) FROM message_receipts WHERE message <> '' AND message NOT IN (SELECT id FROM messages))`, key, key).Scan(&n))
	return n
}

// A hire takes its keys with it, and what their apps were told: one made again under its name has none. So does a
// person who leaves the org take the keys they made.
func TestKeysToAHireGoWithItAndWithWhoeverMadeThem(t *testing.T) {
	l, _, _, _, desk := staffedLab(t)
	role := func(role string) {
		requiretest.Equal(t, l.ada.call("POST", "people/"+l.bob.me().User.ID+"/role?org=lab", true, map[string]string{"role": role}, nil), http.StatusNoContent)
	}
	role("owner")
	a, k := l.hireApp(l.bob, "robbie", "billing")
	a.answers(a.send(appMessage{Text: "hi"}))
	l.approved(t, desk.Client, "agents/remove", map[string]string{"name": "robbie"})
	requiretest.Equal(t, keptFor(t, l.org, k.ID), 0)
	l.approved(t, desk.Client, "agents/create", hireapi.Settings{E2BKey: "e2b-test-key", Name: "robbie", Key: "sk-ant-right"})
	requiretest.Equal(t, a.call("POST", "/v1/messages", appMessage{Text: "hi"}, nil), http.StatusUnauthorized)

	b, k2 := l.hireApp(l.bob, "robbie", "again")
	b.answers(b.send(appMessage{Text: "hi"}))
	role("member")
	requiretest.Equal(t, l.ada.call("DELETE", "people/"+l.bob.me().User.ID+"?org=lab", true, nil, nil), http.StatusNoContent)
	requiretest.Equal(t, b.call("GET", "/v1/messages?to=me", nil, nil), http.StatusUnauthorized)
	requiretest.Equal(t, keptFor(t, l.org, k2.ID), 0)
}

// A hire that gives up on an app's message says so, once.
func TestAnAppHearsThatAHireGaveUp(t *testing.T) {
	o := staffedOrg(t)
	o.server.MessagesKept = 0 // what an app has yet to read is kept all the same
	o.ops(t)
	k, _ := o.console(o.c).hireKey("keys?", "ops", "billing")
	a := app{t, o.srv.URL, k.Key}
	got := a.answers(a.send(appMessage{Text: "break"}))
	requiretest.That(t, len(got) == 1 && got[0].Error != nil && got[0].Error.Message == "400: the model refused", "the closing message %+v", got)
	requiretest.NoError(t, o.server.store.sweepMessages(0))
	requiretest.Equal(t, len(a.inbox("")), 1)
	requiretest.Equal(t, len(a.inbox("&after="+got[0].ID)), 0)
	requiretest.NoError(t, o.server.store.sweepMessages(0))
	requiretest.Equal(t, keptFor(t, o.org, k.ID), 1) // the key itself
}

// An app's message is taken by whichever server it reaches, and answered by whichever runs the hire.
func TestAnAppsMessageReachesTheHireThroughAnyServer(t *testing.T) {
	server := postgresServers(t)
	x, y := server(newAgents(t, "")), server(newAgents(t, ""))
	c := x.join(&fakeMachine{name: "laptop"})
	staff(t, c)
	k, _ := x.console(c).hireKey("keys?", "ops", "billing")
	waitFor(t, "one server to run the hire", func() bool {
		_, err := c.Read(t.Context(), "agent-ops", agentapi.ReadOptions{})
		return err == nil && hostsOps(x) != hostsOps(y)
	})
	for _, via := range []*org{x, y} {
		a := app{t, via.srv.URL, k.Key}
		said1(t, a.answers(a.send(appMessage{Text: "hello"})), "you said: hello")
	}
}
