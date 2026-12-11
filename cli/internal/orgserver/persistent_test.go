package orgserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/extensions/slack"
	"contextdrop.dev/context-drop/internal/persistent"
	"contextdrop.dev/context-drop/internal/pool"
)

// A persistent agent's tests run it against a stand-in for the persistent agents' worker (agents-worker), which runs
// pi-durable and a model. The stand-in has no intelligence. Like the worker, it keeps nothing of its own: a
// persistent agent's conversation is the log it reads and writes on the server. It does what a model would be told
// to: it answers a Slack message with message_slack and an agent with message_agent (but not an answer), and does what a
// message spells out ("run: CMD", "post in TO: TEXT", "read CHANNEL", "tell AGENT: TEXT", "start HARNESS on MACHINE as NAME: PROMPT", "list agents"), by calling the tool as the persistent agent, and
// says what the tool said back as "tool NAME: RESULT". Every other message is answered "handled: TEXT".
// The server checks and runs each tool call, as it does for the real worker's.

const workerSecret = "worker-secret"

type fakeWorker struct {
	*httptest.Server
	// stall makes the worker hang, once, on a message that says "stall once", as when the worker or the
	// server running the persistent agent is stopped in the middle of it. stalled is closed when it does,
	// and closing resume lets the message go on, as one that only took long.
	stall   bool
	stalled chan struct{}
	resume  chan struct{}
	once    sync.Once
	// down makes the worker refuse that many turns, as a worker that is starting or being replaced does.
	down atomic.Int32
	// killed are the computers it was told to throw away, as "persistent agent in key".
	mu     sync.Mutex
	killed []string
	// turns are the messages it was given, with the model and key each came with.
	turns []workerTurn
	// reads counts the reads of a conversation it was asked for, and held, while set, keeps each one waiting
	// until it is closed, as a worker that has to be sent a long log does.
	reads atomic.Int32
	held  chan struct{}
}

// hold makes the worker's reads wait until the returned func lets them go.
func (f *fakeWorker) hold() (release func()) {
	gate := make(chan struct{})
	f.mu.Lock()
	f.held = gate
	f.mu.Unlock()
	return func() {
		f.mu.Lock()
		f.held = nil
		f.mu.Unlock()
		close(gate)
	}
}

// workerTurn is one message as the server gave it to the worker.
type workerTurn struct {
	Agent, Text, Key string
	Model            workerModel
	Images           []workerImage
	// Token is the credential the worker reaches the server with, as the persistent agent.
	Token string
}

// workerImage is an image a message came with, as the server gave it to the worker.
type workerImage struct {
	Data     string
	MimeType string `json:"mime_type"`
	Name     string
}

type workerModel struct {
	Provider, Model string
	BaseURL         string `json:"base_url"`
}

// given is the messages the worker was given so far.
func (f *fakeWorker) given() []workerTurn {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.turns)
}

// computer is a persistent agent's computer as the server names it to the worker: the E2B account it is in.
type computer struct{ Key, Template string }

var (
	channelRE = regexp.MustCompile(`(?m)^channel: (\S+)$`)
	threadRE  = regexp.MustCompile(`(?m)^thread: (\S+)$`)
	fromAgent = regexp.MustCompile(`From agent (\S+)\.`)
	postInRE  = regexp.MustCompile(`^post in (\S+): (.*)$`)
	readRE    = regexp.MustCompile(`^read (\S+)$`)
	startRE   = regexp.MustCompile(`^start (\S+) on (\S+?)(?: in (\S+))?(?: as ([^:]+))?: (.*)$`)
	listRE    = regexp.MustCompile(`^sessions on (\S+)$`)
	fromApp   = regexp.MustCompile(`From the app "[^"]*" over the API`)
	tellRE    = regexp.MustCompile(`^tell (\S+): (.*)$`)
)

// entry is what the stand-in keeps in the persistent agent's log, and what the worker reads out of it.
type entry struct {
	Role   string `json:"role"`
	Job    string `json:"job,omitempty"`
	Text   string `json:"text,omitempty"`
	Name   string `json:"name,omitempty"`
	Input  string `json:"input,omitempty"`
	Result string `json:"result,omitempty"`
	Failed bool   `json:"failed,omitempty"`
	// Images are the images a message came with, kept with it in the conversation as pi-durable keeps them.
	Images []workerImage `json:"images,omitempty"`
}

