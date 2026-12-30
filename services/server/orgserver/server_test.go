package orgserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/client/local"
	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/services/server/db"
)

// fakeMachine is a machine's local agents, as a daemon would report them.
type fakeMachine struct {
	name   string
	mu     sync.Mutex
	agents []agentapi.Agent
	sent   []agentapi.LocalSend
	asked  []agentapi.LocalAsk
	// entries replaces the default transcript.
	entries []agentapi.Entry
	// confirms makes it tell when its agents take messages in, as a machine on this version does; one
	// without predates seen calls. taken is what each agent has taken in, by a part of each message.
	confirms bool
	taken    map[string][]string
	// answers is what its agents say back to a message, a moment after getting it.
	answers string
}

// takeIn has an agent take in the messages holding text.
func (f *fakeMachine) takeIn(session, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.taken == nil {
		f.taken = map[string][]string{}
	}
	f.taken[session] = append(f.taken[session], text)
}

func (f *fakeMachine) sentCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

func (f *fakeMachine) Seen(_ context.Context, in agentapi.LocalSeen) (agentapi.SeenResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.confirms {
		return agentapi.SeenResult{}, agentapi.Errorf("unsupported", "this machine's Context Drop does not support \"seen\"; update it")
	}
	if !slices.ContainsFunc(f.agents, func(a agentapi.Agent) bool { return a.ID == f.name+"/"+in.ID }) {
		return agentapi.SeenResult{}, agentapi.Errorf("not_found", "no live agent %s on this machine", in.ID)
	}
	out := agentapi.SeenResult{At: make([]int64, len(in.Messages))}
	for i, m := range in.Messages {
		if slices.ContainsFunc(f.taken[in.ID], func(t string) bool { return strings.Contains(m.Text, t) }) {
			out.At[i] = time.Now().UnixMilli()
		}
	}
	return out, nil
}

func (f *fakeMachine) Ask(_ context.Context, in agentapi.LocalAsk) (agentapi.AskResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, in)
	return agentapi.AskResult{ID: f.name + "/" + in.ID, Answer: "a copy of " + in.ID + " says: " + in.Question}, nil
}

func (f *fakeMachine) Agents(context.Context) ([]agentapi.Agent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]agentapi.Agent(nil), f.agents...), nil
}

func (f *fakeMachine) Read(_ context.Context, in agentapi.LocalRead) (agentapi.ReadResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.agents {
		if a.ID == f.name+"/"+in.ID {
			entries := []agentapi.Entry{
				{Type: "user", Text: "fix the tests", Time: "2026-11-17T10:00:00Z"},
				{Type: "compacted", Trigger: "auto", Time: "2026-11-17T11:00:00Z"},
				{Type: "assistant", Text: "tests pass", Time: "2026-11-17T12:00:00Z"},
			}
			if f.entries != nil {
				entries = f.entries
			}
			return agentapi.Narrow(a, entries, in.ReadOptions), nil
		}
	}
	return agentapi.ReadResult{}, agentapi.Errorf("not_found", "no live agent %s on this machine", in.ID)
}

func (f *fakeMachine) Send(_ context.Context, in agentapi.LocalSend) (agentapi.SendResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.ContainsFunc(f.agents, func(a agentapi.Agent) bool { return a.ID == f.name+"/"+in.ID }) {
		return agentapi.SendResult{}, agentapi.Errorf("not_found", "no live agent %s on this machine", in.ID)
	}
	f.sent = append(f.sent, in)
	if f.answers != "" {
		now := time.Now().UTC()
		f.entries = append(f.entries, agentapi.Entry{Type: "user", Text: in.Text, From: in.From, Time: now.Format(time.RFC3339Nano)},
			agentapi.Entry{Type: "assistant", Text: f.answers, Time: now.Add(time.Millisecond).Format(time.RFC3339Nano)})
	}
	res := agentapi.SendResult{ID: f.name + "/" + in.ID, Delivered: true, Via: "fake"}
	if f.confirms {
		res.At = time.Now().UnixMilli()
	}
	return res, nil
}

func agent(machine, session, cwd, role, root, active string) agentapi.Agent {
	return agentapi.Agent{ID: machine + "/" + session, Machine: machine, Kind: "claude", Role: role, Root: root, Status: "idle", Cwd: cwd, LastActive: active}
}

