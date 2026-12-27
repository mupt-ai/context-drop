package hires

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/require"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/corehost"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// inboxHost is an in-memory hire host shared by runtime delivery, sender, and log fencing tests.
type inboxHost struct {
	corehost.CoreHost
	mu               sync.Mutex
	agent            hire
	revoked          bool
	failOnce         bool
	updates          int
	afterUpdate      func()
	entered, release chan struct{}
	entries          []extensionapi.Entry
	unfenced         bool
}

func (h *inboxHost) Loopback() string                  { return "http://synthetic.invalid" }
func (h *inboxHost) Log() *slog.Logger                 { return slog.Default() }
func (h *inboxHost) RepoConnected(string) (bool, bool) { return false, false }
func (h *inboxHost) ExtensionTools(context.Context, string, extensionapi.ToolAudience) []extensionapi.RegisteredTool {
	return nil
}
func (h *inboxHost) Get(_, _ string, v any) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.agent
	c.Pending = slices.Clone(c.Pending)
	v.(*orgState).Agents = map[string]*hire{"team": &c}
	return true, nil
}
func (h *inboxHost) Member(_, _ string) (string, string, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return "member", "epoch", !h.revoked, nil
}
func (h *inboxHost) UpdateAsHost(_ context.Context, _, _, _, cred string, v any, fn func(corehost.CheckMembership) error) error {
	h.mu.Lock()
	h.updates++
	if h.failOnce {
		h.failOnce = false
		h.mu.Unlock()
		return errors.New("store unavailable")
	}
	if !h.agent.hosts(cred) {
		h.mu.Unlock()
		return corehost.ErrHeld
	}
	v.(*orgState).Agents = map[string]*hire{"team": &h.agent}
	err := fn(func(string, string, string) (bool, error) { return !h.revoked, nil })
	after := h.afterUpdate
	h.mu.Unlock()
	if after != nil {
		after()
	}
	return err
}
func (h *inboxHost) Append(_, _ string, e extensionapi.Entry) error {
	h.unfenced = true
	h.entries = append(h.entries, e)
	return nil
}
func (h *inboxHost) FencedLog(_ context.Context, _, _, _, cred string, v any, auth func(corehost.CheckMembership) (string, error), op func(corehost.LockedLog) error) error {
	if h.entered != nil {
		close(h.entered)
		<-h.release
		h.entered = nil
	}
	if hostOf(cred) != h.agent.Host {
		return corehost.ErrHeld
	}
	v.(*orgState).Agents = map[string]*hire{"team": &h.agent}
	if _, err := auth(func(string, string, string) (bool, error) { return !h.revoked, nil }); err != nil {
		return err
	}
	return op(fakeLockedLog{h})
}

type fakeLockedLog struct{ h *inboxHost }

func (l fakeLockedLog) Append(e extensionapi.Entry) error {
	l.h.entries = append(l.h.entries, e)
	return nil
}
func (fakeLockedLog) Entries(int64) ([]extensionapi.Entry, error) { return nil, nil }
func (fakeLockedLog) Page(int64, int, int) ([]extensionapi.Entry, bool, error) {
	return nil, false, nil
}

type inboxWorker struct {
	*inboxHost
	t    *testing.T
	ctx  context.Context
	url  string
	done chan error
	wake chan struct{}
	*websocket.Conn
}

func newInboxWorker(t *testing.T, jobs ...job) *inboxWorker {
	const token = "fake-lease"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	h := &inboxHost{agent: hire{Name: "team", Session: "session", Host: hostOf(token), Pending: jobs}}
	e := &Ext{host: h, Key: "fake-key", API: "http://synthetic.invalid", Default: Model{Provider: "custom", Model: "fake"}, TurnTimeout: 300 * time.Millisecond}
	e.bindPolicy(orgState{}, &h.agent)
	r := &runner{e: e, org: "test", name: "team", session: "session", token: token}
	w := &inboxWorker{inboxHost: h, t: t, ctx: ctx, done: make(chan error, 1), wake: make(chan struct{}, 1)}
	srv := httptest.NewServer(http.HandlerFunc(func(res http.ResponseWriter, req *http.Request) {
		c, err := websocket.Accept(res, req, nil)
		if err == nil {
			defer c.CloseNow()
			err = r.routeInbox(ctx, token, c, w.wake)
		}
		w.done <- err
	}))
	t.Cleanup(srv.Close)
	w.url = srv.URL
	return w
}