func newFakeWorker(t *testing.T) *fakeWorker {
	f := &fakeWorker{}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

// logAt is a persistent agent's log, as the server holds it.
type logAt struct {
	api, org, token string
	last            int64
	entries         []entry
}

func (l *logAt) call(path string, in, out any) (int, error) {
	raw, _ := json.Marshal(in)
	req, _ := http.NewRequest(http.MethodPost, l.api+"/v1/"+l.org+"/agents/"+path, bytes.NewReader(raw))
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
	if r.Header.Get("X-Agents-Token") != workerSecret {
		send(http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	var in struct {
		Org, Agent, ID, Text, API, Token, Key, System string
		Model                                         workerModel
		Tools                                         []struct{ Name string }
		Computer                                      *computer
		Images                                        []workerImage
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
	case "/v1/computer/check":
		// One key E2B will not take.
		failed := ""
		if in.Key == "e2b-wrong" {
			failed = "401: Invalid API key"
		}
		send(http.StatusOK, map[string]string{"failed": failed})
	case "/v1/computer/kill":
		f.mu.Lock()
		f.killed = append(f.killed, in.Agent+" in "+in.Key)
		f.mu.Unlock()
		send(http.StatusOK, struct{}{})
	case "/v1/read":
		f.reads.Add(1)
		f.mu.Lock()
		gate := f.held
		f.mu.Unlock()
		if gate != nil {
			<-gate
		}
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
		f.mu.Lock()
		f.turns = append(f.turns, workerTurn{Agent: in.Agent, Text: in.Text, Key: in.Key, Model: in.Model, Images: in.Images, Token: in.Token})
		f.mu.Unlock()
		failed, code, err := f.turn(r.Context(), log, in.ID, in.Text, in.Tools, in.Computer, in.Images)
		switch {
		case code == http.StatusConflict:
			send(http.StatusConflict, map[string]any{"error": "another server is writing this persistent agent's conversation", "written": true})
		case err != nil:
			send(http.StatusInternalServerError, map[string]string{"error": err.Error()})
		default:
			send(http.StatusOK, map[string]string{"failed": failed})
		}
	default:
		send(http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

func (f *fakeWorker) turn(ctx context.Context, log *logAt, id, text string, tools []struct{ Name string }, box *computer, images []workerImage) (failed string, code int, err error) {
	if err := log.load(); err != nil {
		return "", 0, err
	}
	// Sending a message twice runs it once.
	at := slices.IndexFunc(log.entries, func(e entry) bool { return e.Role == "user" && e.Job == id })
	if at < 0 {
		if code, err := log.add(entry{Role: "user", Job: id, Text: text, Images: images}); err != nil {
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
			select {
			case <-f.resume:
			case <-ctx.Done():
				return "", 0, ctx.Err()
			}
		}
	}
	// "force …" calls the tool whether or not the turn was given it, as a worker that ignored the list
	// would: the server refuses it.
	said, force := strings.CutPrefix(said, "force ")
	name, args := "", map[string]any{}
	switch m := postInRE.FindStringSubmatch(said); {
	case strings.HasPrefix(said, "app: "):
		name, args = "message_app", map[string]any{"text": strings.TrimPrefix(said, "app: ")}
	case strings.HasPrefix(said, "run: "):
		name, args = "bash", map[string]any{"command": strings.TrimPrefix(said, "run: ")}
	case m != nil:
		name, args = "message_slack", map[string]any{"to": m[1], "text": m[2]}
	case readRE.MatchString(said):
		name, args = "read_slack", map[string]any{"channel": readRE.FindStringSubmatch(said)[1]}
	case startRE.MatchString(said):
		m := startRE.FindStringSubmatch(said)
		name, args = "start_agent", map[string]any{"harness": m[1], "machine": m[2], "prompt": m[5]}
		if m[3] != "" {
			args["session"] = m[3]
		}
		if m[4] != "" {
			args["name"] = m[4]
		}
	case strings.HasPrefix(said, "call "):
		// A tool called with its arguments as written: "call start_agent {...}".
		var raw string
		name, raw, _ = strings.Cut(strings.TrimPrefix(said, "call "), " ")
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			return done(entry{Role: "assistant", Text: "bad call: " + err.Error()})
		}
	case listRE.MatchString(said):
		name, args = "list_sessions", map[string]any{"machine": listRE.FindStringSubmatch(said)[1]}
	case said == "list agents":
		name = "list_agents"
	case tellRE.MatchString(said):
		m := tellRE.FindStringSubmatch(said)
		name, args = "message_agent", map[string]any{"id": m[1], "text": m[2]}
	case channelRE.MatchString(text):
		name, args = "message_slack", map[string]any{"to": channelRE.FindStringSubmatch(text)[1], "text": "you said: " + said}
		if m := threadRE.FindStringSubmatch(text); m != nil {
			args["thread"] = m[1]
		}
	case fromAgent.MatchString(text) && !strings.HasPrefix(said, "you said: "):
		// An answer is the end of it: like a model, the stand-in does not answer an answer.
		name, args = "message_agent", map[string]any{"id": fromAgent.FindStringSubmatch(text)[1], "text": "you said: " + said}
	case fromApp.MatchString(text):
		name, args = "message_app", map[string]any{"text": "you said: " + said}
	default:
		return done(entry{Role: "assistant", Text: "handled: " + said})
	}
	if !given[name] && !force {
		return done(entry{Role: "assistant", Text: "tool " + name + ": no such tool"})
	}
	// A call the log already has the result of is not made again.
	var result entry
	if i := slices.IndexFunc(log.entries[at+1:], func(e entry) bool { return e.Role == "tool" }); i >= 0 {
		result = log.entries[at+1+i]
	} else if name == "bash" {
		// The worker runs its computer's tools itself, in the E2B account the server named.
		result = entry{Role: "tool", Name: name, Result: "no computer"}
		if box != nil {
			result.Result = "ran " + args["command"].(string) + " in " + box.Key
		}
		if code, err := log.add(result); err != nil {
			return "", code, err
		}
	} else {
		raw, _ := json.Marshal(args)
		result = entry{Role: "tool", Name: name, Input: string(raw)}
		body, _ := json.Marshal(map[string]any{"tool": name, "args": args, "turn": id})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, log.api+"/v1/"+log.org+"/agents/tool", bytes.NewReader(body))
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

// staffed is an org on Slack whose server can run persistent agents, with one laptop agent.
type staffed struct {
	*org
	slack  *fakeSlack
	ext    *slack.Ext
	laptop *fakeMachine
	c      pool.Client
}

// newAgents is a persistent agent extension whose worker is the stand-in.
func newAgents(t *testing.T, _ string) *persistent.Ext {
	w := newFakeWorker(t)
	fakeWorkers.Store(w.URL, w)
	// Every persistent agent has a computer, so the server here has an E2B account for them, as a hosted one does.
	return &persistent.Ext{Every: 20 * time.Millisecond, Retry: 20 * time.Millisecond, Worker: w.URL, WorkerToken: workerSecret, E2BKey: "e2b-server-key"}
}

// fakeWorkers are the stand-ins newAgents made, by address.
var fakeWorkers sync.Map

func fakeWorkerOf(t *testing.T, ext *persistent.Ext) *fakeWorker {
	w, ok := fakeWorkers.Load(ext.Worker)
	if !ok {
		t.Fatalf("no stand-in worker at %s", ext.Worker)
	}
	return w.(*fakeWorker)
}

func staffedOrg(t *testing.T, exts ...*persistent.Ext) *staffed {
	t.Helper()
	return newStaffed(t, true, exts...)
}

// newStaffed is staffedOrg, with the org's app installed in the workspace only when installed is set.
func newStaffed(t *testing.T, installed bool, exts ...*persistent.Ext) *staffed {
	t.Helper()
	fs := &fakeSlack{}
	api := httptest.NewServer(fs)
	t.Cleanup(api.Close)
	ext := &slack.Ext{ClientID: "cid", ClientSecret: "csecret", SigningSecret: "signing", API: api.URL}
	dir := t.TempDir()
	ch := newAgents(t, dir)
	if len(exts) > 0 {
		ch = exts[0]
	}
	o := newOrg(t, ext, ch)
	if installed {
		if err := ext.Connect(slack.Workspace{Org: "acme", TeamID: "T1", TeamName: "Acme", BotUserID: "U0000BOT"}, "xoxb-secret"); err != nil {
			t.Fatal(err)
		}
	}
	laptop := &fakeMachine{name: "laptop", agents: []pool.Agent{agent("laptop", "cc-00000001", "/work/app", "main", "", "2026-11-17T10:00:00Z")}}
	c := o.join(laptop)
	waitFor(t, "the laptop's agents", func() bool { return len(o.server.agents("acme")) == 1 })
	return &staffed{org: o, slack: fs, ext: ext, laptop: laptop, c: c}
}

// create makes a persistent agent from c, with a key of the org's own unless the settings name one, and
// waits until it is listed.
func (o *staffed) create(t *testing.T, c pool.Client, in persistent.Settings) string {
	t.Helper()
	if in.Key == "" {
		in.Key = "sk-ant-right"
	}
	var st persistent.Status
	if err := c.Post(context.Background(), "agents/create", in, &st); err != nil {
		t.Fatal(err)
	}
	if machine, _, ok := pool.SplitID(st.Agent); !ok || machine != persistent.Machine(in.Name) {
		t.Fatalf("made, the status is %+v", st)
	}
	waitFor(t, "the persistent agent among the org's agents", func() bool {
		return slices.ContainsFunc(o.server.agents("acme"), func(a pool.Agent) bool { return a.ID == st.Agent && a.Status != pool.StatusOffline })
	})
	return st.Agent
}

// ops makes the org's persistent agent, ops, from the laptop.
func (o *staffed) ops(t *testing.T) string { return o.create(t, o.c, persistent.Settings{Name: "ops"}) }

// posts are the messages the app posted on Slack.
func (o *staffed) posts() []map[string]any { return o.slack.called("chat.postMessage") }

func (o *staffed) dm(t *testing.T, id, text, ts string) {
	t.Helper()
	o.slackEvent(t, id, map[string]any{"type": "message", "user": "U0000ALX", "text": text, "channel": "D0000ALX", "channel_type": "im", "ts": ts})
}

// said returns the persistent agent's transcript entry that starts with prefix, once there is one.
func said(t *testing.T, c pool.Client, agent, prefix string) string {
	t.Helper()
	var got string
	waitFor(t, "the persistent agent's "+prefix, func() bool {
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

func TestADMToTheAppIsAnsweredByThePersistentAgentAsTheApp(t *testing.T) {
	o := staffedOrg(t)
	o.ops(t)
	o.dm(t, "E1", "what is everyone doing?", "1700000020.000000")
	waitFor(t, "the persistent agent's answer on Slack", func() bool { return len(o.posts()) == 1 })
	got := o.posts()[0]
	if got["channel"] != "D0000ALX" || got["text"] != "you said: what is everyone doing?" || got["thread_ts"] != nil {
		t.Fatalf("it posted %v, want its answer in the DM and nothing added to it", got)
	}
	// An agent posts under its own name; a persistent agent is the app, so it posts as the app.
	if got["username"] != nil || got["icon_url"] != nil {
		t.Fatalf("it posted under %v, want the app's own name and picture", got["username"])
	}
	if o.laptop.sentCount() != 0 {
		t.Fatal("the DM also went to an agent on a machine")
	}
}

func TestAMentionIsAnsweredInAThreadThatStaysThePersistentAgents(t *testing.T) {
	o := staffedOrg(t)
	o.ops(t)
	// A channel message that does not name the app is still nobody's.
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "lunch?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000030.000000"})
	o.slackEvent(t, "E2", map[string]any{"type": "message", "user": "U0000ALX", "text": "<@U0000BOT> who has the login bug?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000031.000000"})
	waitFor(t, "the answer to the mention", func() bool { return len(o.posts()) == 1 })
	if got := o.posts()[0]; got["channel"] != "C0000DEP" || got["thread_ts"] != "1700000031.000000" {
		t.Fatalf("it posted %v, want a reply in a thread under the mention", got)
	}
	// A reply in that thread needs no second mention. (The thread is the persistent agent's once its answer is
	// routed, a moment after Slack has it.)
	waitFor(t, "the thread to be routed to the persistent agent", func() bool {
		var st struct{ Routes []struct{ TS string } }
		ok, _ := o.server.store.GetExtension("slack", "acme", &st)
		return ok && slices.ContainsFunc(st.Routes, func(r struct{ TS string }) bool { return r.TS == "1700000031.000000" })
	})
	o.slackEvent(t, "E3", map[string]any{"type": "message", "user": "U0000ALX", "text": "and the signup one?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000032.000000", "thread_ts": "1700000031.000000"})
	waitFor(t, "the answer in the thread", func() bool { return len(o.posts()) == 2 })
	if got := o.posts()[1]; got["text"] != "you said: and the signup one?" || got["thread_ts"] != "1700000031.000000" {
		t.Fatalf("it posted %v, want the thread's next answer", got)
	}
}

func TestAnAgentsThreadStaysItsOwnWhileTheDMGoesToThePersistentAgent(t *testing.T) {
	o := staffedOrg(t)
	front := o.ops(t)
	ctx := context.Background()
	out, err := o.c.Send(ctx, pool.SendRequest{To: "@alex", Text: "Which region?", Agent: "cc-00000001"})
	if err != nil {
		t.Fatal(err)
	}
	ts := strings.TrimPrefix(out.Results[0].ID, "slack:D0000ALX/")
	// The answer in the agent's thread is the agent's.
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "us-east", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000041.000000", "thread_ts": ts})
	waitFor(t, "the thread reply to reach the agent", func() bool { return o.laptop.sentCount() == 1 })
	// Outside the thread, the DM is with the app: the persistent agent gets it, told who may be waiting.
	o.dm(t, "E2", "actually eu-west", "1700000042.000000")
	got := said(t, o.c, front, "Slack message from")
	if !strings.Contains(got, "actually eu-west") || !strings.Contains(got, "Agent laptop/cc-00000001 last messaged this person") {
		t.Fatalf("the persistent agent was told %q, want the message and the agent that may be waiting on the answer", got)
	}
	if o.laptop.sentCount() != 1 {
		t.Fatal("the DM outside the agent's thread reached the agent as well")
	}
}

func TestWithNoPersistentAgentAMentionNobodyWaitsOnIsToldSo(t *testing.T) {
	o := staffedOrg(t)
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "<@U0000BOT> status?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000050.000000"})
	waitFor(t, "a reply to the mention", func() bool { return len(o.posts()) == 1 })
	if got := o.posts()[0]; !strings.Contains(got["text"].(string), "No agent is waiting") {
		t.Fatalf("the mention got %v, want to be told nobody is waiting", got)
	}
}

func TestAnAgentAndThePersistentAgentMessageEachOther(t *testing.T) {
	o := staffedOrg(t)
	front := o.ops(t)
	if _, err := o.c.Send(context.Background(), pool.SendRequest{Target: pool.Selector{ID: front}, Text: "the deploy is done", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the persistent agent's answer to the agent", func() bool { return o.laptop.sentCount() == 1 })
	o.laptop.mu.Lock()
	defer o.laptop.mu.Unlock()
	// It answers as itself, so the agent's reply finds it again.
	if got := o.laptop.sent[0]; got.ID != "cc-00000001" || got.Text != "you said: the deploy is done" || got.ReplyTo != front {
		t.Fatalf("the agent got %+v, want the persistent agent's answer, from %s", got, front)
	}
}

func TestATakenAwayToolIsNotThePersistentAgentsToUse(t *testing.T) {
	o := staffedOrg(t)
	front := o.create(t, o.c, persistent.Settings{Name: "ops", Deny: []string{"message_agent"}})
	ctx := context.Background()
	if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: front}, Text: "ping", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	// It still answers on Slack, which was not taken away; by then the agent's message is behind it.
	o.dm(t, "E1", "still there?", "1700000060.000000")
	waitFor(t, "the persistent agent's answer on Slack", func() bool { return len(o.posts()) == 1 })
	if o.laptop.sentCount() != 0 {
		t.Fatal("it messaged an agent without the tool for it")
	}
}

func TestAPersistentAgentPostsOnlyInTheChannelsItWasGiven(t *testing.T) {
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
	if err := o.c.Post(ctx, "agents/edit", persistent.Settings{Name: "ops", Channels: []string{"C0000DEP"}}, nil); err != nil {
		t.Fatal(err)
	}
	send("post in C0000DEP: now it is out")
	waitFor(t, "the post in the channel it was given", func() bool { return len(o.posts()) == 1 })
	if got := o.posts()[0]; got["channel"] != "C0000DEP" || got["text"] != "now it is out" {
		t.Fatalf("it posted %v", got)
	}
}

func TestTrafficInAChannelDoesNotGiveAPersistentAgentThatChannel(t *testing.T) {
	o := staffedOrg(t)
	front := o.ops(t)
	// Messages the app does not take for the persistent agent: nobody is addressing it in this channel.
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "lunch?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000030.000000"})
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
	if err := o.c.Post(ctx, "slack/members", map[string]string{"op": "add", "user": "@alex"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Post(ctx, "slack/members", map[string]string{"op": "add", "user": "@bob"}, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the desk's agents", func() bool { return len(o.server.agents("acme")) == 2 })
	return desk, c
}

func TestAPersonsDMGoesToTheirOwnPersistentAgentAndEveryoneElsesToTheOrgs(t *testing.T) {
	o := staffedOrg(t)
	o.people(t)
	org := o.ops(t)
	mine := o.create(t, o.c, persistent.Settings{Name: "ada", Personal: true})
	o.dm(t, "E1", "what am I on today?", "1700000070.000000")
	if got := said(t, o.c, mine, "Slack message from"); !strings.Contains(got, "what am I on today?") {
		t.Fatalf("Ada's persistent agent was told %q", got)
	}
	o.slackEvent(t, "E2", map[string]any{"type": "message", "user": "U0000BOB", "text": "who is on call?", "channel": "D0000BOB", "channel_type": "im", "ts": "1700000071.000000"})
	if got := said(t, o.c, org, "Slack message from"); !strings.Contains(got, "who is on call?") {
		t.Fatalf("the org's persistent agent was told %q", got)
	}
	res, err := o.c.Read(context.Background(), org, pool.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(res.Entries, func(e pool.Entry) bool { return strings.Contains(e.Text, "what am I on today?") }) {
		t.Fatal("Ada's DM reached the org's persistent agent too")
	}
}

func TestAPersonalPersistentAgentReachesOnlyItsPersonAndTheirMachines(t *testing.T) {
	o := staffedOrg(t)
	_, desk := o.people(t)
	mine := o.create(t, o.c, persistent.Settings{Name: "ada", Personal: true})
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
		t.Fatalf("Ada's persistent agent listed %q, want her laptop's agent and none of Bob's", got)
	}
	// It DMs Ada, and not Bob.
	if err := send(o.c, "post in @bob: hello"); err != nil {
		t.Fatal(err)
	}
	if got := said(t, o.c, mine, "tool message_slack:"); !strings.Contains(got, "messages only Ada directly") {
		t.Fatalf("DMing Bob said %q, want it refused", got)
	}
	if err := send(o.c, "post in @alex: hello"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the DM to Ada", func() bool { return len(o.posts()) == 1 })
	// Bob's machines do not message it.
	if err := send(desk, "do this for me"); code(err) != "forbidden" {
		t.Fatalf("a message from Bob's machine: %v, want it refused", err)
	}
}

func TestAPersonalPersistentAgentIsItsPersonsToChange(t *testing.T) {
	o := staffedOrg(t)
	_, desk := o.people(t)
	o.create(t, o.c, persistent.Settings{Name: "ada", Personal: true})
	ctx := context.Background()
	if err := desk.Post(ctx, "agents/edit", persistent.Settings{Name: "ada", People: "org"}, nil); code(err) != "forbidden" {
		t.Fatalf("Bob changing Ada's persistent agent: %v, want it refused", err)
	}
	if err := desk.Post(ctx, "agents/remove", map[string]string{"name": "ada"}, nil); code(err) != "forbidden" {
		t.Fatalf("Bob removing Ada's persistent agent: %v, want it refused", err)
	}
	// A machine the org knows no person for makes no personal persistent agent.
	nobody := o.join(&fakeMachine{name: "kiosk"})
	if err := nobody.Post(ctx, "agents/create", persistent.Settings{Name: "kiosk", Personal: true, Key: "sk-ant-right"}, nil); code(err) != "forbidden" {
		t.Fatalf("a personal persistent agent from a machine with no person: %v, want it refused", err)
	}
}

// On a server with no E2B account, a persistent agent is made only with a key for its computer, and the
// refusal has a code of its own so the CLI asks for one.
func TestAPersistentAgentIsNotMadeWithoutAComputer(t *testing.T) {
	ext := newAgents(t, t.TempDir())
	ext.E2BKey = ""
	o := staffedOrg(t, ext)
	ctx := context.Background()
	err := o.c.Post(ctx, "agents/create", persistent.Settings{Name: "ops", Key: "sk-ant-right"}, nil)
	if code(err) != "e2b_required" {
		t.Fatalf("made without a computer: %v, want e2b_required", err)
	}
	// A key E2B will not take is refused here, not when the agent first runs a command.
	err = o.c.Post(ctx, "agents/create", persistent.Settings{Name: "ops", Key: "sk-ant-right", E2BKey: "e2b-wrong"}, nil)
	if code(err) != "e2b_required" || !strings.Contains(err.Error(), "Invalid API key") {
		t.Fatalf("made with a key E2B refuses: %v, want it refused with E2B's reason", err)
	}
	var st persistent.Status
	if err := o.c.Post(ctx, "agents/create", persistent.Settings{Name: "ops", Key: "sk-ant-right", E2BKey: "e2b-org-key"}, &st); err != nil || !st.Sandbox || !st.OwnE2B {
		t.Fatalf("with the org's own E2B key: %+v, %v", st, err)
	}
}

func TestAPersistentAgentsComputerIsInTheAccountItWasGivenAndThrownAwayWithIt(t *testing.T) {
	ext := newAgents(t, t.TempDir())
	worker := fakeWorkerOf(t, ext)
	o := staffedOrg(t, ext)
	front := o.ops(t)
	ctx := context.Background()
	ran := func(text, want string) {
		t.Helper()
		if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: front}, Text: text}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, want, func() bool {
			res, err := o.c.Read(ctx, front, pool.ReadOptions{})
			return err == nil && slices.ContainsFunc(res.Entries, func(e pool.Entry) bool { return e.Text == want })
		})
	}
	killed := func() []string {
		worker.mu.Lock()
		defer worker.mu.Unlock()
		return slices.Clone(worker.killed)
	}
	// The worker finds its computer by its name and session: one made again under the name finds none of its.
	_, session, _ := pool.SplitID(front)
	its := "ops/" + session
	// Made with none of the org's own, it is in the server's account.
	ran("run: echo one", "tool bash: ran echo one in e2b-server-key")
	// Moved to the org's own account, the one in the server's is thrown away.
	if err := o.c.Post(ctx, "agents/edit", persistent.Settings{Name: "ops", E2BKey: "e2b-org-key"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := killed(); !slices.Equal(got, []string{its + " in e2b-server-key"}) {
		t.Fatalf("moving its computer threw away %v, want the one in the server's account", got)
	}
	ran("run: echo two", "tool bash: ran echo two in e2b-org-key")
	// It cannot be left without one: its computer is where it works.
	if err := o.c.Post(ctx, "agents/edit", persistent.Settings{Name: "ops", Sandbox: new(bool)}, nil); err == nil || !strings.Contains(err.Error(), "computer") {
		t.Fatalf("taking its computer away: %v, want it refused", err)
	}
	ran("run: echo three", "tool bash: ran echo three in e2b-org-key")
	// It goes with the persistent agent when it is removed.
	if err := o.c.Post(ctx, "agents/remove", map[string]string{"name": "ops"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := killed(); len(got) != 2 || got[1] != its+" in e2b-org-key" {
		t.Fatalf("removing the persistent agent threw away %v, want its computer too", got)
	}
	// It is not listed afterwards, not even as an offline agent.
	waitFor(t, "the removed persistent agent to leave the org's agent list", func() bool {
		list, err := o.server.store.Agents("acme")
		return err == nil && !slices.ContainsFunc(list, func(a pool.Agent) bool { return a.ID == front })
	})
}

func TestMakingAPersistentAgentTriesTheModelAndKeepsTheKeySealed(t *testing.T) {
	o := staffedOrg(t)
	ctx := context.Background()
	err := o.c.Post(ctx, "agents/create", persistent.Settings{Name: "ops", Key: "sk-ant-wrong"}, nil)
	if err == nil || !strings.Contains(err.Error(), "invalid x-api-key") {
		t.Fatalf("a key its provider refuses made a persistent agent, or did not say why: %v", err)
	}
	var l persistent.List
	if err := o.c.Post(ctx, "agents/list", struct{}{}, &l); err != nil || len(l.Agents) != 0 {
		t.Fatalf("after a refused key the org has persistent agents: %+v %v", l, err)
	}
	// With no key, and none of the server's, the org is asked for one.
	if err := o.c.Post(ctx, "agents/create", persistent.Settings{Name: "ops"}, nil); code(err) != "key_required" {
		t.Fatalf("making one with no key anywhere: %v, want key_required", err)
	}
	o.ops(t)
	var saved string
	if err := o.server.store.db.QueryRow(`SELECT data FROM extension_state WHERE name = 'agents' AND org = 'acme'`).Scan(&saved); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(saved, "sk-ant-right") {
		t.Fatal("the org's model key is stored in the clear")
	}
}

// A Dari key makes an agent that thinks with a Dari router: the account's default one, or the one whose
// endpoint is given. The router picks the model, so another model is refused.
func TestAPersistentAgentThinksWithADariRouter(t *testing.T) {
	o := staffedOrg(t)
	ctx := context.Background()
	var st persistent.Status
	if err := o.c.Post(ctx, "agents/create", persistent.Settings{Name: "ops", Key: "dari_right"}, &st); err != nil {
		t.Fatal(err)
	}
	if st.Model != (persistent.Model{Provider: "dari", Model: "dari/routing"}) {
		t.Fatalf("made with a Dari key, ops thinks with %+v, want the default router", st.Model)
	}
	router := "https://routing.dari.dev/rtr_abc/v1"
	if err := o.c.Post(ctx, "agents/edit", persistent.Settings{Name: "ops", Model: persistent.Model{BaseURL: router}, Key: "dari_right"}, &st); err != nil {
		t.Fatal(err)
	}
	if st.Model != (persistent.Model{Provider: "dari", Model: "dari/routing", BaseURL: strings.TrimSuffix(router, "/")}) {
		t.Fatalf("given a router's endpoint, ops thinks with %+v", st.Model)
	}
	err := o.c.Post(ctx, "agents/edit", persistent.Settings{Name: "ops", Model: persistent.Model{Provider: "dari", Model: "gpt-6.2-sol"}, Key: "dari_right"}, nil)
	if err == nil || !strings.Contains(err.Error(), "picks the model itself") {
		t.Fatalf("a Dari router asked for one model: %v, want it refused", err)
	}
}

// staff makes a persistent agent on a plain org, from c, and returns its agent ID.
func staff(t *testing.T, c pool.Client) string {
	t.Helper()
	var st persistent.Status
	if err := c.Post(context.Background(), "agents/create", persistent.Settings{Name: "ops", Key: "sk-ant-right"}, &st); err != nil {
		t.Fatal(err)
	}
	return st.Agent
}

func TestThePersistentAgentKeepsItsConversationOnAnotherServer(t *testing.T) {
	store := testStore(t)
	first := newOrgOn(t, store, newAgents(t, t.TempDir()))
	c := first.join(&fakeMachine{name: "laptop"})
	ctx := context.Background()
	agent := staff(t, c)
	if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "remember the launch is Friday"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the persistent agent to finish the message", func() bool { return handledOnce(c, agent, "remember the launch is Friday") && waiting(c) == 0 })
	first.stop()

	// Another server, with a disk of its own, takes the persistent agent over.
	second := newOrgOn(t, store, newAgents(t, t.TempDir()))
	c.Server = second.srv.URL
	waitFor(t, "the conversation on the second server", func() bool { return handledOnce(c, agent, "remember the launch is Friday") })
}

// waiting is how many messages the org's persistent agent has not finished with.
func waiting(c pool.Client) int {
	var l persistent.List
	if c.Post(context.Background(), "agents/list", struct{}{}, &l) != nil || len(l.Agents) == 0 {
		return -1
	}
	return l.Agents[0].Waiting
}

// handledOnce reports whether the persistent agent's transcript holds a message once, and its answer.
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
	one := newAgents(t, "")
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
	second := newOrgOn(t, store, newAgents(t, ""))
	c.Server = second.srv.URL
	waitFor(t, "the next server to finish the message", func() bool { return handledOnce(c, agent, "stall once") })
}

// A deploy starts servers on new code beside the ones it replaces, which live on while their connections
// are open: an hour, where machines hold theirs that long. A persistent agent left on one of those runs the
// old code all that time (its messages on Slack kept 📨 and never got 👀, which only the new code gave
// them). So the new build's server takes it over: between its messages and not in the middle of one,
// which the old server finishes and which is answered once. A server of the same build leaves it alone.
func TestANewBuildsServerTakesAPersistentAgentOverBetweenItsMessages(t *testing.T) {
	store := testStore(t)
	slow := newFakeWorker(t)
	slow.stall, slow.stalled, slow.resume = true, make(chan struct{}), make(chan struct{})
	one := newAgents(t, "")
	one.Worker = slow.URL
	old := builtOn(t, store, "rev-1", one)
	c := old.join(&fakeMachine{name: "laptop"})
	ctx := context.Background()
	agent := staff(t, c)
	hosts := func(o *org) bool {
		server, found, err := o.server.store.Where("acme", persistent.Machine("ops"))
		return err == nil && found && server == o.server.ID
	}
	waitFor(t, "the first server to run the persistent agent", func() bool { return hosts(old) })
	// Another server of the same build is no deploy: the agent stays where it runs, idle as it is.
	peer := builtOn(t, store, "rev-1", newAgents(t, ""))
	time.Sleep(300 * time.Millisecond)
	if !hosts(old) {
		t.Fatalf("a server of the same build took the idle agent: %v", hosts(peer))
	}
	if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "stall once"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-slow.stalled:
	case <-time.After(10 * time.Second):
		t.Fatal("the model was never asked")
	}

	// The deploy's server does not take it in the middle of the message.
	next := builtOn(t, store, "rev-2", newAgents(t, ""))
	time.Sleep(300 * time.Millisecond)
	if !hosts(old) {
		t.Fatalf("in the middle of a message the agent moved: the same build's server runs it: %v, the new build's: %v", hosts(peer), hosts(next))
	}
	close(slow.resume)
	waitFor(t, "the new build's server to run the persistent agent", func() bool { return hosts(next) })
	// The message in hand when the deploy came was finished, once, and is in the conversation there.
	c.Server = next.srv.URL
	waitFor(t, "the moved agent's conversation to hold the message once", func() bool { return handledOnce(c, agent, "stall once") && waiting(c) == 0 })
	// The old build starts another server of its own, as when it replaces one: later than the new
	// build's, and still the build that was deployed before it. The agent stays on the new code.
	late := builtOn(t, store, "rev-1", newAgents(t, ""))
	time.Sleep(300 * time.Millisecond)
	if !hosts(next) {
		t.Fatalf("a server of the old build that started later took the agent back: %v", hosts(late))
	}
	if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "after the deploy"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the new build's server to answer the next message", func() bool { return handledOnce(c, agent, "after the deploy") && waiting(c) == 0 })
	if !hosts(next) {
		t.Fatalf("the agent left the new build's server: the old one runs it: %v, the old build's other server: %v", hosts(old), hosts(peer))
	}
}

func TestAHostedMachinesCredentialEndsWithItsHosting(t *testing.T) {
	o := newOrg(t)
	ctx, stop := context.WithCancel(context.Background())
	name := persistent.Machine("ops")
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

func TestNoComputerJoinsUnderAPersistentAgentsName(t *testing.T) {
	o := newOrg(t)
	_, err := pool.Join(context.Background(), nil, o.srv.URL, o.token, persistent.Machine("ops"))
	if err == nil || !strings.Contains(err.Error(), "kept for the org's persistent agents") {
		t.Fatalf("joining as %s: %v, want it refused as a persistent agent's name", persistent.Machine("ops"), err)
	}
}

// On a tailnet a machine's credential works only from its own device. A persistent agent's machine is the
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
	name := persistent.Machine("ops")
	h, err := f.server.hostMachine(ctx, "acme", name, &fakeMachine{name: name})
	if err != nil {
		t.Fatal(err)
	}
	if code := f.lists(nil, pool.JoinResponse{Org: "acme", Machine: name, Credential: h.Credential}); code != http.StatusOK {
		t.Fatalf("the hosted machine's own call, from no device: %d", code)
	}
}

// Behind a load balancer, two servers share one database, and a persistent agent runs on one of them.
func TestTwoServersRunOnePersistentAgentAndTheOtherTakesItOver(t *testing.T) {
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
		return newOrgOn(t, st, newAgents(t, t.TempDir()))
	}
	a, b := server(), server()
	c := a.join(&fakeMachine{name: "laptop"})
	ctx := context.Background()
	agent := staff(t, c)
	hosts := func(o *org) bool {
		server, found, err := o.server.store.Where("acme", persistent.Machine("ops"))
		return err == nil && found && server == o.server.ID
	}
	finished := func(c pool.Client, text string) func() bool {
		return func() bool { return handledOnce(c, agent, text) && waiting(c) == 0 }
	}
	waitFor(t, "one server to run the persistent agent", func() bool { return hosts(a) != hosts(b) })
	// A message through either server reaches it where it runs.
	for _, via := range []*org{a, b} {
		text := "through " + via.srv.URL
		if _, err := on(c, via).Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: text}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the persistent agent to finish a message sent "+text, finished(on(c, via), text))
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
		waitFor(t, "the other server to take the persistent agent", func() bool {
			_, err := on(c, left).Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "after the move"})
			return err == nil
		})
	}
	waitFor(t, "the persistent agent to finish a message on the other server", finished(on(c, left), "after the move"))
	if !finished(on(c, left), "through "+a.srv.URL)() {
		t.Fatal("the persistent agent lost its conversation when it moved")
	}
}

func TestAPersistentAgentAnswersTheNextMessageAfterItsModelFailedInTheMiddleOfOne(t *testing.T) {
	o := newOrg(t, newAgents(t, ""))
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

func TestAServerWithNoWorkerRunsNoPersistentAgentsAndSaysWhy(t *testing.T) {
	o := newOrg(t, &persistent.Ext{Every: 20 * time.Millisecond})
	c := o.join(&fakeMachine{name: "laptop"})
	err := c.Post(context.Background(), "agents/create", persistent.Settings{Name: "ops", Key: "sk-ant-right"}, nil)
	if code(err) != "no_worker" || !strings.Contains(err.Error(), "CONTEXT_DROP_AGENTS_WORKER") {
		t.Fatalf("making a persistent agent with no worker: %v, want no_worker, naming the setting", err)
	}
}

// A persistent agent's own calls (its log and its tools) carry a credential that any server sharing the database
// knows, since the worker reaches whichever server the load balancer gives it.
func TestAHostedMachinesCredentialIsKnownToEveryServerAndEndsWithItsHosting(t *testing.T) {
	store := testStore(t)
	a, b := newOrgOn(t, store), newOrgOn(t, store)
	ctx, stop := context.WithCancel(context.Background())
	name := persistent.Machine("ops")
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
	ext := newAgents(t, "")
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

func TestUnknownGitOriginsKeepTheGrantedPath(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	shared := pool.Shared{AllowStart: []string{pool.StartOrg}, Folders: func() []string { return []string{dir} }}
	for _, tc := range []struct{ name, git string }{
		{"missing git", ""},
		{"git error", "echo 'error: corrupt config' >&2; exit 2"},
		{"unrecognized origin URL", "echo 'file:///local/repo'"},
		{"budget exhausted", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			if tc.git != "" {
				if runtime.GOOS == "windows" {
					t.Skip("uses a shell stub")
				}
				if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n"+tc.git+"\n"), 0755); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", bin)
			ctx := t.Context()
			if tc.name == "budget exhausted" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer cancel()
			}
			place, err := shared.StartsIn(ctx, pool.LocalStartsIn{Origin: &pool.Origin{Machine: "agent-ops"}, Details: true})
			if err != nil || !slices.Equal(place.Folders, []string{dir}) {
				t.Fatalf("starts_in = %+v, %v", place, err)
			}
			details := make(map[string]pool.FolderInfo)
			for _, f := range place.FolderDetails {
				details[f.Path] = f
			}
			if got := startFolderText(dir, details); got != dir {
				t.Fatalf("start folder = %q, want %q", got, dir)
			}
		})
	}
}

type startPlacesMachine struct {
	pool.Shared
	place   pool.StartPlace
	err     error
	asks    atomic.Int32
	details atomic.Int32
}

func (m *startPlacesMachine) StartsIn(_ context.Context, in pool.LocalStartsIn) (pool.StartPlace, error) {
	m.asks.Add(1)
	if in.Details {
		m.details.Add(1)
	}
	return m.place, m.err
}

func TestAPersistentAgentListsOnlyItsMachinesAndSharedLiveMainAgents(t *testing.T) {
	o := staffedOrg(t)
	o.people(t) // Ada owns laptop, Bob owns desk.
	ctx := context.Background()
	join := func(m *startPlacesMachine, askable bool) context.CancelFunc {
		t.Helper()
		membership, err := pool.Join(ctx, nil, o.srv.URL, o.token, m.Machine)
		if err != nil {
			t.Fatal(err)
		}
		if askable {
			m.AllowStart = []string{pool.StartOrg}
		}
		ctx, cancel := context.WithCancel(ctx)
		o.cancel = append(o.cancel, cancel)
		go pool.Daemon{Membership: membership, Local: m, AllowStart: m.AllowStart, ScanEvery: 20 * time.Millisecond}.Run(ctx)
		return cancel
	}
	mini := &startPlacesMachine{Shared: pool.Shared{Machine: "mini",
		Local: &fakeMachine{name: "mini", agents: []pool.Agent{
			{ID: "mini/cc-00000001", Role: pool.RoleMain, Status: "idle", Cwd: "/shared/repo"},
			{ID: "mini/cc-00000002", Role: pool.RoleSubagent, Status: "working", Cwd: "/shared/repo"},
			{ID: "mini/cc-00000003", Role: pool.RoleMain, Status: "working", Cwd: "/private"},
			{ID: "mini/cc-00000004", Role: pool.RoleMain, Status: pool.StatusOffline, Cwd: "/shared/repo"},
		}}, Folders: func() []string { return []string{"/shared"} }, Accept: pool.AcceptNone},
		place: pool.StartPlace{Folders: []string{"/shared/repo", "/scratch", "/old", "/"}, FolderDetails: []pool.FolderInfo{
			{Path: "/shared/repo", Exists: true, Repo: "org/repo"}, {Path: "/scratch", Exists: true, NoOrigin: true}, {Path: "/old"},
			{Path: "/", Exists: true}, {Path: "/not-granted", Exists: true, Repo: "private/hidden"},
		}}}
	join(mini, true)
	machine := func(name string) *startPlacesMachine {
		return &startPlacesMachine{Shared: pool.Shared{Machine: name, Local: &fakeMachine{name: name}, All: true}}
	}
	legacy, hidden, denied, gone, unknown, empty, refused := machine("legacy"), machine("hidden"), machine("no-start"), machine("gone"),
		machine("unknown"), machine("empty"), machine("refused")
	legacy.place.Folders = []string{"/old-build"}
	empty.place.Folders = []string{}
	unknown.err = pool.Errorf("unsupported", "old daemon")
	refused.err = pool.Errorf("forbidden", "start grant was revoked")
	gone.Local = &fakeMachine{name: "gone", agents: []pool.Agent{{ID: "gone/cc-00000001", Role: pool.RoleMain, Status: "idle"}}}
	for _, m := range []*startPlacesMachine{legacy, hidden, unknown, empty, refused} {
		join(m, true)
	}
	join(denied, false)
	offline := join(gone, true)
	waitFor(t, "the reported agents", func() bool {
		list := o.server.agents("acme")
		return slices.ContainsFunc(list, func(a pool.Agent) bool { return a.ID == "mini/cc-00000002" }) &&
			slices.ContainsFunc(list, func(a pool.Agent) bool { return a.ID == "gone/cc-00000001" && a.Status != pool.StatusOffline })
	})
	offline()
	waitFor(t, "the machines to connect or go offline", func() bool {
		list, _ := o.server.store.Machines("acme")
		for _, name := range []string{"mini", "legacy", "hidden", "no-start", "gone", "unknown", "empty", "refused"} {
			if !slices.ContainsFunc(list, func(m pool.MachineInfo) bool { return m.Name == name && m.Online == (name != "gone") }) {
				return false
			}
		}
		return true
	})
	ops := o.create(t, o.c, persistent.Settings{Name: "ops", Machines: []string{"mini", "legacy", "gone", "no-start", "unknown", "empty", "refused"},
		Deny: []string{"list_agents"}})
	send := func(text string) {
		t.Helper()
		if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: ops}, Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	send("call list_machines {}")
	want := `tool list_machines: empty: online, lets you start agents, 0 active agents
  No start folders.
gone: offline, lets you start agents, 0 active agents
legacy: online, lets you start agents, 0 active agents
  /old-build
mini: online, lets you start agents, 1 active agent
  /shared/repo  org/repo
  /scratch (no origin repo)
  /old (missing on disk)
  Anywhere (/)
no-start: online, does not let you start agents, 0 active agents
refused: online, does not let you start agents, 0 active agents
unknown: online, lets you start agents, 0 active agents
  Start folders unknown.`
	if got := said(t, o.c, ops, "tool list_machines: empty:"); got != want {
		t.Fatalf("list_machines = %q, want %q", got, want)
	}
	if hidden.asks.Load() != 0 || denied.asks.Load() != 0 || gone.asks.Load() != 0 || mini.asks.Load() != 1 || mini.details.Load() != 1 {
		t.Fatal("unexpected starts_in calls")
	}
	if err := o.c.Post(ctx, "agents/edit", persistent.Settings{Name: "ops", Machines: []string{"mini"}, Deny: []string{"start_agent"}}, nil); err != nil {
		t.Fatal(err)
	}
	send("call list_machines {}")
	if got := said(t, o.c, ops, "tool list_machines: mini: online, does not let you start agents"); got != "tool list_machines: mini: online, does not let you start agents, 1 active agent" || mini.asks.Load() != 1 {
		t.Fatalf("without start_agent, list_machines = %q and mini was asked %d times", got, mini.asks.Load())
	}
	if err := o.c.Post(ctx, "agents/edit", persistent.Settings{Name: "ops", Deny: []string{"list_machines"}}, nil); err != nil {
		t.Fatal(err)
	}
	send("force call list_machines {}")
	said(t, o.c, ops, "tool list_machines: refused: you were not given list_machines")

	caller := Caller{Org: "acme", ReplyTo: ops, UserID: "u_ada", Access: AccessRead, Mine: true}
	if got, _, err := o.server.CallTool(ctx, caller, "list_machines", nil); err != nil || got != "laptop: owned by Ada, online, does not let you start agents, 1 active agent" {
		t.Fatalf("only Ada's machines: %q, %v", got, err)
	}
	console := o.server.AgentMachines(ctx, caller)
	if mini.asks.Load() != 2 || mini.details.Load() != 1 {
		t.Fatalf("list_machines and Console requested details %d times across %d calls", mini.details.Load(), mini.asks.Load())
	}
	for _, machine := range console {
		if machine.Name == "mini" && (!slices.Equal(machine.Folders, mini.place.Folders) || machine.FolderDetails != nil) {
			t.Fatalf("Console start place = %+v", machine)
		}
	}
	caller.Machines = []string{}
	if got, _, err := o.server.CallTool(ctx, caller, "list_machines", nil); err != nil || got != "You were not given any machines." {
		t.Fatalf("no machines given: %q, %v", got, err)
	}
	caller.ReplyTo = ""
	if got, _, err := o.server.CallTool(ctx, caller, "list_machines", nil); err == nil {
		t.Fatalf("non-persistent caller reached list_machines: %q", got)
	}
}

// A persistent agent starts an agent on a machine that lets it by its full ID, and the machine starts it its
// own way. A machine that only lets its owner's machines refuses the org's agent, and says how its owner lets
// it in, as does one that names its machine alone (agent-ops), which lets in only an agent its name made before
// agents had sessions of their own; a machine the agent was not given is never asked.
func TestAPersistentAgentStartsAgentsOnlyWhereAMachineLetsIt(t *testing.T) {
	o := staffedOrg(t)
	ops := o.ops(t)
	ctx := context.Background()
	lets := func(name string, who ...string) *startingMachine {
		m := &startingMachine{fakeMachine: &fakeMachine{name: name}}
		o.joinAs(name, pool.Shared{Local: m, All: true, Machine: name, AllowStart: who, StartIn: func(string) []string { return []string{"/work"} }})
		return m
	}
	desk, devbox, attic := lets("desk", ops), lets("devbox", pool.StartMine), lets("attic", pool.StartMachine(persistent.Machine("ops")))
	waitFor(t, "the machines to connect", func() bool {
		list, err := o.c.Machines(ctx)
		return err == nil && len(list) >= 4 && !slices.ContainsFunc(list, func(m pool.MachineInfo) bool { return !m.Online })
	})
	send := func(text string) {
		t.Helper()
		if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: ops}, Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	send("start claude on desk: fix the build")
	if got := said(t, o.c, ops, "name the agent"); !strings.Contains(got, "a short Title Case name for the task, shown as the tab's label") || desk.starts() != 0 {
		t.Fatalf("a start with no name said %q and desk started %d, want it refused before any machine is asked", got, desk.starts())
	}
	send("start claude on devbox as Fix The Build: fix the build")
	if got := said(t, o.c, ops, "devbox does not let"); !strings.HasPrefix(got, "tool start_agent:") || !strings.Contains(got, "devbox does not let agent-ops start agents on it") || !strings.Contains(got, "cdrop agent start-here ops") {
		t.Fatalf("a machine that lets only its owner's machines said %q, want it refused with how to let ops in", got)
	}
	send("start claude on attic as Fix The Build: fix the build")
	if got := said(t, o.c, ops, "attic does not let"); !strings.Contains(got, "attic does not let agent-ops start agents on it") || attic.starts() != 0 {
		t.Fatalf("a machine that names only the agent's machine said %q, want it refused", got)
	}
	send("start claude on desk as Fix Login Bug: fix the login bug")
	waitFor(t, "the agent on desk", func() bool { return desk.starts() == 1 })
	desk.mu.Lock()
	got := desk.started[0]
	desk.mu.Unlock()
	if got.Origin == nil || got.Origin.Machine != "agent-ops" || got.ReplyTo != ops || got.Kind != "claude" || got.Prompt != "fix the login bug" || got.Name != "Fix Login Bug" || len(got.StartOptions.Names()) != 0 ||
		got.Dir != "/work" || !got.Unattended {
		t.Fatalf("desk was asked to start %+v, want it from agent-ops, answering to %s, started the machine's own way in the folder it gave ops, asking nobody", got, ops)
	}
	// Which of the machine's sessions the agent opens in is the one thing of how it starts that ops may
	// choose, and it is told where the agent opened. A machine tells its sessions only to whom it lets
	// start agents on it.
	send("sessions on desk")
	if got := said(t, o.c, ops, "desk starts agents in"); !strings.Contains(got, "Its sessions: evals, context-drop.") || !strings.Contains(got, "start_agent's session") {
		t.Fatalf("asked for desk's sessions, ops was told %q, want their names and how to pick one", got)
	}
	send("sessions on devbox")
	waitFor(t, "devbox to keep its sessions from ops, which it does not let start agents", func() bool {
		res, err := o.c.Read(ctx, ops, pool.ReadOptions{})
		return err == nil && slices.ContainsFunc(res.Entries, func(e pool.Entry) bool {
			return strings.HasPrefix(e.Text, "tool list_sessions:") && strings.Contains(e.Text, "devbox does not let agent-ops start agents on it")
		})
	})
	send("start claude on desk in evals as Triage Flaky Test: triage the flaky test")
	waitFor(t, "the agent on desk in the session ops named", func() bool { return desk.starts() == 2 })
	desk.mu.Lock()
	got = desk.started[1]
	desk.mu.Unlock()
	if !reflect.DeepEqual(got.StartOptions, pool.StartOptions{Session: "evals"}) || got.Dir != "/work" || !got.Unattended {
		t.Fatalf("desk was asked to start %+v, want only the session evals named, in the folder it gave ops, asking nobody", got)
	}
	if reply := said(t, o.c, ops, "Started desk/cc-0000000a in"); !strings.Contains(reply, "in the tmux session evals.") {
		t.Fatalf("ops was told %q, want where the agent opened", reply)
	}
	// Kept to the laptop, it does not ask desk at all.
	if err := o.c.Post(ctx, "agents/edit", persistent.Settings{Name: "ops", Machines: []string{"laptop"}}, nil); err != nil {
		t.Fatal(err)
	}
	send("start codex on desk as One More: one more")
	waitFor(t, "the start it was not given the machine for", func() bool {
		res, err := o.c.Read(ctx, ops, pool.ReadOptions{})
		return err == nil && slices.ContainsFunc(res.Entries, func(e pool.Entry) bool { return strings.Contains(e.Text, "ops was not given machine desk") })
	})
	if desk.starts() != 2 || devbox.starts() != 0 {
		t.Fatalf("desk started %d agents and devbox %d, want 2 and 0", desk.starts(), devbox.starts())
	}
}

// A persistent agent may start an agent through a launcher it names, `dari pi --private` on the
// machine's local model, and the machine holds the words it gives to its owner's say. A launcher's words
// that cannot be read, or a launcher that is not one, start nothing, and neither does a machine too old
// to start it as asked.
func TestAPersistentAgentStartsAnAgentThroughALauncher(t *testing.T) {
	o := staffedOrg(t)
	ops := o.ops(t)
	ctx := context.Background()
	var mu sync.Mutex
	letArgs := false
	join := func(name string, local pool.Local) {
		o.joinAs(name, pool.Shared{Local: local, All: true, Machine: name, AllowStart: []string{ops},
			StartIn:   func(string) []string { return []string{"/work"} },
			StartArgs: func(who string) bool { mu.Lock(); defer mu.Unlock(); return letArgs && who == ops }})
	}
	desk := &startingMachine{fakeMachine: &fakeMachine{name: "desk"}}
	join("desk", desk)
	// A machine that cannot start the agent the way it was asked answers unsupported, as a daemon from
	// before start_launch answers that call.
	join("old", &fakeMachine{name: "old"})
	waitFor(t, "the machines to connect", func() bool {
		list, err := o.c.Machines(ctx)
		return err == nil && len(list) >= 3 && !slices.ContainsFunc(list, func(m pool.MachineInfo) bool { return !m.Online })
	})
	call := func(args string) {
		t.Helper()
		if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: ops}, Text: "call start_agent " + args}); err != nil {
			t.Fatal(err)
		}
	}
	const base = `"machine": "desk", "harness": "pi", "name": "Plan My Week", "prompt": "plan my week"`

	call(`{` + base + `, "launcher": "dari", "launcher_args": ["--private"]}`)
	waitFor(t, "the agent on desk", func() bool { return desk.starts() == 1 })
	desk.mu.Lock()
	got := desk.started[0]
	desk.mu.Unlock()
	if want := (pool.StartOptions{Launcher: "dari", LauncherArgs: []string{"--private"}}); !reflect.DeepEqual(got.StartOptions, want) || got.Kind != "pi" || got.Dir != "/work" || !got.Unattended {
		t.Fatalf("desk was asked to start %+v, want pi through dari --private, in the folder it gave ops, asking nobody", got)
	}
	if reply := said(t, o.c, ops, "Started desk/cc-0000000a"); !strings.Contains(reply, "through `dari pi --private`") {
		t.Fatalf("ops was told %q, want how it started", reply)
	}

	// toolSaid is what start_agent has answered so far, oldest first.
	toolSaid := func() []string {
		res, err := o.c.Read(ctx, ops, pool.ReadOptions{})
		if err != nil {
			return nil
		}
		var out []string
		for _, e := range res.Entries {
			if strings.HasPrefix(e.Text, "tool start_agent:") || strings.HasPrefix(e.Text, "Started ") {
				out = append(out, e.Text)
			}
		}
		return out
	}
	refused := func(args, want string) {
		t.Helper()
		before, n := desk.starts(), len(toolSaid())
		call(args)
		var got []string
		waitFor(t, "start_agent's answer to "+args, func() bool { got = toolSaid(); return len(got) > n })
		if last := got[len(got)-1]; !strings.HasPrefix(last, "tool start_agent:") || !strings.Contains(last, want) {
			t.Fatalf("start_agent %s said %q, want it refused with %q", args, last, want)
		}
		if desk.starts() != before {
			t.Fatalf("start_agent %s was refused, and desk started it all the same", args)
		}
	}
	// Words that cannot be read start nothing: never plain Pi, on whatever model it would pick.
	refused(`{`+base+`, "launcher": "dari", "launcher_args": "--local"}`, "cannot unmarshal")
	refused(`{`+base+`, "launcher": "sh", "launcher_args": ["-c", "pi"]}`, `no launcher named "sh"`)
	refused(`{`+base+`, "launcher_args": ["--local"]}`, "launcher arguments need a launcher")
	// Arguments of its own are the owner's to let (pool.Shared.agentOptions has the rest of that say),
	// and reach the machine each word as written.
	mu.Lock()
	letArgs = true
	mu.Unlock()
	answered := len(toolSaid())
	call(`{` + base + `, "args": ["--name", "it's \"$HOME\"; rm -rf ~"]}`)
	// Its answer too, or it could come in after the next call's count and be taken for that one's.
	waitFor(t, "the agent started with arguments", func() bool { return desk.starts() == 2 && len(toolSaid()) > answered })
	desk.mu.Lock()
	got = desk.started[1]
	desk.mu.Unlock()
	if want := []string{"--name", `it's "$HOME"; rm -rf ~`}; !slices.Equal(got.Args, want) || got.Launcher != "" {
		t.Fatalf("desk was asked to start with %+v, want the words as written", got.StartOptions)
	}
	mu.Lock()
	letArgs = false
	mu.Unlock()
	refused(`{`+base+`, "args": ["--add-dir", "/"]}`, "cdrop agent start-here ops --args")

	// A machine that cannot start it as asked refuses before anything runs, and ops is told why.
	refused(`{"machine": "old", "harness": "pi", "name": "Plan My Week", "prompt": "plan my week", "launcher": "dari", "launcher_args": ["--private"]}`, "too old to start an agent through a launcher")
}
