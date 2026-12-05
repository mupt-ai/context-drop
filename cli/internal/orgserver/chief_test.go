package orgserver

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/chief"
	"contextdrop.dev/context-drop/internal/extensions/slack"
	"contextdrop.dev/context-drop/internal/pool"
	"contextdrop.dev/context-drop/internal/sandbox"
)

// A chief of staff's tests run it against a stand-in for the chiefs' worker (chief-worker), which runs
// pi-durable and a model. The stand-in has no intelligence. Like the worker, it keeps nothing of its own: a
// chief's conversation is the log it reads and writes on the server. It does what a model would be told
// to: it answers a Slack message with message_slack and an agent with message_agent, and does what a
// message spells out ("run: CMD", "post in TO: TEXT", "list agents"), by calling the tool as the chief, and
// says what the tool said back as "tool NAME: RESULT". Every other message is answered "handled: TEXT".
// The server checks and runs each tool call, as it does for the real worker's.

const workerSecret = "worker-secret"

type fakeWorker struct {
	*httptest.Server
	// stall makes the worker hang, once, on a message that says "stall once", as when the worker or the
	// server running the chief is stopped in the middle of it. stalled is closed when it does.
	stall   bool
	stalled chan struct{}
	once    sync.Once
	// down makes the worker refuse that many turns, as a worker that is starting or being replaced does.
	down atomic.Int32
}

var (
	channelRE = regexp.MustCompile(`(?m)^channel: (\S+)$`)
	threadRE  = regexp.MustCompile(`(?m)^thread: (\S+)$`)
	fromAgent = regexp.MustCompile(`From agent (\S+)\.`)
	postInRE  = regexp.MustCompile(`^post in (\S+): (.*)$`)
)

// entry is what the stand-in keeps in the chief's log, and what the worker reads out of it.
type entry struct {
	Role   string `json:"role"`
	Job    string `json:"job,omitempty"`
	Text   string `json:"text,omitempty"`
	Name   string `json:"name,omitempty"`
	Input  string `json:"input,omitempty"`
	Result string `json:"result,omitempty"`
	Failed bool   `json:"failed,omitempty"`
}

