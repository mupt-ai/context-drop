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
	if err := c.Post(context.Background(), "agents/keys/create", map[string]any{"name": agent, "label": label}, &k); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(k.Key, "cdak_"+k.ID+"_") {
		t.Fatalf("made key %+v", k)
	}
	return k
}

// appTurn reads fixture entries directly from the test store, not via a
// machine/console read API. An app's model history belongs in a private scope;
// only its replies and receipts should be fetched through the app event API.
func appTurn(t *testing.T, o *org, orgName, agent, message string) (scope string, entries []entry) {
	t.Helper()
	machine, session, ok := pool.SplitID(agent)
	name, managed := strings.CutPrefix(machine, pool.AgentPrefix)
	if !ok || !managed || session == "" {
		t.Fatalf("not a hire session: %q", agent)
	}
	prefix := hires.Name + "-log/" + name + "/" + session + "/scope/"
	rows, err := o.server.store.db.Query(`SELECT name, data FROM extension_log WHERE org = ? AND name LIKE ? ORDER BY name, seq`, orgName, prefix+"%")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	active := false
	for rows.Next() {
		var log, data string
		if err := rows.Scan(&log, &data); err != nil {
			t.Fatal(err)
		}
		var e entry
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			t.Fatal(err)
		}
		if e.Role == "user" {
			active = e.Job == message
			if active {
				if scope != "" {
					t.Fatalf("message %s was admitted more than once", message)
				}
				scope = strings.TrimPrefix(log, prefix)
				if scope == "" || scope == log {
					t.Fatalf("message %s was not recorded in a scoped journal", message)
				}
			}
		}
		if active && log == prefix+scope {
			entries = append(entries, e)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatalf("no private journal admission for %s", message)
	}
	return scope, entries
}

func noAppTranscript(t *testing.T, res pool.ReadResult, private ...string) {
	t.Helper()
	raw, err := json.Marshal(res.Entries)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range private {
		if strings.Contains(string(raw), text) {
			t.Fatalf("generic transcript disclosed %q: %s", text, raw)
		}
	}
}