func (w *inboxWorker) connect() {
	c, _, err := websocket.Dial(w.ctx, w.url, nil)
	if err != nil {
		w.t.Fatal(err)
	}
	w.Conn = c
	w.t.Cleanup(func() { c.CloseNow() })
}

func (w *inboxWorker) read(kind, id string) turnRequest {
	w.t.Helper()
	var f struct {
		Type, ID string
		Input    turnRequest
	}
	if err := wsjson.Read(w.ctx, w.Conn, &f); err != nil || f.Type != kind || firstOf(f.Input.ID, f.ID) != id {
		w.t.Fatalf("read %s %s: got %s %s (%v)", kind, id, f.Type, firstOf(f.Input.ID, f.ID), err)
	}
	return f.Input
}

func (w *inboxWorker) wait() error {
	w.t.Helper()
	select {
	case err := <-w.done:
		return err
	case <-w.ctx.Done():
		w.t.Fatal("inbox did not stop")
		return w.ctx.Err()
	}
}

func (w *inboxWorker) receipt(id string, status int, joined ...string) {
	f := workerInputFrame{Type: "receipt", ID: id, Status: status}
	f.Result.Steered = joined
	if err := wsjson.Write(w.ctx, w.Conn, f); err != nil {
		w.t.Fatal(err)
	}
}

func TestInboxDeliveryAndRecovery(t *testing.T) {
	t.Run("reconnects and timeout keep replay without spending retry budget", func(t *testing.T) {
		w := newInboxWorker(t, job{ID: "primary", Text: "hello", Sender: "alpha"}, job{ID: "offer", Text: "again", Sender: "alpha"}, job{ID: "next", Text: "other", Sender: "beta"})
		for i := range 8 {
			w.connect()
			in := w.read("input", "primary")
			require.That(t, !(i > 0 && !slices.Equal(in.Replay, []string{"offer"})), "lost replay: %v", in.Replay)
			w.read("input", "offer")
			w.read("handoff", "primary")
			if i == 7 {
				break
			}
			if i > 0 {
				w.CloseNow()
			}
			if err := w.wait(); err == nil || (i == 0 && !errors.Is(err, context.DeadlineExceeded)) {
				t.Fatalf("disconnect %d: %v", i, err)
			}
		}
		w.receipt("primary", 200, "offer")
		w.read("input", "next")
		w.receipt("next", 200)
		w.wait()
		require.That(t, len(w.agent.Pending) == 0 && w.agent.Turn == "", "receipt did not settle inputs")
	})

	t.Run("locked receipt parks uncertain scope and runs other scope", func(t *testing.T) {
		w := newInboxWorker(t, job{ID: "primary", Sender: "alpha"}, job{ID: "offer", Sender: "alpha"}, job{ID: "other", Sender: "beta"}, job{ID: "later", Sender: "alpha"})
		w.connect()
		in := w.read("input", "primary")
		w.read("input", "offer")
		w.read("handoff", "primary")
		w.receipt("primary", 423)
		other := w.read("input", "other")
		require.That(t, other.Scope != in.Scope && len(other.Replay) <= 0, "crossed scopes")
		w.receipt("other", 200)
		w.wait()
		p := w.agent.Pending
		require.That(t, len(p) == 3 && p[0].Parked && p[1].Steer == "primary" && p[2].ID == "later" && p[2].Tries == 0, "uncertain scope lost or resumed")
	})

	for _, kind := range []string{"member", "app"} {
		t.Run("revocation/"+kind, func(t *testing.T) {
			j := job{ID: "private", Requester: "member", MemberSince: "epoch"}
			if kind == "app" {
				j = job{ID: "private", API: &apiRef{Key: "key", Conversation: "private", Message: "m"}}
			}
			w := newInboxWorker(t, j, job{ID: "next", Sender: "other"})
			w.agent.APIKeys = []apiKey{{ID: "key"}}
			w.connect()
			w.read("input", "private")
			w.mu.Lock()
			w.agent.APIKeys, w.revoked = nil, true
			w.mu.Unlock()
			if kind == "member" {
				w.CloseNow()
			} else {
				w.wake <- struct{}{}
			}
			w.wait()
			w.connect()
			w.wait()
			if ready := w.agent.runnable(); len(ready) != 1 || ready[0].ID != "next" || !w.agent.Pending[0].Parked {
				t.Fatal("revocation did not fence private journal")
			}
		})
	}

	t.Run("old lease receipt cannot settle after takeover", func(t *testing.T) {
		w := newInboxWorker(t, job{ID: "primary", Sender: "a"}, job{ID: "offer", Sender: "a"})
		w.connect()
		w.read("input", "primary")
		w.read("input", "offer")
		w.mu.Lock()
		w.agent.Host, w.agent.Unsettled = hostOf("new-lease"), "primary"
		w.mu.Unlock()
		w.receipt("primary", 200, "offer")
		w.wait()
		a := w.agent
		require.That(t, a.Turn == "primary" && a.Unsettled == "primary" && len(a.Pending) == 2 && a.Pending[1].Steer == "primary", "old receipt settled successor inputs")
	})
}