func newFakeWorker(t *testing.T) *fakeWorker {
	f := &fakeWorker{}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

// logAt is a chief's log, as the server holds it.
type logAt struct {
	api, org, token string
	last            int64
	entries         []entry
}

func (l *logAt) call(path string, in, out any) (int, error) {
	raw, _ := json.Marshal(in)
	req, _ := http.NewRequest(http.MethodPost, l.api+"/v1/"+l.org+"/chief/"+path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+l.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode == http.StatusOK && out != nil {
		return res.StatusCode, json.Unmarshal(body, out)
	}
	if res.StatusCode != http.StatusOK {
		return res.StatusCode, fmt.Errorf("%s: %s", res.Status, body)
	}
	return res.StatusCode, nil
}

func (l *logAt) load() error {
	var opened struct {
		Entries []struct {
			Seq  int64  `json:"seq"`
			Data string `json:"data"`
		} `json:"entries"`
	}
	if _, err := l.call("log/open", map[string]any{"seq": 0, "id": ""}, &opened); err != nil {
		return err
	}
	l.last, l.entries = 0, nil
	for _, e := range opened.Entries {
		var en entry
		if json.Unmarshal([]byte(e.Data), &en) == nil {
			l.entries = append(l.entries, en)
		}
		l.last = e.Seq
	}
	return nil
}

// add commits one entry. It reports 409 when another worker wrote the place first.
func (l *logAt) add(en entry) (int, error) {
	data, _ := json.Marshal(en)
	code, err := l.call("log/commit", map[string]any{"seq": l.last + 1, "id": fmt.Sprintf("e%d", l.last+1), "data": string(data)}, nil)
	if err == nil {
		l.last++
		l.entries = append(l.entries, en)
	}
	return code, err
}

func (f *fakeWorker) serve(w http.ResponseWriter, r *http.Request) {
	send := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	if r.Header.Get("X-Chief-Token") != workerSecret {
		send(http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	var in struct {
		Org, Chief, ID, Text, API, Token, Key, System string
		Model                                         struct{ Provider, Model string }
		Tools                                         []struct{ Name string }
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		send(http.StatusBadRequest, map[string]string{"error": "bad request"})
		return
	}
	log := &logAt{api: in.API, org: in.Org, token: in.Token}
	switch r.URL.Path {
	case "/v1/check":
		if strings.Contains(in.Key, "wrong") {
			send(http.StatusOK, map[string]string{"failed": "401: invalid x-api-key"})
			return
		}
		send(http.StatusOK, map[string]string{"failed": ""})
	case "/v1/forget":
		send(http.StatusOK, struct{}{})
	case "/v1/read":
		if err := log.load(); err != nil {
			send(http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		var out []entry
		for _, e := range log.entries {
			if e.Role == "user" || e.Role == "assistant" || e.Role == "tool" {
				out = append(out, e)
			}
		}
		send(http.StatusOK, map[string]any{"entries": out})
	case "/v1/turn":
		if f.down.Add(-1) >= 0 {
			send(http.StatusServiceUnavailable, map[string]string{"error": "the worker is starting"})
			return
		}
		failed, code, err := f.turn(r.Context(), log, in.ID, in.Text, in.Tools)
		switch {
		case code == http.StatusConflict:
			send(http.StatusConflict, map[string]any{"error": "another server is writing this chief's conversation", "written": true})
		case err != nil:
			send(http.StatusInternalServerError, map[string]string{"error": err.Error()})
		default:
			send(http.StatusOK, map[string]string{"failed": failed})
		}
	default:
		send(http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

func (f *fakeWorker) turn(ctx context.Context, log *logAt, id, text string, tools []struct{ Name string }) (failed string, code int, err error) {
	if err := log.load(); err != nil {
		return "", 0, err
	}
	// Sending a message twice runs it once.
	at := slices.IndexFunc(log.entries, func(e entry) bool { return e.Role == "user" && e.Job == id })
	if at < 0 {
		if code, err := log.add(entry{Role: "user", Job: id, Text: text}); err != nil {
			return "", code, err
		}
		at = len(log.entries) - 1
	}
	if slices.ContainsFunc(log.entries[at+1:], func(e entry) bool { return e.Role == "assistant" }) {
		return "", 0, nil
	}
	said := text[strings.LastIndex(text, "\n")+1:]
	given := map[string]bool{}
	for _, t := range tools {
		given[t.Name] = true
	}
	done := func(e entry) (string, int, error) {
		code, err := log.add(e)
		return "", code, err
	}
	if said == "break" {
		return "400: the model refused", 0, nil
	}
	if said == "stall once" && f.stall {
		stalled := false
		f.once.Do(func() { stalled = true })
		if stalled {
			close(f.stalled)
			<-ctx.Done()
			return "", 0, ctx.Err()
		}
	}
	name, args := "", map[string]any{}
	switch m := postInRE.FindStringSubmatch(said); {
	case strings.HasPrefix(said, "run: "):
		name, args = "bash", map[string]any{"command": strings.TrimPrefix(said, "run: ")}
	case m != nil:
		name, args = "message_slack", map[string]any{"to": m[1], "text": m[2]}
	case said == "list agents":
		name = "list_agents"
	case channelRE.MatchString(text):
		name, args = "message_slack", map[string]any{"to": channelRE.FindStringSubmatch(text)[1], "text": "you said: " + said}
		if m := threadRE.FindStringSubmatch(text); m != nil {
			args["thread"] = m[1]
		}
	case fromAgent.MatchString(text):
		name, args = "message_agent", map[string]any{"id": fromAgent.FindStringSubmatch(text)[1], "text": "you said: " + said}
	default:
		return done(entry{Role: "assistant", Text: "handled: " + said})
	}
	if !given[name] {
		return done(entry{Role: "assistant", Text: "tool " + name + ": no such tool"})
	}
	// A call the log already has the result of is not made again.
	var result entry
	if i := slices.IndexFunc(log.entries[at+1:], func(e entry) bool { return e.Role == "tool" }); i >= 0 {
		result = log.entries[at+1+i]
	} else {
		raw, _ := json.Marshal(args)
		result = entry{Role: "tool", Name: name, Input: string(raw)}
		body, _ := json.Marshal(map[string]any{"tool": name, "args": args})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, log.api+"/v1/"+log.org+"/chief/tool", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+log.token)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", 0, err
		}
		out, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode == http.StatusOK {
			var ok struct{ Text string }
			_ = json.Unmarshal(out, &ok)
			result.Result = ok.Text
		} else {
			var bad struct{ Error struct{ Message string } }
			_ = json.Unmarshal(out, &bad)
			result.Result, result.Failed = "refused: "+bad.Error.Message, true
		}
		if code, err := log.add(result); err != nil {
			return "", code, err
		}
	}
	if strings.HasSuffix(said, ": break") {
		return "400: the model refused", 0, nil
	}
	return done(entry{Role: "assistant", Text: "tool " + name + ": " + result.Result})
}

// staffed is an org on Slack whose server can run chiefs of staff, with one laptop agent.
type staffed struct {
	*org
	slack  *fakeSlack
	laptop *fakeMachine
	c      pool.Client
}

// newChief is a chief extension whose worker is the stand-in.
func newChief(t *testing.T, _ string) *chief.Ext {
	return &chief.Ext{Every: 20 * time.Millisecond, Retry: 20 * time.Millisecond, Worker: newFakeWorker(t).URL, WorkerToken: workerSecret}
}

func staffedOrg(t *testing.T, exts ...*chief.Ext) *staffed {
	t.Helper()
	fs := &fakeSlack{}
	api := httptest.NewServer(fs)
	t.Cleanup(api.Close)
	ext := &slack.Ext{ClientID: "cid", ClientSecret: "csecret", SigningSecret: "signing", API: api.URL}
	dir := t.TempDir()
	ch := newChief(t, dir)
	if len(exts) > 0 {
		ch = exts[0]
	}
	o := newOrg(t, ext, ch)
	if err := ext.Connect(slack.Workspace{Org: "acme", TeamID: "T1", TeamName: "Acme", BotUserID: "U0000BOT"}, "xoxb-secret"); err != nil {
		t.Fatal(err)
	}
	laptop := &fakeMachine{name: "laptop", agents: []pool.Agent{agent("laptop", "cc-00000001", "/work/app", "main", "", "2026-11-17T10:00:00Z")}}
	c := o.join(laptop)
	waitFor(t, "the laptop's agents", func() bool { return len(o.server.agents("acme")) == 1 })
	return &staffed{org: o, slack: fs, laptop: laptop, c: c}
}

// create makes a chief of staff from c, with a key of the org's own unless the settings name one, and
// waits until it is listed.
func (o *staffed) create(t *testing.T, c pool.Client, in chief.Settings) string {
	t.Helper()
	if in.Key == "" {
		in.Key = "sk-ant-right"
	}
	var st chief.Status
	if err := c.Post(context.Background(), "chief/create", in, &st); err != nil {
		t.Fatal(err)
	}
	if st.Agent != chief.AgentID("acme", in.Name) {
		t.Fatalf("made, the status is %+v", st)
	}
	waitFor(t, "the chief among the org's agents", func() bool {
		return slices.ContainsFunc(o.server.agents("acme"), func(a pool.Agent) bool { return a.ID == st.Agent && a.Status != pool.StatusOffline })
	})
	return st.Agent
}

// ops makes the org's chief of staff, ops, from the laptop.
func (o *staffed) ops(t *testing.T) string { return o.create(t, o.c, chief.Settings{Name: "ops"}) }

// posts are the messages the app posted on Slack.
func (o *staffed) posts() []map[string]any { return o.slack.called("chat.postMessage") }

func (o *staffed) dm(t *testing.T, id, text, ts string) {
	t.Helper()
	o.slackEvent(t, id, map[string]any{"type": "message", "user": "U0000AVY", "text": text, "channel": "D0000AVY", "channel_type": "im", "ts": ts})
}

// said returns the chief's transcript entry that starts with prefix, once there is one.
func said(t *testing.T, c pool.Client, agent, prefix string) string {
	t.Helper()
	var got string
	waitFor(t, "the chief's "+prefix, func() bool {
		res, err := c.Read(context.Background(), agent, pool.ReadOptions{})
		if err != nil {
			return false
		}
		for _, e := range res.Entries {
			if strings.Contains(e.Text, prefix) && !strings.HasPrefix(e.Text, "handled: ") {
				got = e.Text
			}
		}
		return got != ""
	})
	return got
}

func TestADMToTheAppIsAnsweredByTheChiefAsTheApp(t *testing.T) {
	o := staffedOrg(t)
	o.ops(t)
	o.dm(t, "E1", "what is everyone doing?", "1700000020.000000")
	waitFor(t, "the chief's answer on Slack", func() bool { return len(o.posts()) == 1 })
	got := o.posts()[0]
	if got["channel"] != "D0000AVY" || got["text"] != "you said: what is everyone doing?" || got["thread_ts"] != nil {
		t.Fatalf("it posted %v, want its answer in the DM and nothing added to it", got)
	}
	// An agent posts under its own name; a chief is the app, so it posts as the app.
	if got["username"] != nil || got["icon_url"] != nil {
		t.Fatalf("it posted under %v, want the app's own name and picture", got["username"])
	}
	if o.laptop.sentCount() != 0 {
		t.Fatal("the DM also went to an agent on a machine")
	}
}

func TestAMentionIsAnsweredInAThreadThatStaysTheChiefs(t *testing.T) {
	o := staffedOrg(t)
	o.ops(t)
	// A channel message that does not name the app is still nobody's.
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000AVY", "text": "lunch?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000030.000000"})
	o.slackEvent(t, "E2", map[string]any{"type": "message", "user": "U0000AVY", "text": "<@U0000BOT> who has the login bug?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000031.000000"})
	waitFor(t, "the answer to the mention", func() bool { return len(o.posts()) == 1 })
	if got := o.posts()[0]; got["channel"] != "C0000DEP" || got["thread_ts"] != "1700000031.000000" {
		t.Fatalf("it posted %v, want a reply in a thread under the mention", got)
	}
	// A reply in that thread needs no second mention.
	o.slackEvent(t, "E3", map[string]any{"type": "message", "user": "U0000AVY", "text": "and the signup one?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000032.000000", "thread_ts": "1700000031.000000"})
	waitFor(t, "the answer in the thread", func() bool { return len(o.posts()) == 2 })
	if got := o.posts()[1]; got["text"] != "you said: and the signup one?" || got["thread_ts"] != "1700000031.000000" {
		t.Fatalf("it posted %v, want the thread's next answer", got)
	}
}

func TestAnAgentsThreadStaysItsOwnWhileTheDMGoesToTheChief(t *testing.T) {
	o := staffedOrg(t)
	front := o.ops(t)
	ctx := context.Background()
	out, err := o.c.Send(ctx, pool.SendRequest{To: "@avyay", Text: "Which region?", Agent: "cc-00000001"})
	if err != nil {
		t.Fatal(err)
	}
	ts := strings.TrimPrefix(out.Results[0].ID, "slack:D0000AVY/")
	// The answer in the agent's thread is the agent's.
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000AVY", "text": "us-east", "channel": "D0000AVY", "channel_type": "im", "ts": "1700000041.000000", "thread_ts": ts})
	waitFor(t, "the thread reply to reach the agent", func() bool { return o.laptop.sentCount() == 1 })
	// Outside the thread, the DM is with the app: the chief gets it, told who may be waiting.
	o.dm(t, "E2", "actually eu-west", "1700000042.000000")
	got := said(t, o.c, front, "Slack message from")
	if !strings.Contains(got, "actually eu-west") || !strings.Contains(got, "Agent laptop/cc-00000001 last messaged this person") {
		t.Fatalf("the chief was told %q, want the message and the agent that may be waiting on the answer", got)
	}
	if o.laptop.sentCount() != 1 {
		t.Fatal("the DM outside the agent's thread reached the agent as well")
	}
}

func TestWithNoChiefAMentionNobodyWaitsOnIsToldSo(t *testing.T) {
	o := staffedOrg(t)
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000AVY", "text": "<@U0000BOT> status?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000050.000000"})
	waitFor(t, "a reply to the mention", func() bool { return len(o.posts()) == 1 })
	if got := o.posts()[0]; !strings.Contains(got["text"].(string), "No agent is waiting") {
		t.Fatalf("the mention got %v, want to be told nobody is waiting", got)
	}
}

func TestAnAgentAndTheChiefMessageEachOther(t *testing.T) {
	o := staffedOrg(t)
	front := o.ops(t)
	if _, err := o.c.Send(context.Background(), pool.SendRequest{Target: pool.Selector{ID: front}, Text: "the deploy is done", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the chief's answer to the agent", func() bool { return o.laptop.sentCount() == 1 })
	o.laptop.mu.Lock()
	defer o.laptop.mu.Unlock()
	// It answers as itself, so the agent's reply finds it again.
	if got := o.laptop.sent[0]; got.ID != "cc-00000001" || got.Text != "you said: the deploy is done" || got.ReplyTo != front {
		t.Fatalf("the agent got %+v, want the chief's answer, from %s", got, front)
	}
}

func TestATakenAwayToolIsNotTheChiefsToUse(t *testing.T) {
	o := staffedOrg(t)
	front := o.create(t, o.c, chief.Settings{Name: "ops", Deny: []string{"message_agent"}})
	ctx := context.Background()
	if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: front}, Text: "ping", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	// It still answers on Slack, which was not taken away; by then the agent's message is behind it.
	o.dm(t, "E1", "still there?", "1700000060.000000")
	waitFor(t, "the chief's answer on Slack", func() bool { return len(o.posts()) == 1 })
	if o.laptop.sentCount() != 0 {
		t.Fatal("it messaged an agent without the tool for it")
	}
}

func TestAChiefPostsOnlyInTheChannelsItWasGiven(t *testing.T) {
	o := staffedOrg(t)
	front := o.ops(t)
	ctx := context.Background()
	send := func(text string) {
		t.Helper()
		if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: front}, Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	send("post in C0000DEP: the deploy is out")
	if got := said(t, o.c, front, "tool message_slack:"); !strings.Contains(got, "refused") || !strings.Contains(got, "was not given Slack channel C0000DEP") {
		t.Fatalf("posting in a channel it was not given said %q, want it refused", got)
	}
	if len(o.posts()) != 0 {
		t.Fatalf("it posted %v in a channel it was not given", o.posts())
	}
	// Given the channel, it posts there.
	if err := o.c.Post(ctx, "chief/edit", chief.Settings{Name: "ops", Channels: []string{"C0000DEP"}}, nil); err != nil {
		t.Fatal(err)
	}
	send("post in C0000DEP: now it is out")
	waitFor(t, "the post in the channel it was given", func() bool { return len(o.posts()) == 1 })
	if got := o.posts()[0]; got["channel"] != "C0000DEP" || got["text"] != "now it is out" {
		t.Fatalf("it posted %v", got)
	}
}

func TestTrafficInAChannelDoesNotGiveAChiefThatChannel(t *testing.T) {
	o := staffedOrg(t)
	front := o.ops(t)
	// Messages the app does not take for the chief: nobody is addressing it in this channel.
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000AVY", "text": "lunch?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000030.000000"})
	time.Sleep(300 * time.Millisecond)
	if _, err := o.c.Send(context.Background(), pool.SendRequest{Target: pool.Selector{ID: front}, Text: "post in C0000DEP: hello"}); err != nil {
		t.Fatal(err)
	}
	if got := said(t, o.c, front, "tool message_slack:"); !strings.Contains(got, "refused") {
		t.Fatalf("posting in a channel that only had traffic said %q, want it refused", got)
	}
	if len(o.posts()) != 0 {
		t.Fatalf("it posted %v", o.posts())
	}
}

// people gives the laptop to Ada and a desk to Bob, each linked to their Slack account from their own
// machine, and returns the desk's client.
func (o *staffed) people(t *testing.T) (desk *fakeMachine, c pool.Client) {
	t.Helper()
	desk = &fakeMachine{name: "desk", agents: []pool.Agent{agent("desk", "cc-00000002", "/work/site", "main", "", "2026-11-17T10:00:00Z")}}
	c = o.join(desk)
	db := o.server.store.db
	for _, p := range []struct{ id, name, machine string }{{"u_ada", "Ada", "laptop"}, {"u_bob", "Bob", "desk"}} {
		if _, err := db.Exec(`INSERT INTO users (id, email, name, created_at) VALUES (?, ?, ?, ?)`, p.id, p.id+"@example.com", p.name, now()); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO machine_owners (org, machine, user_id) VALUES ('acme', ?, ?)`, p.machine, p.id); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	if err := o.c.Post(ctx, "slack/members", map[string]string{"op": "add", "user": "@avyay"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Post(ctx, "slack/members", map[string]string{"op": "add", "user": "@bob"}, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the desk's agents", func() bool { return len(o.server.agents("acme")) == 2 })
	return desk, c
}

func TestAPersonsDMGoesToTheirOwnChiefAndEveryoneElsesToTheOrgs(t *testing.T) {
	o := staffedOrg(t)
	o.people(t)
	org := o.ops(t)
	mine := o.create(t, o.c, chief.Settings{Name: "ada", Personal: true})
	o.dm(t, "E1", "what am I on today?", "1700000070.000000")
	if got := said(t, o.c, mine, "Slack message from"); !strings.Contains(got, "what am I on today?") {
		t.Fatalf("Ada's chief was told %q", got)
	}
	o.slackEvent(t, "E2", map[string]any{"type": "message", "user": "U0000BOB", "text": "who is on call?", "channel": "D0000BOB", "channel_type": "im", "ts": "1700000071.000000"})
	if got := said(t, o.c, org, "Slack message from"); !strings.Contains(got, "who is on call?") {
		t.Fatalf("the org's chief was told %q", got)
	}
	res, err := o.c.Read(context.Background(), org, pool.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(res.Entries, func(e pool.Entry) bool { return strings.Contains(e.Text, "what am I on today?") }) {
		t.Fatal("Ada's DM reached the org's chief too")
	}
}

func TestAPersonalChiefReachesOnlyItsPersonAndTheirMachines(t *testing.T) {
	o := staffedOrg(t)
	_, desk := o.people(t)
	mine := o.create(t, o.c, chief.Settings{Name: "ada", Personal: true})
	ctx := context.Background()
	send := func(c pool.Client, text string) error {
		_, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: mine}, Text: text})
		return err
	}
	// It reads the agents on Ada's machines, not Bob's.
	if err := send(o.c, "list agents"); err != nil {
		t.Fatal(err)
	}
	if got := said(t, o.c, mine, "tool list_agents:"); !strings.Contains(got, "laptop/cc-00000001") || strings.Contains(got, "desk/") {
		t.Fatalf("Ada's chief listed %q, want her laptop's agent and none of Bob's", got)
	}
	// It DMs Ada, and not Bob.
	if err := send(o.c, "post in @bob: hello"); err != nil {
		t.Fatal(err)
	}
	if got := said(t, o.c, mine, "tool message_slack:"); !strings.Contains(got, "messages only Ada directly") {
		t.Fatalf("DMing Bob said %q, want it refused", got)
	}
	if err := send(o.c, "post in @avyay: hello"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the DM to Ada", func() bool { return len(o.posts()) == 1 })
	// Bob's machines do not message it.
	if err := send(desk, "do this for me"); code(err) != "forbidden" {
		t.Fatalf("a message from Bob's machine: %v, want it refused", err)
	}
}

func TestAPersonalChiefIsItsPersonsToChange(t *testing.T) {
	o := staffedOrg(t)
	_, desk := o.people(t)
	o.create(t, o.c, chief.Settings{Name: "ada", Personal: true})
	ctx := context.Background()
	if err := desk.Post(ctx, "chief/edit", chief.Settings{Name: "ada", People: "org"}, nil); code(err) != "forbidden" {
		t.Fatalf("Bob changing Ada's chief: %v, want it refused", err)
	}
	if err := desk.Post(ctx, "chief/remove", map[string]string{"name": "ada"}, nil); code(err) != "forbidden" {
		t.Fatalf("Bob removing Ada's chief: %v, want it refused", err)
	}
	// A machine the org knows no person for makes no personal chief.
	nobody := o.join(&fakeMachine{name: "kiosk"})
	if err := nobody.Post(ctx, "chief/create", chief.Settings{Name: "kiosk", Personal: true, Key: "sk-ant-right"}, nil); code(err) != "forbidden" {
		t.Fatalf("a personal chief from a machine with no person: %v, want it refused", err)
	}
}

// fakeE2B serves E2B's control plane and every sandbox's envd: each command it runs says what it ran
// and on which sandbox.
type fakeE2B struct {
	mu      sync.Mutex
	made    int
	killed  []string
	connect int
}

func (f *fakeE2B) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == "POST" && r.URL.Path == "/v2/sandboxes":
		f.made++
		fmt.Fprintf(w, `{"sandboxID":"sbx%d","envdAccessToken":"tok"}`, f.made)
	case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/connect"):
		id := strings.Split(r.URL.Path, "/")[3]
		if slices.Contains(f.killed, id) {
			http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
			return
		}
		f.connect++
		fmt.Fprintf(w, `{"sandboxID":%q,"envdAccessToken":"tok"}`, id)
	case r.Method == "DELETE":
		f.killed = append(f.killed, strings.Split(r.URL.Path, "/")[2])
		w.WriteHeader(http.StatusNoContent)
	case r.URL.Path == "/process.Process/Start":
		body, _ := io.ReadAll(r.Body)
		var start struct {
			Process struct{ Args []string } `json:"process"`
		}
		_ = json.Unmarshal(body[5:], &start)
		ran := start.Process.Args[len(start.Process.Args)-1]
		w.Header().Set("Content-Type", "application/connect+json")
		frame := func(flags byte, v any) {
			b, _ := json.Marshal(v)
			head := []byte{flags, 0, 0, 0, 0}
			binary.BigEndian.PutUint32(head[1:], uint32(len(b)))
			_, _ = w.Write(append(head, b...))
		}
		frame(0, map[string]any{"event": map[string]any{"start": map[string]any{"pid": 7}}})
		frame(0, map[string]any{"event": map[string]any{"data": map[string]any{"stdout": []byte("ran " + ran + " on " + r.Header.Get("E2b-Sandbox-Id") + "\n")}}})
		frame(0, map[string]any{"event": map[string]any{"end": map[string]any{"exited": true}}})
		frame(2, map[string]any{})
	default:
		http.NotFound(w, r)
	}
}

func TestAChiefsComputerIsItsOwnSandboxKeptBetweenMessagesAndThrownAwayWithIt(t *testing.T) {
	e2b := &fakeE2B{}
	srv := httptest.NewServer(e2b)
	t.Cleanup(srv.Close)
	to, _ := url.Parse(srv.URL)
	ext := newChief(t, t.TempDir())
	ext.Sandbox = &sandbox.E2B{Key: "e2b-server-key", API: srv.URL, HTTP: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		// Every sandbox's envd is the fake too.
		r.URL.Scheme, r.URL.Host = to.Scheme, to.Host
		return http.DefaultTransport.RoundTrip(r)
	})}}
	o := staffedOrg(t, ext)
	front := o.ops(t)
	ctx := context.Background()
	for _, text := range []string{"run: echo one", "run: echo two"} {
		if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: front}, Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "both commands to run", func() bool {
		res, err := o.c.Read(ctx, front, pool.ReadOptions{})
		return err == nil && slices.ContainsFunc(res.Entries, func(e pool.Entry) bool { return strings.Contains(e.Text, "ran echo two on sbx1") })
	})
	if got := said(t, o.c, front, "tool bash:"); !strings.Contains(got, "exit code 0") {
		t.Fatalf("the command said %q, want its output and exit code", got)
	}
	e2b.mu.Lock()
	made := e2b.made
	e2b.mu.Unlock()
	if made != 1 {
		t.Fatalf("made %d sandboxes for two commands, want one kept between them", made)
	}
	// Without a computer, it has no shell, and the one it had is thrown away.
	if err := o.c.Post(ctx, "chief/edit", chief.Settings{Name: "ops", Sandbox: new(bool)}, nil); err != nil {
		t.Fatal(err)
	}
	e2b.mu.Lock()
	killed := slices.Clone(e2b.killed)
	e2b.mu.Unlock()
	if !slices.Contains(killed, "sbx1") {
		t.Fatalf("taking its computer away left the sandbox; killed %v", killed)
	}
	if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: front}, Text: "run: echo three"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the command without a computer", func() bool {
		res, err := o.c.Read(ctx, front, pool.ReadOptions{})
		return err == nil && slices.ContainsFunc(res.Entries, func(e pool.Entry) bool { return e.Text == "tool bash: no such tool" })
	})
	// Given one again, it gets a new one, which goes with it when it is removed.
	on := true
	if err := o.c.Post(ctx, "chief/edit", chief.Settings{Name: "ops", Sandbox: &on}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: front}, Text: "run: echo four"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the command on a new computer", func() bool {
		res, err := o.c.Read(ctx, front, pool.ReadOptions{})
		return err == nil && slices.ContainsFunc(res.Entries, func(e pool.Entry) bool { return strings.Contains(e.Text, "ran echo four on sbx2") })
	})
	if err := o.c.Post(ctx, "chief/remove", map[string]string{"name": "ops"}, nil); err != nil {
		t.Fatal(err)
	}
	e2b.mu.Lock()
	defer e2b.mu.Unlock()
	if !slices.Contains(e2b.killed, "sbx2") {
		t.Fatalf("removing the chief left its sandbox; killed %v", e2b.killed)
	}
	// It is not listed afterwards, not even as an offline agent.
	waitFor(t, "the removed chief to leave the org's agent list", func() bool {
		list, err := o.server.store.Agents("acme")
		return err == nil && !slices.ContainsFunc(list, func(a pool.Agent) bool { return a.ID == front })
	})
}

func TestMakingAChiefTriesTheModelAndKeepsTheKeySealed(t *testing.T) {
	o := staffedOrg(t)
	ctx := context.Background()
	err := o.c.Post(ctx, "chief/create", chief.Settings{Name: "ops", Key: "sk-ant-wrong"}, nil)
	if err == nil || !strings.Contains(err.Error(), "invalid x-api-key") {
		t.Fatalf("a key its provider refuses made a chief, or did not say why: %v", err)
	}
	var l chief.List
	if err := o.c.Post(ctx, "chief/list", struct{}{}, &l); err != nil || len(l.Chiefs) != 0 {
		t.Fatalf("after a refused key the org has chiefs: %+v %v", l, err)
	}
	// With no key, and none of the server's, the org is asked for one.
	if err := o.c.Post(ctx, "chief/create", chief.Settings{Name: "ops"}, nil); code(err) != "key_required" {
		t.Fatalf("making one with no key anywhere: %v, want key_required", err)
	}
	o.ops(t)
	var saved string
	if err := o.server.store.db.QueryRow(`SELECT data FROM extension_state WHERE name = 'chief' AND org = 'acme'`).Scan(&saved); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(saved, "sk-ant-right") {
		t.Fatal("the org's model key is stored in the clear")
	}
}

// staff makes a chief of staff on a plain org, from c, and returns its agent ID.
func staff(t *testing.T, c pool.Client) string {
	t.Helper()
	var st chief.Status
	if err := c.Post(context.Background(), "chief/create", chief.Settings{Name: "ops", Key: "sk-ant-right"}, &st); err != nil {
		t.Fatal(err)
	}
	return st.Agent
}

func TestTheChiefKeepsItsConversationOnAnotherServer(t *testing.T) {
	store := testStore(t)
	first := newOrgOn(t, store, newChief(t, t.TempDir()))
	c := first.join(&fakeMachine{name: "laptop"})
	ctx := context.Background()
	agent := staff(t, c)
	if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "remember the launch is Friday"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the chief to finish the message", func() bool { return handledOnce(c, agent, "remember the launch is Friday") && waiting(c) == 0 })
	first.stop()

	// Another server, with a disk of its own, takes the chief over.
	second := newOrgOn(t, store, newChief(t, t.TempDir()))
	c.Server = second.srv.URL
	waitFor(t, "the conversation on the second server", func() bool { return handledOnce(c, agent, "remember the launch is Friday") })
}

// waiting is how many messages the org's chief has not finished with.
func waiting(c pool.Client) int {
	var l chief.List
	if c.Post(context.Background(), "chief/list", struct{}{}, &l) != nil || len(l.Chiefs) == 0 {
		return -1
	}
	return l.Chiefs[0].Waiting
}

// handledOnce reports whether the chief's transcript holds a message once, and its answer.
func handledOnce(c pool.Client, agent, text string) bool {
	res, err := c.Read(context.Background(), agent, pool.ReadOptions{})
	if err != nil {
		return false
	}
	asked, answered := 0, false
	for _, e := range res.Entries {
		if e.Type == "user" && strings.HasSuffix(e.Text, "\n\n"+text) {
			asked++
		}
		answered = answered || e.Text == "handled: "+text
	}
	return asked == 1 && answered
}

func TestAMessageAServerStoppedInTheMiddleOfIsCarriedOnByTheNext(t *testing.T) {
	store := testStore(t)
	stalling := newFakeWorker(t)
	stalling.stall, stalling.stalled = true, make(chan struct{})
	one := newChief(t, "")
	one.Worker = stalling.URL
	first := newOrgOn(t, store, one)
	c := first.join(&fakeMachine{name: "laptop"})
	ctx := context.Background()
	agent := staff(t, c)
	if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "stall once"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stalling.stalled:
	case <-time.After(10 * time.Second):
		t.Fatal("the model was never asked")
	}
	first.stop()

	// The next server has nothing of the first's: the message and what the first had of it are in the
	// database, so the message is carried on with, not begun again.
	second := newOrgOn(t, store, newChief(t, ""))
	c.Server = second.srv.URL
	waitFor(t, "the next server to finish the message", func() bool { return handledOnce(c, agent, "stall once") })
}

func TestAHostedMachinesCredentialEndsWithItsHosting(t *testing.T) {
	o := newOrg(t)
	ctx, stop := context.WithCancel(context.Background())
	name := chief.Machine("ops")
	h, err := o.server.hostMachine(ctx, "acme", name, &fakeMachine{name: name})
	if err != nil {
		t.Fatal(err)
	}
	c := pool.Client{Membership: pool.Membership{Server: o.srv.URL, Org: "acme", Machine: name, Credential: h.Credential}}
	if _, err := c.List(context.Background(), pool.Selector{All: true}); err != nil {
		t.Fatalf("the hosted machine's own call was refused: %v", err)
	}
	stop()
	waitFor(t, "the credential to stop working", func() bool {
		_, err := c.List(context.Background(), pool.Selector{All: true})
		return err != nil
	})
}

func TestNoComputerJoinsUnderAChiefsName(t *testing.T) {
	o := newOrg(t)
	_, err := pool.Join(context.Background(), nil, o.srv.URL, o.token, chief.Machine("ops"))
	if err == nil || !strings.Contains(err.Error(), "kept for the org's chiefs of staff") {
		t.Fatalf("joining as %s: %v, want it refused as a chief's name", chief.Machine("ops"), err)
	}
}

// On a tailnet a machine's credential works only from its own device. A chief's machine is the
// server's own and has no device, and its host calls the server over loopback, where the tailnet
// vouches for nobody.
func TestOnATailnetTheHostedMachineReachesItsServerWithNoDevice(t *testing.T) {
	f := newTailnet(t)
	ada := f.start(adaLaptop, "acme", "ada-laptop")
	if code := f.lists(nil, ada); code != http.StatusUnauthorized {
		t.Fatalf("a machine's credential from no device: %d, want it refused", code)
	}
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	name := chief.Machine("ops")
	h, err := f.server.hostMachine(ctx, "acme", name, &fakeMachine{name: name})
	if err != nil {
		t.Fatal(err)
	}
	if code := f.lists(nil, pool.JoinResponse{Org: "acme", Machine: name, Credential: h.Credential}); code != http.StatusOK {
		t.Fatalf("the hosted machine's own call, from no device: %d", code)
	}
}

// Behind a load balancer, two servers share one database, and a chief runs on one of them.
func TestTwoServersRunOneChiefAndTheOtherTakesItOver(t *testing.T) {
	if os.Getenv("CONTEXT_DROP_TEST_POSTGRES") == "" {
		t.Skip("set CONTEXT_DROP_TEST_POSTGRES to run tests against Postgres")
	}
	addr := testDatabase(t)
	server := func() *org {
		st, err := OpenStore(addr)
		if err != nil {
			t.Fatal(err)
		}
		st.SetSealKey("token-key")
		t.Cleanup(func() { st.Close() })
		return newOrgOn(t, st, newChief(t, t.TempDir()))
	}
	a, b := server(), server()
	c := a.join(&fakeMachine{name: "laptop"})
	ctx := context.Background()
	agent := staff(t, c)
	hosts := func(o *org) bool {
		server, found, err := o.server.store.Where("acme", chief.Machine("ops"))
		return err == nil && found && server == o.server.ID
	}
	finished := func(c pool.Client, text string) func() bool {
		return func() bool { return handledOnce(c, agent, text) && waiting(c) == 0 }
	}
	waitFor(t, "one server to run the chief", func() bool { return hosts(a) != hosts(b) })
	// A message through either server reaches it where it runs.
	for _, via := range []*org{a, b} {
		text := "through " + via.srv.URL
		if _, err := on(c, via).Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: text}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the chief to finish a message sent "+text, finished(on(c, via), text))
	}
	if hosts(a) == hosts(b) {
		t.Fatalf("server a runs it: %v, server b runs it: %v; want exactly one", hosts(a), hosts(b))
	}
	// The server that ran it stops; the other takes it over, conversation and all.
	running, left := a, b
	if hosts(b) {
		running, left = b, a
	}
	running.stop()
	if _, err := on(c, left).Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "after the move"}); err != nil {
		// It may be mid-takeover: the message is sent once it is up.
		waitFor(t, "the other server to take the chief", func() bool {
			_, err := on(c, left).Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "after the move"})
			return err == nil
		})
	}
	waitFor(t, "the chief to finish a message on the other server", finished(on(c, left), "after the move"))
	if !finished(on(c, left), "through "+a.srv.URL)() {
		t.Fatal("the chief lost its conversation when it moved")
	}
}

func TestAChiefAnswersTheNextMessageAfterItsModelFailedInTheMiddleOfOne(t *testing.T) {
	o := newOrg(t, newChief(t, ""))
	c := o.join(&fakeMachine{name: "laptop"})
	agent := staff(t, c)
	ctx := context.Background()
	// The model fails after a tool call, with the call's result in the conversation.
	if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "post in C0000DEP: break"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the failed message to be let go", func() bool { return waiting(c) == 0 })
	if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "after"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the answer after the failure", func() bool { return handledOnce(c, agent, "after") })
}

func TestAServerWithNoWorkerRunsNoChiefsAndSaysWhy(t *testing.T) {
	o := newOrg(t, &chief.Ext{Every: 20 * time.Millisecond})
	c := o.join(&fakeMachine{name: "laptop"})
	err := c.Post(context.Background(), "chief/create", chief.Settings{Name: "ops", Key: "sk-ant-right"}, nil)
	if code(err) != "no_worker" || !strings.Contains(err.Error(), "CONTEXT_DROP_CHIEF_WORKER") {
		t.Fatalf("making a chief with no worker: %v, want no_worker, naming the setting", err)
	}
}

// A chief's own calls (its log and its tools) carry a credential that any server sharing the database
// knows, since the worker reaches whichever server the load balancer gives it.
func TestAHostedMachinesCredentialIsKnownToEveryServerAndEndsWithItsHosting(t *testing.T) {
	store := testStore(t)
	a, b := newOrgOn(t, store), newOrgOn(t, store)
	ctx, stop := context.WithCancel(context.Background())
	name := chief.Machine("ops")
	h, err := a.server.hostMachine(ctx, "acme", name, &fakeMachine{name: name})
	if err != nil {
		t.Fatal(err)
	}
	via := func(o *org) pool.Client {
		return pool.Client{Membership: pool.Membership{Server: o.srv.URL, Org: "acme", Machine: name, Credential: h.Credential}}
	}
	for _, o := range []*org{a, b} {
		if _, err := via(o).List(context.Background(), pool.Selector{All: true}); err != nil {
			t.Fatalf("the hosted machine's call to %s was refused: %v", o.srv.URL, err)
		}
	}
	stop()
	waitFor(t, "the credential to stop working on the other server", func() bool {
		_, err := via(b).List(context.Background(), pool.Selector{All: true})
		return err != nil
	})
}

func TestAMessageWaitsOutAWorkerThatIsDownAndIsAnsweredOnce(t *testing.T) {
	worker := newFakeWorker(t)
	ext := newChief(t, "")
	ext.Worker = worker.URL
	o := newOrg(t, ext)
	c := o.join(&fakeMachine{name: "laptop"})
	agent := staff(t, c)
	worker.down.Store(3)
	if _, err := c.Send(context.Background(), pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "hold on"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the message to be answered once the worker is back", func() bool { return handledOnce(c, agent, "hold on") && waiting(c) == 0 })
}