type org struct {
	t      *testing.T
	server *Server
	srv    *httptest.Server
	token  string
	cancel []context.CancelFunc
	// stop shuts the server down, as the test's end does.
	stop func()
}

// testStore opens a store for a test: SQLite, or a fresh Postgres database on the server
// CONTEXT_DROP_TEST_POSTGRES names (a URL like postgres://postgres:pw@localhost:55432/postgres).
func testStore(t *testing.T) *Store {
	t.Helper()
	store, err := OpenStore(testDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	store.SetSealKey("token-key")
	return store
}

func testDatabase(t *testing.T) string {
	t.Helper()
	base := os.Getenv("CONTEXT_DROP_TEST_POSTGRES")
	if base == "" {
		return filepath.Join(t.TempDir(), "orgs.db")
	}
	admin, err := db.Open(base)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := "cdtest_" + newID()
	if _, err := admin.DB.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if a, err := db.Open(base); err == nil {
			_, _ = a.DB.Exec("DROP DATABASE " + name + " WITH (FORCE)")
			a.Close()
		}
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

func newOrg(t *testing.T, exts ...sdk.Extension) *org {
	t.Helper()
	return newOrgOn(t, testStore(t), exts...)
}

// newOrgOn serves an org from a store, which another server may share.
func newOrgOn(t *testing.T, store *Store, exts ...sdk.Extension) *org {
	t.Helper()
	return builtOn(t, store, "", exts...)
}

// builtOn is newOrgOn for a server of a named build, as a deploy starts beside the ones it replaces.
func builtOn(t *testing.T, store *Store, build string, exts ...sdk.Extension) *org {
	t.Helper()
	return startOrg(t, store, "acme", func(s *Server) {
		s.Build = build
		s.Extensions = exts
	})
}

// startOrg serves the org named from a store, on a server setup has finished before it takes a call.
func startOrg(t *testing.T, store *Store, name string, setup func(*Server)) *org {
	t.Helper()
	s := New(store, "admin-secret", nil)
	s.CallTimeout = 5 * time.Second
	setup(s)
	mux := http.NewServeMux()
	s.Register(mux)
	o := &org{t: t, server: s, srv: httptest.NewServer(mux)}
	s.PublicURL, s.Loopback, s.HostedScan = o.srv.URL, o.srv.URL, 20*time.Millisecond
	ctx, stop := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		s.Run(ctx)
		close(stopped)
	}()
	o.stop = sync.OnceFunc(func() {
		for _, c := range o.cancel {
			c()
		}
		stop()
		<-stopped
		o.srv.Close()
	})
	t.Cleanup(o.stop)
	if len(store.Orgs()) > 0 { // a second server on a shared store: the org exists
		return o
	}
	body, _ := json.Marshal(map[string]string{"name": name})
	req, _ := http.NewRequest("POST", o.srv.URL+"/v1/orgs", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer admin-secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("create org: %v %v", resp.Status, err)
	}
	var out map[string]string
	json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	o.token = out["join_token"]
	return o
}

// join adds a machine and starts its daemon.
func (o *org) join(local *fakeMachine) agentapi.Client {
	o.t.Helper()
	return o.joinAs(local.name, local)
}

// joinAs joins a machine whose daemon answers with answers.
func (o *org) joinAs(name string, answers agentapi.Local) agentapi.Client {
	o.t.Helper()
	m, err := agentapi.Join(context.Background(), nil, o.srv.URL, o.token, name)
	if err != nil {
		o.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	o.cancel = append(o.cancel, cancel)
	go local.Daemon{Membership: m, Local: answers, ScanEvery: 20 * time.Millisecond}.Run(ctx)
	return agentapi.Client{Membership: m}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestMachinesShareOnePool(t *testing.T) {
	o := newOrg(t)
	laptop := &fakeMachine{name: "laptop", agents: []agentapi.Agent{
		agent("laptop", "cc-00000001", "/work/app", "main", "", "2026-11-17T10:00:00Z"),
		agent("laptop", "cc-00000002", "/work/app", "subagent", "laptop/cc-00000001", "2026-11-17T12:00:00Z"),
		// A machine cannot report agents under another machine's name.
		agent("devbox", "cc-0000dead", "/x", "main", "", "2026-11-17T13:00:00Z"),
	}}
	devbox := &fakeMachine{name: "devbox", agents: []agentapi.Agent{
		agent("devbox", "cx-00000003", "/work/infra", "main", "", "2026-11-17T11:00:00Z"),
	}}
	c := o.join(laptop)
	o.join(devbox)
	ctx := context.Background()

	var list []agentapi.Listed
	waitFor(t, "both machines to report", func() bool {
		list, _ = c.List(ctx, agentapi.Selector{})
		return len(list) == 3
	})
	// The laptop's group is newest (its subagent was active at 12:00), so it sorts first.
	if list[0].ID != "laptop/cc-00000001" || list[1].ID != "laptop/cc-00000002" || list[2].ID != "devbox/cx-00000003" {
		t.Fatalf("list = %v", ids(list))
	}
	infra, _ := c.List(ctx, agentapi.Selector{Cwd: "/work/infra"})
	if len(infra) != 1 || infra[0].Machine != "devbox" {
		t.Fatalf("cwd filter = %v", ids(infra))
	}

	// read is relayed to the owning machine; by default it starts at the last compaction.
	res, err := c.Read(ctx, "devbox/cx-00000003", agentapi.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Runs != 2 || res.Run != 2 || len(res.Entries) != 2 || res.Entries[0].Type != "compacted" || res.Cursor != "2026-11-17T12:00:00Z" {
		t.Fatalf("read = %+v", res)
	}
	newer, err := c.Read(ctx, "devbox/cx-00000003", agentapi.ReadOptions{After: res.Cursor})
	if err != nil || len(newer.Entries) != 0 {
		t.Fatalf("read after cursor = %+v, %v", newer, err)
	}
	if _, err := c.Read(ctx, "devbox/cx-0000beef", agentapi.ReadOptions{}); code(err) != "not_found" {
		t.Fatalf("read of a missing agent: %v", err)
	}

	// send by ID, and to a group (main agents only).
	if _, err := c.Send(ctx, agentapi.SendRequest{Target: agentapi.Selector{ID: "devbox/cx-00000003"}, Text: "rebase", From: "laptop"}); err != nil {
		t.Fatal(err)
	}
	out, err := c.Send(ctx, agentapi.SendRequest{Target: agentapi.Selector{All: true}, Text: "standup in 5"})
	if err != nil || len(out.Results) != 2 {
		t.Fatalf("send all = %+v, %v", out, err)
	}
	if len(devbox.sent) != 2 || devbox.sent[0].From != "laptop" || len(laptop.sent) != 1 {
		t.Fatalf("delivered: devbox %v, laptop %v", devbox.sent, laptop.sent)
	}

	// The sender is the calling machine, whatever name the caller claims.
	if _, err := c.Send(ctx, agentapi.SendRequest{Target: agentapi.Selector{ID: "devbox/cx-00000003"}, Text: "deploy", From: "devbox"}); err != nil {
		t.Fatal(err)
	}
	if got := devbox.sent[2].From; got != "devbox@laptop" {
		t.Fatalf("spoofed sender delivered as %q", got)
	}
	// A sending agent is named in the caller's namespace, so the reply goes back to it.
	for agent, want := range map[string]string{"cc-0000aaaa": "laptop/cc-0000aaaa", "devbox/cx-00000003": ""} {
		if _, err := c.Send(ctx, agentapi.SendRequest{Target: agentapi.Selector{ID: "devbox/cx-00000003"}, Text: "ping", Agent: agent}); err != nil {
			t.Fatal(err)
		}
		if got := devbox.sent[len(devbox.sent)-1].ReplyTo; got != want {
			t.Fatalf("agent %q: reply to %q, want %q", agent, got, want)
		}
	}
}

func TestDisconnectedMachineIsOfflineAndLeavingRevokes(t *testing.T) {
	o := newOrg(t)
	laptop := &fakeMachine{name: "laptop", agents: []agentapi.Agent{agent("laptop", "cc-00000001", "/w", "main", "", "")}}
	devbox := &fakeMachine{name: "devbox", agents: []agentapi.Agent{agent("devbox", "cx-00000003", "/w", "main", "", "")}}
	c := o.join(laptop)
	dev := o.join(devbox)
	ctx := context.Background()
	waitFor(t, "both machines", func() bool { l, _ := c.List(ctx, agentapi.Selector{}); return len(l) == 2 })

	o.cancel[1]() // the devbox daemon stops
	waitFor(t, "devbox offline", func() bool {
		l, _ := c.List(ctx, agentapi.Selector{Machine: "devbox"})
		return len(l) == 1 && l[0].Status == agentapi.StatusOffline
	})
	if _, err := c.Send(ctx, agentapi.SendRequest{Target: agentapi.Selector{ID: "devbox/cx-00000003"}, Text: "hi"}); code(err) != "offline" {
		t.Fatalf("send to an offline machine: %v", err)
	}

	if err := dev.Leave(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := dev.List(ctx, agentapi.Selector{}); code(err) != "unauthorized" {
		t.Fatalf("a machine that left still lists: %v", err)
	}
	// Its name is free again.
	if _, err := agentapi.Join(ctx, nil, o.srv.URL, o.token, "devbox"); err != nil {
		t.Fatal(err)
	}
	if _, err := agentapi.Join(ctx, nil, o.srv.URL, o.token, "laptop"); code(err) != "exists" {
		t.Fatalf("joining under a taken name: %v", err)
	}
	if _, err := agentapi.Join(ctx, nil, o.srv.URL, "cdj_wrong", "other"); code(err) != "not_found" {
		t.Fatalf("joining with a bad token: %v", err)
	}
}

func TestCredentialOnlyWorksForItsOwnOrg(t *testing.T) {
	o := newOrg(t)
	c := o.join(&fakeMachine{name: "laptop"})
	other := c
	other.Org = "someone-else"
	if _, err := other.List(context.Background(), agentapi.Selector{}); code(err) != "unauthorized" {
		t.Fatalf("cross-org list: %v", err)
	}
	req, _ := http.NewRequest("POST", o.srv.URL+"/v1/orgs", bytes.NewReader([]byte(`{"name":"x"}`)))
	req.Header.Set("Authorization", "Bearer "+c.Credential)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a machine credential created an org: %v %v", resp.Status, err)
	}
}

func TestACredentialTheServerCannotCheckIsNotRefused(t *testing.T) {
	o := newOrg(t)
	c := o.join(&fakeMachine{name: "laptop"})
	// The store goes away, as Cloud SQL does for a while: a daemon told "unauthorized" would think its
	// machine was removed.
	o.server.store.Close()
	if _, err := c.List(context.Background(), agentapi.Selector{}); code(err) != "unavailable" {
		t.Fatalf("a credential checked against a store that is down: %v", err)
	}
}

func ids(list []agentapi.Listed) []string {
	var out []string
	for _, a := range list {
		out = append(out, a.ID)
	}
	return out
}

func code(err error) string {
	var e *agentapi.Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func TestAskIsAnsweredOnTheMachineThatRunsTheAgent(t *testing.T) {
	o := newOrg(t)
	laptop := &fakeMachine{name: "laptop", agents: []agentapi.Agent{agent("laptop", "cc-00000001", "/w", "main", "", "")}}
	o.join(laptop)
	dc := o.join(&fakeMachine{name: "devbox"})
	ctx := context.Background()
	waitFor(t, "laptop to report", func() bool { l, _ := dc.List(ctx, agentapi.Selector{}); return len(l) == 1 })

	res, err := dc.Ask(ctx, agentapi.AskRequest{ID: "laptop/cc-00000001", Question: "which parser?", Agent: "cc-00000009"})
	if err != nil || res.Answer != "a copy of cc-00000001 says: which parser?" {
		t.Fatalf("ask = %+v, %v", res, err)
	}
	if len(laptop.asked) != 1 || laptop.asked[0].From != "devbox" || laptop.asked[0].ReplyTo != "devbox/cc-00000009" {
		t.Fatalf("laptop was asked %+v", laptop.asked)
	}
	if _, err := dc.Ask(ctx, agentapi.AskRequest{ID: "laptop/cc-00000001"}); code(err) != "bad_request" {
		t.Fatalf("empty question: %v", err)
	}
}

// startingMachine is a machine whose daemon starts agents.
type startingMachine struct {
	*fakeMachine
	started []agentapi.LocalStart
}

func (f *startingMachine) Start(_ context.Context, in agentapi.LocalStart) (agentapi.StartResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = append(f.started, in)
	return agentapi.StartResult{ID: f.name + "/cc-0000000a", Status: "registered", Mux: "tmux", Pane: "%1", Session: in.Session}, nil
}

func (f *startingMachine) Sessions(context.Context, agentapi.LocalSessions) (agentapi.SessionsResult, error) {
	return agentapi.SessionsResult{Mux: "tmux", Sessions: []agentapi.MuxSession{{Name: "evals", ID: "$0"}, {Name: "context-drop", ID: "$1"}}}, nil
}

func (f *startingMachine) starts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.started)
}

func TestStartIsRelayedToTheTargetMachineWithItsOrigin(t *testing.T) {
	o := newOrg(t)
	laptop := &startingMachine{fakeMachine: &fakeMachine{name: "laptop"}}
	o.joinAs("laptop", laptop)
	o.join(&fakeMachine{name: "old"})
	dc := o.join(&fakeMachine{name: "devbox"})
	ctx := context.Background()

	var res agentapi.StartResult
	var err error
	waitFor(t, "laptop to connect", func() bool {
		res, err = dc.Start(ctx, agentapi.StartRequest{Machine: "laptop", Kind: "claude", Dir: "/w", Prompt: "fix it", Agent: "cc-00000009"})
		return code(err) != "offline"
	})
	if err != nil || res.ID != "laptop/cc-0000000a" {
		t.Fatalf("start = %+v, %v", res, err)
	}
	got := laptop.started
	if len(got) != 1 || got[0].Origin == nil || got[0].Origin.Machine != "devbox" || got[0].ReplyTo != "devbox/cc-00000009" || got[0].Prompt != "fix it" {
		t.Fatalf("laptop was asked to start %+v", got)
	}
	// A daemon that cannot start agents says so.
	waitFor(t, "old to connect", func() bool {
		_, err = dc.Start(ctx, agentapi.StartRequest{Machine: "old", Kind: "claude"})
		return code(err) != "offline"
	})
	if _, err := dc.Start(ctx, agentapi.StartRequest{Machine: "old", Kind: "claude"}); code(err) != "unsupported" {
		t.Fatalf("start on a machine without Start: %v", err)
	}
	if _, err := dc.Start(ctx, agentapi.StartRequest{Machine: "laptop"}); code(err) != "bad_request" {
		t.Fatalf("start with no agent: %v", err)
	}
	// How to start it goes along, and the target's own config fills in the rest.
	appear, hour := 5*time.Minute, time.Hour
	opts := agentapi.StartOptions{Command: "dari {agent}", Pane: "%3", Args: []string{"--model", "opus"}, Timeout: &appear}
	if _, err := dc.Start(ctx, agentapi.StartRequest{Machine: "laptop", Kind: "claude", StartOptions: opts}); err != nil {
		t.Fatal(err)
	}
	if got := laptop.started[len(laptop.started)-1].StartOptions; !reflect.DeepEqual(got, opts) {
		t.Fatalf("laptop was asked to start with %+v", got)
	}
	if _, err := dc.Start(ctx, agentapi.StartRequest{Machine: "laptop", Kind: "claude", StartOptions: agentapi.StartOptions{Timeout: &hour}}); code(err) != "bad_request" {
		t.Fatalf("start with an hour to appear: %v", err)
	}
}

func TestSnapshotCopiesTheDatabaseWhenItChanged(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(filepath.Join(dir, "orgs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.CreateOrg("acme"); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "copy.db")
	if wrote, err := store.Snapshot(out, false); err != nil || !wrote {
		t.Fatalf("first snapshot: %v %v", wrote, err)
	}
	if wrote, _ := store.Snapshot(out, false); wrote {
		t.Fatal("snapshot with nothing changed")
	}
	copyStore, err := OpenStore(out)
	if err != nil {
		t.Fatal(err)
	}
	defer copyStore.Close()
	if !copyStore.HasOrg("acme") {
		t.Fatal("the copy lost the org")
	}
}

// A task runs while the server does, is told when the server is told to stop, and the server waits for it.
func TestATaskStopsWithTheServerAndIsWaitedFor(t *testing.T) {
	started, finished := make(chan struct{}), make(chan struct{})
	o := startOrg(t, testStore(t), "acme", func(s *Server) {
		s.Tasks = append(s.Tasks, func(ctx context.Context) {
			close(started)
			<-ctx.Done()
			time.Sleep(50 * time.Millisecond) // putting away what it was doing
			close(finished)
		})
	})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the task did not start")
	}
	o.stop()
	select {
	case <-finished:
	default:
		t.Fatal("the server stopped before its task had")
	}
}
