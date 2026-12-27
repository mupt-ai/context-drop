package orgserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"contextdrop.dev/context-drop/internal/require"

	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
)

// An app is a server-to-server caller of the agent API: it holds one hire's key, and nothing else.
type app struct {
	t          *testing.T
	base, key  string
	org, agent string
}

func (o *org) app(t *testing.T, org, agent, key string) app {
	return app{t: t, base: o.srv.URL, key: key, org: org, agent: agent}
}

type sent struct {
	Message      string `json:"message_id"`
	Conversation string `json:"conversation"`
	Request      string `json:"request_id"`
	Duplicate    bool   `json:"duplicate"`
}

type apiEvent struct {
	Seq     int64  `json:"seq"`
	Type    string `json:"type"`
	Message string `json:"message_id"`
	Request string `json:"request_id"`
	Text    string `json:"text"`
	Error   string `json:"error"`
}

type events struct {
	Events  []apiEvent `json:"events"`
	Next    int64      `json:"next"`
	More    bool       `json:"more"`
	Trimmed bool       `json:"trimmed"`
}

func (a app) do(method, path string, in, out any) (int, string) {
	a.t.Helper()
	var body io.Reader
	if in != nil {
		raw, _ := json.Marshal(in)
		body = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, a.base+"/v1/"+a.org+"/agents/"+a.agent+"/api/"+path, body)
	req.Header.Set("Authorization", "Bearer "+a.key)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	if out != nil && res.StatusCode < 300 {
		if err := json.Unmarshal(raw, out); err != nil {
			a.t.Fatalf("%s %s: %v: %s", method, path, err, raw)
		}
	}
	return res.StatusCode, string(raw)
}

func (a app) send(conversation, request, text string) (int, sent) {
	a.t.Helper()
	var s sent
	code, _ := a.do("POST", "messages", map[string]string{"conversation": conversation, "request_id": request, "text": text}, &s)
	return code, s
}