func TestSenderRecoveryAndLogFencing(t *testing.T) {
	t.Run("confirmation retries queue write only", func(t *testing.T) {
		j := job{ID: "first", Grant: &senderGrant{}}
		h := &inboxHost{failOnce: true, agent: hire{Name: "team", Session: "test", Host: hostOf("fake-lease"), ModelFrom: senderPlan, Turn: j.ID, Unsettled: j.ID, Pending: []job{j, {ID: "next"}}}}
		r := runner{e: &Ext{host: h}, session: "test", name: "team", token: "fake-lease"}
		with := h.agent.thinking()
		r.finish(t.Context(), j, "", &with, true)
		if h.updates != 2 || h.agent.Unsettled != "" || h.agent.Turn != "" || len(h.agent.Pending) != 1 || h.agent.Pending[0].ID != "next" {
			t.Fatal("completion and removal not committed together")
		}
	})

	t.Run("deadline during mark preserves unsettled", func(t *testing.T) {
		for _, prev := range []string{"", "first"} {
			ctx, cancel := context.WithCancel(t.Context())
			j := job{ID: "first", Tries: 2}
			h := &inboxHost{afterUpdate: cancel, agent: hire{Name: "team", Session: "test", Host: hostOf("fake-lease"), ModelFrom: senderPlan, Turn: j.ID, Unsettled: prev, Pending: []job{j}}}
			r := runner{e: &Ext{host: h}, session: "test", name: "team", token: "fake-lease"}
			err := r.markSenderTurn(ctx, j, j.Tries)
			require.That(t, errors.Is(err, context.Canceled) && h.agent.Unsettled == prev, "deadline did not preserve pre-dispatch state")
		}
	})

	for _, status := range []int{http.StatusOK, http.StatusConflict} {
		t.Run("reconcile/"+http.StatusText(status), func(t *testing.T) {
			const token = "fake-lease"
			j := job{ID: "alpha", Tries: 1, Scope: "alpha-scope", Grant: &senderGrant{}}
			h := &inboxHost{agent: hire{Name: "team", Session: "session", Host: hostOf(token), ModelFrom: senderPlan, Turn: j.ID, Unsettled: j.ID, UnsettledScope: j.Scope, Pending: []job{j, {ID: "beta"}}}}
			var calls int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				calls++
				var body map[string]any
				_ = json.NewDecoder(req.Body).Decode(&body)
				if req.URL.Path != "/v1/turn/status" || body["id"] != "alpha" || body["scope"] != "alpha-scope" || body["token"] != token || body["key"] != nil {
					t.Errorf("bad probe %s: %v", req.URL.Path, body)
				}
				if status != http.StatusOK {
					http.Error(w, "revoked", status)
					return
				}
				_, _ = w.Write([]byte(`{"status":"done"}`))
			}))
			defer srv.Close()
			r := &runner{e: &Ext{host: h, API: "http://synthetic.invalid", Worker: srv.URL, WorkerToken: "fake-worker"}, org: "test", name: "team", session: "session", token: token}
			ok := r.reconcileSender(t.Context(), h.agent, j, token)
			require.Equal(t, calls, 1)
			if status == http.StatusOK {
				require.That(t, ok && len(h.agent.Pending) == 1 && h.agent.Pending[0].ID == "beta" && h.agent.Unsettled == "" && h.agent.Turn == "", "not reconciled: %+v", h.agent)
				h.agent.Unsettled, h.agent.UnsettledScope = j.ID, j.Scope
				beta, _ := r.claim()
				prevScope := beta.turnJob().Scope
				h.agent.Model = Model{Provider: "custom", Model: "changed"}
				require.That(t, r.reconcileSender(t.Context(), beta, *beta.turnJob(), token) && h.agent.Unsettled == "", "orphan not cleared")
				fresh, err := r.claim()
				require.That(t, err == nil && fresh.turnJob().Tries == 1 && fresh.turnJob().Scope != prevScope, "orphan recovery must stay on try 1 and rebind policy")
			} else if ok || len(h.agent.Pending) != 2 || h.agent.Unsettled != "alpha" || h.agent.Turn != "alpha" {
				t.Fatalf("denied probe released payer: %+v", h.agent)
			}
		})
	}

	t.Run("log commit fences lease at append", func(t *testing.T) {
		j := job{ID: "turn-1", Sender: "synthetic"}
		agent := hire{Name: "team", Session: "same", Host: hostOf("old"), Turn: j.ID}
		h := &inboxHost{entered: make(chan struct{}), release: make(chan struct{})}
		ext := &Ext{host: h}
		ext.bindPolicy(orgState{}, &agent)
		j.Scope = agent.inputScope(j)
		agent.Pending = []job{j}
		h.agent = agent
		commit := func(token, id string) int {
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"turn":"`+j.ID+`","scope":"`+j.Scope+`","seq":1,"id":"`+id+`","data":"{}"}`))
			req.Header.Set("Authorization", "Bearer "+token)
			res := httptest.NewRecorder()
			ext.handleLogCommit(res, req, extensionapi.Caller{Org: "test", Machine: Machine("team")})
			return res.Code
		}
		done := make(chan int, 1)
		go func() { done <- commit("old", "loser") }()
		<-h.entered
		h.agent.Host = hostOf("new")
		close(h.release)
		require.Equal(t, <-done, http.StatusConflict)
		if code := commit("new", "winner"); code != http.StatusOK || h.unfenced || len(h.entries) != 1 || h.entries[0].ID != "winner" {
			t.Fatalf("commit: code=%d unfenced=%v entries=%+v", code, h.unfenced, h.entries)
		}
	})
}

func TestSteerParkAndScopeRules(t *testing.T) {
	ids := func(js []job) (out []string) {
		for _, j := range js {
			out = append(out, j.ID)
		}
		return out
	}
	app := &apiRef{Key: "k1", Conversation: "c1"}
	c := hire{Turn: "a", Pending: []job{
		{ID: "a", Requester: "u_ada", MemberSince: "epoch", Tries: 1},
		{ID: "b", Requester: "u_ada", MemberSince: "epoch"},
		{ID: "c", Requester: "u_ada", MemberSince: "epoch"},
		{ID: "d", Requester: "u_bob"},
		{ID: "e", Requester: "u_ada", MemberSince: "epoch"},
	}}
	c.Pending[0].Scope = c.inputScope(c.Pending[0])
	if got, ch := c.steer("a", nil, maxPending); !ch || !slices.Equal(ids(got), []string{"b", "c"}) || !c.steered(c.Pending[1]) || c.Pending[3].Steer != "" {
		t.Fatalf("steer prefix: %v %v", ids(got), ch)
	}
	if got, ch := c.steer("a", []string{"b"}, maxPending); ch || !slices.Equal(ids(got), []string{"c"}) {
		t.Fatalf("incremental steer: %v %v", ids(got), ch)
	}
	if got, ch := c.steer("old", nil, maxPending); ch || len(got) != 0 {
		t.Fatal("ended turn steered")
	}
	if got, ch := (&hire{ModelFrom: senderPlan, Turn: "a", Pending: []job{{ID: "a"}, {ID: "b", Steer: "a"}}}).steer("a", nil, maxPending); ch || len(got) != 0 {
		t.Fatal("sender plan steered")
	}
	for _, tc := range [][2]job{
		{{ID: "a"}, {ID: "b", API: app}}, {{ID: "a", API: app}, {ID: "b"}}, {{ID: "a", API: app}, {ID: "b", API: app}},
		{{ID: "a", Grant: &senderGrant{}}, {ID: "b", Steer: "a"}}, {{ID: "a"}, {ID: "b", Grant: &senderGrant{}, Steer: "a"}},
		{{ID: "a", MemberSince: "now"}, {ID: "b", MemberSince: "then", Steer: "a"}}, {{ID: "a", MemberSince: "now"}, {ID: "b"}},
		{{ID: "a", Requester: "u_ada", MemberSince: "epoch"}, {ID: "b", Requester: "u_bob"}},
		{{ID: "a"}, {ID: "b", Requester: "u_ada", MemberSince: "epoch"}}, {{ID: "a"}, {ID: "b"}},
		{{ID: "a", Sender: "extension/x/a"}, {ID: "b", Sender: "extension/x/b"}},
		{{ID: "a", Sender: "machine/a"}, {ID: "b", Sender: "machine/b"}},
		{{ID: "a", Sender: "machine/a"}, {ID: "b", Sender: "machine/a", Tries: 1}},
	} {
		h := hire{Turn: "a", Pending: []job{tc[0], tc[1]}}
		h.Pending[0].Scope = h.inputScope(tc[0])
		if got, ch := h.steer("a", nil, maxPending); ch || len(got) != 0 || h.Pending[1].Steer != tc[1].Steer {
			t.Errorf("incompatible pair steered: %+v", tc)
		}
	}

	s := hire{Turn: "a", Pending: []job{{ID: "a", Tries: 1}, {ID: "b", Steer: "a"}, {ID: "c", Steer: "a", Scope: "old"}, {ID: "d"}}}
	s.settle("a", []string{"b", "d"})
	require.That(t, slices.Equal(ids(s.Pending), []string{"a", "c", "d"}) && s.Pending[1].Steer == "" && s.Pending[1].Scope == "", "settle: %+v", s.Pending)
	require.That(t, !s.taken(job{ID: "b"}) && s.taken(job{ID: "b", Tries: 1}) && s.taken(job{ID: "b", Steer: "a"}) && !s.taken(job{ID: "b", Steer: "old"}), "taken mismatch")

	active := job{ID: "active", Sender: "same"}
	active.Scope = (&hire{}).inputScope(active)
	wait := job{ID: "waiting", Sender: "same", Tries: 1}
	if st := (hire{Pending: []job{active, wait, {ID: "other", Sender: "different"}}}); handoffNeeded(st, active, nil) || !handoffNeeded(st, active, []string{wait.ID}) {
		t.Fatal("handoffNeeded queue-head rule failed")
	}
	appJob := job{ID: "app", API: app}
	appJob.Scope = (&hire{}).inputScope(appJob)
	wait.API = app
	require.That(t, !handoffNeeded(hire{Pending: []job{appJob, wait}}, appJob, nil), "same app conversation triggered handoff")
	for _, invalid := range [][]string{{"a", "a"}, {"b", "a"}, {"unknown"}} {
		require.That(t, !validReceipt([]string{"a"}, []string{"a", "b"}, invalid), "accepted invalid receipt %v", invalid)
	}

	p := hire{scopePolicy: "p1"}
	first := job{ID: "first", Sender: "alpha", Parked: true}
	first.Scope = p.inputScope(first)
	otherScope := p.inputScope(job{ID: "other", Sender: "beta"})
	p.Pending = []job{first, {ID: "offer", Sender: "alpha", Scope: first.Scope, Steer: first.ID}, {ID: "next", Sender: "alpha"}}
	p.scopePolicy = "p2"
	if ready := p.runnable(); len(ready) != 1 || ready[0].ID != "next" {
		t.Fatalf("policy change runnable: %+v", ready)
	}
	p.scopePolicy = "p1"
	require.Equal(t, len(p.runnable()), 0)
	p.Denied = []string{"message_agent"}
	require.NoError(t, p.archiveParked(first.ID))
	p.Denied = nil
	gen2 := p.inputScope(job{ID: "next", Sender: "alpha"})
	require.That(t, gen2 != first.Scope && p.inputScope(job{ID: "other", Sender: "beta"}) == otherScope, "archive reopened parked scope or rotated other sender")
	p.Pending = []job{{ID: "next", Sender: "alpha", Scope: gen2, Parked: true}}
	require.NoError(t, p.archiveParked("next"))
	if gen3 := p.inputScope(job{ID: "third", Sender: "alpha"}); gen3 == first.Scope || gen3 == gen2 {
		t.Fatal("second archive reopened retired generation")
	}
	leg := hire{Pending: []job{{ID: "leg", Tries: 2, Parked: true}, {ID: "off", Steer: "leg"}, {ID: "new", Sender: "alpha"}}, Unsettled: "leg"}
	if len(leg.runnable()) != 0 || leg.archiveParked("leg") != nil || leg.Unsettled != "" || len(leg.Archived) != 2 || len(leg.runnable()) != 1 || leg.ScopeGeneration[""] != "" {
		t.Fatalf("legacy parked archive failed: %+v", leg)
	}
}