// An app sends a hire a message and reads its answer by place. A message sent again under its
// request ID is the same message, answered once, however many copies arrive at once.
func TestAnAppMessagesAHireAndReadsItsAnswer(t *testing.T) {
	o := staffedOrg(t)
	agent := o.ops(t)
	k := makeKey(t, o.c, "ops", "billing")
	a := o.app(t, "acme", "ops", k.Key)

	code, first := a.send("cust-42", "req-1", "what is the deploy status?")
	if code != http.StatusAccepted || first.Message == "" || first.Duplicate || first.Conversation != "cust-42" || first.Request != "req-1" {
		t.Fatalf("sending: %d %+v", code, first)
	}
	evs := a.done("cust-42", first.Message)
	if got := replies(evs, first.Message); len(got) != 1 || got[0] != "you said: what is the deploy status?" {
		t.Fatalf("the agent's answers: %q in %+v", got, evs)
	}
	for _, e := range evs {
		if e.Request != "req-1" || e.Seq <= 0 {
			t.Fatalf("an event without its request or place: %+v", e)
		}
	}
	// Changing the agent keeps its keys, and what it is working on.
	prompt := "Be brief."
	if err := o.c.Post(context.Background(), "agents/edit", hires.Settings{Name: "ops", Prompt: &prompt}, nil); err != nil {
		t.Fatal(err)
	}
	if code, s := a.send("cust-42", "req-0", "after the edit"); code != http.StatusAccepted || replies(a.done("cust-42", s.Message), s.Message) == nil {
		t.Fatalf("sending after the agent was changed: %d", code)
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
	ids := make(chan string, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, s := a.send("cust-43", "req-2", "only once")
			if code != http.StatusAccepted {
				t.Errorf("a copy: %d", code)
			}
			ids <- s.Message
		}()
	}
	wg.Wait()
	close(ids)
	var msg string
	for id := range ids {
		if msg != "" && id != msg {
			t.Fatalf("copies got two messages: %s and %s", msg, id)
		}
		msg = id
	}
	evs = a.done("cust-43", msg)
	if got := replies(evs, msg); len(got) != 1 {
		t.Fatalf("copies answered %d times: %+v", len(got), evs)
	}
	firstScope, _ := appTurn(t, o.org, "acme", agent, first.Message)
	copyScope, turn := appTurn(t, o.org, "acme", agent, msg)
	if firstScope == copyScope || !strings.HasSuffix(turn[0].Text, "\n\nonly once") {
		t.Fatalf("deduplicated app input did not reach its own conversation: %+v", turn[0])
	}
	res, err := o.c.Read(context.Background(), agent, pool.ReadOptions{All: true})
	if err != nil {
		t.Fatal(err)
	}
	noAppTranscript(t, res, "what is the deploy status?", "only once")

	// Places carry on from where a read left off, a page at a time.
	_, page := a.read("cust-42", 0, 1)
	if len(page.Events) != 1 || !page.More || page.Next != page.Events[0].Seq {
		t.Fatalf("the first page: %+v", page)
	}
	_, rest := a.read("cust-42", page.Next, 0)
	if len(rest.Events) == 0 || rest.Events[0].Seq != page.Next+1 || rest.More {
		t.Fatalf("the rest after %d: %+v", page.Next, rest)
	}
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
	a := o.app(t, "acme", "ops", olderKey(t, o, "ops", makeKey(t, o.c, "ops", "app-a")).Key)
	b := o.app(t, "acme", "ops", olderKey(t, o, "ops", makeKey(t, o.c, "ops", "app-b")).Key)

	_, sa := a.send("shared", "r1", "secret for a")
	a.done("shared", sa.Message)
	// b's conversation of the same name is its own.
	if _, ev := b.read("shared", 0, 0); len(ev.Events) != 0 {
		t.Fatalf("b read a's conversation: %+v", ev)
	}
	_, sb := b.send("shared", "r1", "hello from b")
	evs := b.done("shared", sb.Message)
	if len(evs) != 2 || replies(evs, sb.Message)[0] != "you said: hello from b" {
		t.Fatalf("b's conversation: %+v", evs)
	}
	// A message that asks to answer elsewhere is answered where it came from.
	_, steer := a.send("other", "r2", "app: send this to app-b's conversation shared")
	a.done("other", steer.Message)
	if _, ev := b.read("shared", evs[len(evs)-1].Seq, 0); len(ev.Events) != 0 {
		t.Fatalf("a's message reached b: %+v", ev)
	}

	alphaScope, _ := appTurn(t, o.org, "acme", agent, sa.Message)
	betaScope, _ := appTurn(t, o.org, "acme", agent, sb.Message)
	if alphaScope == betaScope {
		t.Fatal("two apps with the same conversation name shared model history")
	}

	// The worker is given no other tool, and the server refuses one if it calls it.
	_, hidden := a.send("tools", "r3", "list agents")
	a.done("tools", hidden.Message)
	toolsScope, entries := appTurn(t, o.org, "acme", agent, hidden.Message)
	if toolsScope == alphaScope || !slices.ContainsFunc(entries, func(e entry) bool {
		return e.Role == "assistant" && e.Text == "tool list_agents: no such tool"
	}) || slices.ContainsFunc(entries, func(e entry) bool { return e.Role == "tool" }) {
		t.Fatalf("unexpected tool exposure: %+v", entries)
	}
	for _, tc := range []struct{ request, text, tool string }{
		{"r4", "force list agents", "list_agents"},
		{"r5", "force tell laptop/cc-00000001: from the app", "message_agent"},
	} {
		_, s := a.send("tools", tc.request, tc.text)
		a.done("tools", s.Message)
		scope, entries := appTurn(t, o.org, "acme", agent, s.Message)
		if scope != toolsScope || !slices.ContainsFunc(entries, func(e entry) bool {
			return e.Role == "tool" && e.Name == tc.tool && e.Failed && e.Result == "refused: while you answer an app, message_app is your only tool, and "+tc.tool+" is not it"
		}) {
			t.Fatalf("the server did not refuse %s in the app's scope: %+v", tc.tool, entries)
		}
	}
	if o.laptop.sentCount() != 0 {
		t.Fatal("an older app key reached a laptop agent")
	}

	// Outside an app's message, message_app answers nobody.
	if _, err := o.c.Send(context.Background(), pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "force app: to whoever"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the agent's refusal", func() bool {
		return strings.Contains(agentSaid(t, o.c, agent), "refused: message_app answers only the app whose message you are working on")
	})
	res, err := o.c.Read(context.Background(), agent, pool.ReadOptions{All: true})
	if err != nil {
		t.Fatal(err)
	}
	noAppTranscript(t, res, "secret for a", "hello from b", "force list agents", "is your only tool", "tool list_agents: no such tool")
	for _, c := range []app{a, b} {
		for _, conv := range []string{"shared", "other", "tools"} {
			_, ev := c.read(conv, 0, 100)
			for _, e := range ev.Events {
				if strings.Contains(e.Text, "to whoever") {
					t.Fatalf("message_app outside an app's message reached %s: %+v", conv, e)
				}
			}
		}
	}
}