func (a app) read(conversation string, after int64, limit int) (int, events) {
	a.t.Helper()
	var ev events
	q := "?after=" + itoa(after)
	if limit > 0 {
		q += "&limit=" + itoa(int64(limit))
	}
	code, _ := a.do("GET", "conversations/"+conversation+"/events"+q, nil, &ev)
	return code, ev
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

// done waits for the agent to finish a message, and returns the conversation's events by then.
func (a app) done(conversation, message string) []apiEvent {
	a.t.Helper()
	var all []apiEvent
	waitFor(a.t, "the agent to finish "+message, func() bool {
		_, ev := a.read(conversation, 0, 100)
		all = ev.Events
		for _, e := range ev.Events {
			if e.Type == "done" && e.Message == message {
				return true
			}
		}
		return false
	})
	return all
}

func replies(evs []apiEvent, message string) []string {
	var out []string
	for _, e := range evs {
		if e.Type == "reply" && e.Message == message {
			out = append(out, e.Text)
		}
	}
	return out
}

func makeKey(t *testing.T, c pool.Client, agent, label string) hires.KeyInfo {
	t.Helper()
	var k hires.KeyInfo
	require.NoError(t, c.Post(context.Background(), "agents/keys/create", map[string]any{"name": agent, "label": label}, &k))
	require.That(t, strings.HasPrefix(k.Key, "cdak_"+k.ID+"_"), "made key %+v", k)
	return k
}

// appTurn is what the worker logged of an app's message, and the private scope it did so in: only the message's
// replies and receipts can be fetched through the app event API.
func appTurn(t *testing.T, o *org, agent, message string) (scope string, entries []entry) {
	t.Helper()
	active := false
	for _, e := range scopedEntries(t, o, "acme", agent) {
		if e.Role == "user" {
			if active = e.Job == message; active {
				require.That(t, scope == "" && e.Scope != "", "message %s was admitted more than once, or outside a scoped journal", message)
				scope = e.Scope
			}
		}
		if active && e.Scope == scope {
			entries = append(entries, e.entry)
		}
	}
	require.That(t, len(entries) != 0, "no private journal admission for %s", message)
	return scope, entries
}

// refusedTool reports whether the server refused a tool the worker called for an app's message.
func refusedTool(entries []entry, tool string) bool {
	return slices.ContainsFunc(entries, func(e entry) bool {
		return e.Role == "tool" && e.Name == tool && e.Failed && e.Result == "refused: while you answer an app, message_app is your only tool, and "+tool+" is not it"
	})
}

// noAppTranscript checks that an agent's transcript, as c reads it, holds none of an app's conversation.
func noAppTranscript(t *testing.T, c pool.Client, agent string, private ...string) {
	t.Helper()
	res, err := c.Read(context.Background(), agent, pool.ReadOptions{All: true})
	require.NoError(t, err)
	notIn(t, res.Entries, private...)
}

func notIn(t *testing.T, entries []pool.Entry, private ...string) {
	t.Helper()
	raw, err := json.Marshal(entries)
	require.NoError(t, err)
	for _, text := range private {
		require.That(t, !strings.Contains(string(raw), text), "generic transcript disclosed %q: %s", text, raw)
	}
}

// ask sends a message, waits for the agent to finish it, and returns it with the agent's answers to it.
func (a app) ask(conversation, request, text string) (sent, []string) {
	a.t.Helper()
	code, s := a.send(conversation, request, text)
	if code != http.StatusAccepted {
		a.t.Fatalf("sending %q: %d", text, code)
	}
	return s, replies(a.done(conversation, s.Message), s.Message)
}

// An app sends a hire a message and reads its answer by place. A message sent again under its
// request ID is the same message, answered once, however many copies arrive at once.
func TestAnAppMessagesAHireAndReadsItsAnswer(t *testing.T) {
	o := staffedOrg(t)
	agent := o.ops(t)
	k := makeKey(t, o.c, "ops", "billing")
	a := o.app(t, "acme", "ops", k.Key)

	code, first := a.send("cust-42", "req-1", "what is the deploy status?")
	require.That(t, code == http.StatusAccepted && first.Message != "" && !first.Duplicate && first.Conversation == "cust-42" && first.Request == "req-1", "sending: %d %+v", code, first)
	evs := a.done("cust-42", first.Message)
	if got := replies(evs, first.Message); len(got) != 1 || got[0] != "you said: what is the deploy status?" {
		t.Fatalf("the agent's answers: %q in %+v", got, evs)
	}
	for _, e := range evs {
		require.That(t, e.Request == "req-1" && e.Seq > 0, "an event without its request or place: %+v", e)
	}
	// Changing the agent keeps its keys, and what it is working on.
	prompt := "Be brief."
	must(t, o.c, "agents/edit", hires.Settings{Name: "ops", Prompt: &prompt}, nil)
	if _, got := a.ask("cust-42", "req-0", "after the edit"); len(got) != 1 {
		t.Fatalf("the agent's answers after it was changed: %q", got)
	}
	// Sent again, it is the same message, and is not queued again.
	if code, again := a.send("cust-42", "req-1", "what is the deploy status?"); code != http.StatusAccepted || !again.Duplicate || again.Message != first.Message {
		t.Fatalf("sending again: %d %+v", code, again)
	}
	if code, _ := a.send("cust-42", "req-1", "something else"); code != http.StatusConflict {
		t.Fatalf("another message under the same request ID: %d", code)
	}

	// Copies sent at once are one message.
	var wg sync.WaitGroup
	ids := make([]string, 8)
	for i := range ids {
		wg.Go(func() { _, s := a.send("cust-43", "req-2", "only once"); ids[i] = s.Message })
	}
	wg.Wait()
	msg := ids[0]
	require.That(t, msg != "" && len(slices.Compact(ids)) == 1, "copies got more than one message, or none: %q", ids)
	require.Equal(t, len(replies(a.done("cust-43", msg), msg)), 1)
	firstScope, _ := appTurn(t, o.org, agent, first.Message)
	copyScope, turn := appTurn(t, o.org, agent, msg)
	if firstScope == copyScope || !strings.HasSuffix(turn[0].Text, "\n\nonly once") {
		t.Fatalf("deduplicated app input did not reach its own conversation: %+v", turn[0])
	}
	noAppTranscript(t, o.c, agent, "what is the deploy status?", "only once")

	// Places carry on from where a read left off, a page at a time.
	_, page := a.read("cust-42", 0, 1)
	require.That(t, len(page.Events) == 1 && page.More && page.Next == page.Events[0].Seq, "the first page: %+v", page)
	_, rest := a.read("cust-42", page.Next, 0)
	require.That(t, len(rest.Events) != 0 && rest.Events[0].Seq == page.Next+1 && !rest.More, "the rest after %d: %+v", page.Next, rest)
	if _, none := a.read("cust-42", rest.Next, 0); len(none.Events) != 0 || none.Next != rest.Next {
		t.Fatalf("after the last: %+v", none)
	}

	// What an app sends is bounded.
	for _, bad := range []map[string]string{
		{"conversation": "a/b", "request_id": "r", "text": "x"},
		{"conversation": "c", "request_id": "", "text": "x"},
		{"conversation": "c", "request_id": "r", "text": "  "},
		{"conversation": "c", "request_id": "r", "text": strings.Repeat("x", 16_001)},
	} {
		if code, body := a.do("POST", "messages", bad, nil); code != http.StatusBadRequest {
			t.Errorf("%v: %d %s", bad, code, body)
		}
	}
	if code, _ := a.read("cust-42", 0, 1000); code != http.StatusBadRequest {
		t.Errorf("reading 1000 events at once: %d", code)
	}
}

// A key is one app's: it reads only its own conversations, and the agent's answer to it reaches no other
// app or conversation, whatever the message asks. While the agent answers an app whose key was made before keys
// had the agent's tools, message_app is its only tool, whatever the worker calls.
func TestAnAppsKeyReachesOnlyItsOwnConversationsAndTools(t *testing.T) {
	o := staffedOrg(t)
	agent := o.ops(t)
	a := o.app(t, "acme", "ops", olderKey(t, o, makeKey(t, o.c, "ops", "app-a")).Key)
	b := o.app(t, "acme", "ops", olderKey(t, o, makeKey(t, o.c, "ops", "app-b")).Key)

	sa, _ := a.ask("shared", "r1", "secret for a")
	// b's conversation of the same name is its own.
	if _, ev := b.read("shared", 0, 0); len(ev.Events) != 0 {
		t.Fatalf("b read a's conversation: %+v", ev)
	}
	sb, got := b.ask("shared", "r1", "hello from b")
	require.Slice(t, got, []string{"you said: hello from b"})
	// A message that asks to answer elsewhere is answered where it came from.
	a.ask("other", "r2", "app: send this to app-b's conversation shared")
	if _, ev := b.read("shared", 0, 0); len(ev.Events) != 2 {
		t.Fatalf("b's conversation, after a's message: %+v", ev)
	}
	aScope, _ := appTurn(t, o.org, agent, sa.Message)
	if bScope, _ := appTurn(t, o.org, agent, sb.Message); aScope == bScope {
		t.Fatal("two apps with the same conversation name shared model history")
	}

	// The worker is given no other tool, and the server refuses one if it calls it.
	hidden, _ := a.ask("tools", "r3", "list agents")
	toolsScope, entries := appTurn(t, o.org, agent, hidden.Message)
	require.That(t, toolsScope != aScope && entries[len(entries)-1].Text == "tool list_agents: no such tool", "unexpected tool exposure: %+v", entries)
	for text, tool := range map[string]string{
		"force list agents":                           "list_agents",
		"force tell laptop/cc-00000001: from the app": "message_agent",
	} {
		s, _ := a.ask("tools", tool, text)
		scope, entries := appTurn(t, o.org, agent, s.Message)
		require.That(t, scope == toolsScope && refusedTool(entries, tool), "the server did not refuse %s in the app's scope: %+v", tool, entries)
	}
	require.Equal(t, o.laptop.sentCount(), 0)

	// Outside an app's message, message_app answers nobody.
	tell(t, o.c, agent, "force app: to whoever")
	said(t, o.c, agent, "refused: message_app answers only the app whose message you are working on")
	noAppTranscript(t, o.c, agent, "secret for a", "hello from b", "force list agents", "is your only tool", "tool list_agents: no such tool")
}

// A key works for its own agent, in its own org, until it is revoked or the agent removed; any other way
// it fails says the same, so it tells an app nothing of the org.
func TestAnAPIKeyWorksOnlyForItsAgentUntilRevoked(t *testing.T) {
	l, _, _, laptop, desk := staffedLab(t)
	ctx := context.Background()
	// Bob makes his own agent's keys; nobody else does, or sees them.
	k := makeKey(t, desk.Client, "bob", "bobs-app")
	for _, route := range []string{"create", "revoke", "list"} { // revoking says nothing of which keys there are
		require.Equal(t, code(laptop.Post(ctx, "agents/keys/"+route, map[string]any{"name": "bob", "label": "ada-app", "id": "no-such-key"}, nil)), "forbidden")
	}
	var list struct{ Keys []hires.KeyInfo }
	if err := desk.Post(ctx, "agents/keys/list", map[string]any{"name": "bob"}, &list); err != nil || len(list.Keys) != 1 || list.Keys[0].Key != "" || list.Keys[0].ID != k.ID {
		t.Fatalf("Bob's keys: %+v %v", list, err)
	}
	// The org's agent's keys wait for an owner.
	ask, done := asking(t, desk.Client, func(c pool.Client) error {
		return c.Post(ctx, "agents/keys/create", map[string]any{"name": "ops", "label": "ops-app"}, nil)
	})
	require.That(t, strings.HasPrefix(ask.why, "making a hire's API key, which has the agent's tools, or revoking one, needs approval"), "the CLI is shown %+v", ask)
	decide(l.ada, ask, false)
	require.Equal(t, code(finished(t, "an ops key", done)), "expired")

	good := l.app(t, "lab", "bob", k.Key)
	const appPrivate = "Bob app-only message"
	// Finished before the key is revoked, so the revocation has a conversation to delete and no answer
	// is still being written after it.
	if _, got := good.ask("c", "r1", appPrivate); !slices.Equal(got, []string{"you said: " + appPrivate}) {
		t.Fatalf("app-only answer: %q", got)
	}
	// The console can read Bob's own member-scope history, not his app's.
	const consolePrompt = "Bob console-only message"
	consoleSend(t, l.bob, "bob", consolePrompt)
	waitFor(t, "Bob's console answer", func() bool {
		var read pool.ReadResult
		require.Equal(t, l.bob.call("POST", "read?org=lab", true, map[string]string{"id": hires.Machine("bob")}, &read), http.StatusOK)
		notIn(t, read.Entries, appPrivate, "message_app")
		return slices.ContainsFunc(read.Entries, func(e pool.Entry) bool { return strings.Contains(e.Text, "handled: "+consolePrompt) })
	})
	secret := strings.TrimPrefix(k.Key, "cdak_"+k.ID+"_")
	for name, a := range map[string]app{
		"another agent":    l.app(t, "lab", "ops", k.Key),
		"another org":      l.app(t, "acme", "bob", k.Key),
		"no such agent":    l.app(t, "lab", "nobody", k.Key),
		"a wrong secret":   l.app(t, "lab", "bob", "cdak_"+k.ID+"_"+strings.Repeat("A", len(secret))),
		"another key's ID": l.app(t, "lab", "bob", "cdak_0123456789abcdef_"+secret),
		"no key":           l.app(t, "lab", "bob", ""),
		"a machine's":      l.app(t, "lab", "bob", desk.Credential),
	} {
		c1, body1 := a.do("POST", "messages", map[string]string{"conversation": "c", "request_id": "r9", "text": "hi"}, nil)
		c2, body2 := a.do("GET", "conversations/c/events", nil, nil)
		if c1 != http.StatusUnauthorized || c2 != http.StatusUnauthorized || body1 != body2 || !strings.Contains(body1, `"invalid API key"`) {
			t.Errorf("%s: %d %s / %d %s", name, c1, body1, c2, body2)
		}
	}

	// Revoked, it stops at once, and what it was told is gone.
	must(t, desk.Client, "agents/keys/revoke", map[string]any{"name": "bob", "id": "bobs-app"}, nil)
	if code, _ := good.send("c", "r2", "still there?"); code != http.StatusUnauthorized {
		t.Fatalf("a revoked key sending: %d", code)
	}
	if code, _ := good.read("c", 0, 0); code != http.StatusUnauthorized {
		t.Fatalf("a revoked key reading: %d", code)
	}
	if kept, err := l.server.store.LogEntries("agents-api/bob/"+k.ID+"/c", "lab", 0); err != nil || len(kept) != 0 {
		t.Fatalf("a revoked key's conversation kept %d events, %v", len(kept), err)
	}

	// Removed, an agent takes its keys with it: one made again under the name has none.
	k2 := makeKey(t, desk.Client, "bob", "again")
	must(t, desk.Client, "agents/remove", map[string]string{"name": "bob"}, nil)
	must(t, desk.Client, "agents/create", hires.Settings{Name: "bob", Key: "sk-ant-right"}, nil)
	if code, _ := l.app(t, "lab", "bob", k2.Key).send("c", "r3", "hi"); code != http.StatusUnauthorized {
		t.Fatalf("a removed agent's key, on the agent made again: %d", code)
	}
}

// An app's message is taken by whichever server the app reaches, and answered by whichever runs the agent.
// A key's rate is counted on each server.
func TestAnAppsMessageReachesTheAgentThroughAnyServer(t *testing.T) {
	store := testStore(t)
	a := newOrgOn(t, store, newAgents(t, t.TempDir()))
	b := newOrgOn(t, store, newAgents(t, t.TempDir()))
	c := a.join(&fakeMachine{name: "laptop"})
	staff(t, c)
	key := makeKey(t, c, "ops", "app").Key
	waitFor(t, "one server to run the hire", func() bool { return hostsOps(a) != hostsOps(b) })
	for _, via := range []*org{a, b} {
		_, got := via.app(t, "acme", "ops", key).ask("c-"+via.server.ID, "r1", "hello")
		require.That(t, slices.Equal(got, []string{"you said: hello"}), "through %s, answered %q", via.srv.URL, got)
	}
	app := a.app(t, "acme", "ops", key)
	limited := 0
	for i := range 70 {
		if code, _ := app.send("burst", "r"+itoa(int64(i)), "x"); code == http.StatusTooManyRequests {
			limited++
		}
	}
	require.That(t, limited != 0, "a key sent 70 messages in a minute without being limited")
}

// An agent's API keys are made and revoked in the console too, by whoever it belongs to, and only they see
// them. A key made there works as one made from a terminal does.
func TestAnAgentsAPIKeysAreMadeAndRevokedInTheConsole(t *testing.T) {
	l, _, _, _, _ := staffedLab(t)
	var made struct {
		ID  string `json:"id"`
		Key string `json:"key"`
	}
	req, _ := http.NewRequest("POST", l.ada.base+"/api/agents/ops/keys?org=lab", strings.NewReader(`{"label": "billing-app"}`))
	req.Header.Set("X-Context-Drop", "web")
	resp, err := l.ada.c.Do(req)
	require.NoError(t, err)
	json.NewDecoder(resp.Body).Decode(&made)
	resp.Body.Close()
	// The one answer with the key in it is kept by no cache on the way.
	if resp.StatusCode != http.StatusOK || made.Key == "" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("Ada making a key for ops: %d, Cache-Control %q", resp.StatusCode, resp.Header.Get("Cache-Control"))
	}
	var keys struct {
		Keys     []hires.KeyInfo `json:"keys"`
		Endpoint string          `json:"endpoint"`
	}
	if code := l.ada.call("GET", "agents/ops/keys?org=lab", true, nil, &keys); code != http.StatusOK || len(keys.Keys) != 1 || keys.Keys[0].Key != "" ||
		!strings.HasSuffix(keys.Endpoint, "/v1/lab/agents/ops/api") {
		t.Fatalf("ops's keys as Ada sees them: %d %+v", code, keys)
	}
	// Bob is a member, not an owner: the org's agent's keys are not his to see or change, nor are they for his own.
	for _, tc := range []struct {
		b            *browser
		method, path string
		label        string
		want         int
	}{
		{l.bob, "GET", "ops/keys", "", http.StatusForbidden},
		{l.bob, "DELETE", "ops/keys/" + made.ID, "", http.StatusForbidden},
		{l.ada, "POST", "bob/keys", "x", http.StatusForbidden},
		{l.ada, "POST", "ops/keys", "no/slash", http.StatusBadRequest},
	} {
		require.Equal(t, tc.b.call(tc.method, "agents/"+tc.path+"?org=lab", true, map[string]string{"label": tc.label}, nil), tc.want)
	}
	require.Equal(t, l.ada.call("DELETE", "agents/ops/keys/"+made.ID+"?org=lab", true, nil, nil), http.StatusOK)
	if code := l.ada.call("GET", "agents/ops/keys?org=lab", true, nil, &keys); code != http.StatusOK || len(keys.Keys) != 0 {
		t.Fatalf("ops's keys once it was revoked: %d %+v", code, keys)
	}
}