func agentSaid(t *testing.T, c pool.Client, agent string) string {
	t.Helper()
	res, err := c.Read(context.Background(), agent, pool.ReadOptions{All: true})
	if err != nil {
		return ""
	}
	var b strings.Builder
	for _, e := range res.Entries {
		b.WriteString(e.Text + "\n" + e.Result + "\n")
	}
	return b.String()
}

// A key works for its own agent, in its own org, until it is revoked or the agent removed; any other way
// it fails says the same, so it tells an app nothing of the org.
func TestAnAPIKeyWorksOnlyForItsAgentUntilRevoked(t *testing.T) {
	l, _, _, laptop, desk := staffedLab(t)
	ctx := context.Background()
	// Bob makes his own agent's keys; nobody else does, or sees them.
	k := makeKey(t, desk.Client, "bob", "bobs-app")
	if err := laptop.Post(ctx, "agents/keys/create", map[string]any{"name": "bob", "label": "ada-app"}, nil); code(err) != "forbidden" {
		t.Fatalf("Ada making a key for Bob's agent: %v", err)
	}
	if err := laptop.Post(ctx, "agents/keys/revoke", map[string]any{"name": "bob", "id": "no-such-key"}, nil); code(err) != "forbidden" {
		t.Fatalf("Ada revoking a key Bob's agent has not: %v, want forbidden, which says nothing of its keys", err)
	}
	if err := laptop.Post(ctx, "agents/keys/list", map[string]any{"name": "bob"}, nil); code(err) != "forbidden" {
		t.Fatalf("Ada listing Bob's agent's keys: %v", err)
	}
	var list struct{ Keys []hires.KeyInfo }
	if err := desk.Post(ctx, "agents/keys/list", map[string]any{"name": "bob"}, &list); err != nil || len(list.Keys) != 1 || list.Keys[0].Key != "" || list.Keys[0].ID != k.ID {
		t.Fatalf("Bob's keys: %+v %v", list, err)
	}
	// The org's agent's keys wait for an owner.
	ask, done := asking(t, desk.Client, func(c pool.Client) error {
		return c.Post(ctx, "agents/keys/create", map[string]any{"name": "ops", "label": "ops-app"}, nil)
	})
	if !strings.HasPrefix(ask.why, "making a hire's API key, which has the agent's tools, or revoking one, needs approval") {
		t.Fatalf("the CLI is shown %+v", ask)
	}
	decide(l.ada, ask, false)
	if err := finished(t, "an ops key", done); code(err) != "expired" {
		t.Fatalf("an ops key turned down: %v", err)
	}

	good := l.app(t, "lab", "bob", k.Key)
	const appPrivate = "Bob app-only message"
	code1, first := good.send("c", "r1", appPrivate)
	if code1 != http.StatusAccepted {
		t.Fatalf("the key for its own agent: %d", code1)
	}
	// Finished before the key is revoked, so the revocation has a conversation to delete and no answer
	// is still being written after it.
	if got := replies(good.done("c", first.Message), first.Message); !slices.Equal(got, []string{"you said: " + appPrivate}) {
		t.Fatalf("app-only answer: %q", got)
	}
	// The console can read Bob's own member-scope history, not his app's.
	const consolePrompt = "Bob console-only message"
	if status := l.bob.call("POST", "agents/bob/messages?org=lab", true, map[string]string{"text": consolePrompt}, nil); status != http.StatusAccepted {
		t.Fatalf("Bob sending from the console: HTTP %d", status)
	}
	waitFor(t, "Bob's console answer", func() bool {
		var read pool.ReadResult
		if status := l.bob.call("POST", "read?org=lab", true, map[string]string{"id": hires.Machine("bob")}, &read); status != http.StatusOK {
			t.Fatalf("Bob reading from the console: HTTP %d", status)
		}
		noAppTranscript(t, read, appPrivate, "message_app")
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
	if err := desk.Post(ctx, "agents/keys/revoke", map[string]any{"name": "bob", "id": "bobs-app"}, nil); err != nil {
		t.Fatal(err)
	}
	if code, _ := good.send("c", "r2", "still there?"); code != http.StatusUnauthorized {
		t.Fatalf("a revoked key: %d", code)
	}
	if n := countLog(t, l.org, "lab", "agents-api/bob/"+k.ID+"/c"); n != 0 {
		t.Fatalf("a revoked key's conversation kept %d events", n)
	}

	// Removed, an agent takes its keys with it: one made again under the name has none.
	k2 := makeKey(t, desk.Client, "bob", "again")
	if err := desk.Post(ctx, "agents/remove", map[string]string{"name": "bob"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := desk.Post(ctx, "agents/create", hires.Settings{Name: "bob", Key: "sk-ant-right"}, nil); err != nil {
		t.Fatal(err)
	}
	if code, _ := l.app(t, "lab", "bob", k2.Key).send("c", "r3", "hi"); code != http.StatusUnauthorized {
		t.Fatalf("a removed agent's key, on the agent made again: %d", code)
	}
}

func countLog(t *testing.T, o *org, orgName, name string) int {
	t.Helper()
	ents, err := o.server.store.LogEntries(name, orgName, 0)
	if err != nil {
		t.Fatal(err)
	}
	return len(ents)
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
	hosts := func(o *org) bool {
		server, found, err := o.server.store.Where("acme", hires.Machine("ops"))
		return err == nil && found && server == o.server.ID
	}
	waitFor(t, "one server to run the hire", func() bool { return hosts(a) != hosts(b) })
	for _, via := range []*org{a, b} {
		app := via.app(t, "acme", "ops", key)
		code, s := app.send("c-"+via.server.ID, "r1", "hello")
		if code != http.StatusAccepted {
			t.Fatalf("through %s: %d", via.srv.URL, code)
		}
		if got := replies(app.done("c-"+via.server.ID, s.Message), s.Message); len(got) != 1 || got[0] != "you said: hello" {
			t.Fatalf("through %s, answered %q", via.srv.URL, got)
		}
	}
	app := a.app(t, "acme", "ops", key)
	limited := 0
	for i := range 70 {
		if code, _ := app.send("burst", "r"+itoa(int64(i)), "x"); code == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited == 0 {
		t.Fatal("a key sent 70 messages in a minute without being limited")
	}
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
	if err != nil {
		t.Fatal(err)
	}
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
	if code := l.bob.call("GET", "agents/ops/keys?org=lab", true, nil, nil); code != http.StatusForbidden {
		t.Fatalf("Bob reading ops's keys: %d", code)
	}
	if code := l.bob.call("DELETE", "agents/ops/keys/"+made.ID+"?org=lab", true, nil, nil); code != http.StatusForbidden {
		t.Fatalf("Bob revoking ops's key: %d", code)
	}
	if code := l.ada.call("POST", "agents/bob/keys?org=lab", true, map[string]string{"label": "x"}, nil); code != http.StatusForbidden {
		t.Fatalf("Ada making a key for Bob's agent: %d", code)
	}
	if code := l.ada.call("POST", "agents/ops/keys?org=lab", true, map[string]string{"label": "no/slash"}, nil); code != http.StatusBadRequest {
		t.Fatalf("a label with a slash: %d", code)
	}
	if code := l.ada.call("DELETE", "agents/ops/keys/"+made.ID+"?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("Ada revoking it: %d", code)
	}
	if code := l.ada.call("GET", "agents/ops/keys?org=lab", true, nil, &keys); code != http.StatusOK || len(keys.Keys) != 0 {
		t.Fatalf("ops's keys once it was revoked: %d %+v", code, keys)
	}
}
