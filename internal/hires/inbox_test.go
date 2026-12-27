package hires

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/corehost"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// inboxHost is an in-memory hire record, not a provider or production host.
type inboxHost struct {
	corehost.CoreHost
	mu      sync.Mutex
	agent   hire
	revoked bool
}

func (h *inboxHost) Loopback() string  { return "http://synthetic.invalid" }
func (h *inboxHost) Log() *slog.Logger { return slog.Default() }
func (h *inboxHost) Get(_, _ string, v any) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.agent
	c.Pending = append([]job(nil), c.Pending...)
	v.(*orgState).Agents = map[string]*hire{"team": &c}
	return true, nil
}

func (h *inboxHost) UpdateAsHost(_ context.Context, _, _, _, credential string, v any, fn func(corehost.CheckMembership) error) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.agent.hosts(credential) {
		return corehost.ErrHeld
	}
	v.(*orgState).Agents = map[string]*hire{"team": &h.agent}
	return fn(func(string, string, string) (bool, error) { return !h.revoked, nil })
}

func (h *inboxHost) RepoConnected(string) (bool, bool) { return false, false }
func (h *inboxHost) ExtensionTools(context.Context, string, extensionapi.ToolAudience) []extensionapi.RegisteredTool {
	return nil
}

func (h *inboxHost) Member(_, _ string) (string, string, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return "member", "epoch", !h.revoked, nil
}

// Run the real inbox against a worker that can disconnect at any frame.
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
	if err := wsjson.Read(w.ctx, w.Conn, &f); err != nil {
		w.t.Fatal(err)
	}
	if f.Type != kind || firstOf(f.Input.ID, f.ID) != id {
		w.t.Fatalf("expected %s %s, got %s %s", kind, id, f.Type, firstOf(f.Input.ID, f.ID))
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

func TestInboxRecovery(t *testing.T) {
	w := newInboxWorker(t, job{ID: "primary", Text: "hello", Sender: "alpha"}, job{ID: "offer", Text: "again", Sender: "alpha"}, job{ID: "next", Text: "other", Sender: "beta"})
	// Lose one receipt to timeout and six to disconnects. None spend the model retry budget.
	for i := range 8 {
		w.connect()
		in := w.read("input", "primary")
		if i > 0 && !slices.Equal(in.Replay, []string{"offer"}) {
			t.Fatalf("lost replay authorization: %v", in.Replay)
		}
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
	if len(w.agent.Pending) != 0 || w.agent.Turn != "" {
		t.Fatal("receipt did not settle inputs")
	}
}

func TestInboxUncertainScope(t *testing.T) {
	w := newInboxWorker(t, job{ID: "primary", Text: "hello", Sender: "alpha"}, job{ID: "offer", Text: "again", Sender: "alpha"}, job{ID: "other", Text: "other", Sender: "beta"}, job{ID: "later", Text: "deferred", Sender: "alpha"})
	w.connect()
	in := w.read("input", "primary")
	w.read("input", "offer")
	w.read("handoff", "primary")
	w.receipt("primary", 423)
	other := w.read("input", "other")
	if other.Scope == in.Scope || len(other.Replay) > 0 {
		t.Fatal("crossed scopes")
	}
	w.receipt("other", 200)
	w.wait()
	p := w.agent.Pending
	if len(p) != 3 || !p[0].Parked || p[1].Steer != "primary" || p[2].ID != "later" || p[2].Tries != 0 {
		t.Fatal("uncertain scope was lost or resumed")
	}
}

func TestInboxRevocation(t *testing.T) {
	for _, kind := range []string{"member", "app"} {
		t.Run(kind, func(t *testing.T) {
			j := job{ID: "private", Text: "hello", Requester: "member", MemberSince: "epoch"}
			if kind == "app" {
				j = job{ID: "private", Text: "hello", API: &apiRef{Key: "key", Conversation: "private", Message: "m"}}
			}
			w := newInboxWorker(t, j, job{ID: "next", Text: "other", Sender: "other"})
			w.agent.APIKeys = []apiKey{{ID: "key"}}
			w.connect()
			w.read("input", "private")
			w.mu.Lock()
			w.agent.APIKeys = nil
			w.revoked = true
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
}

func TestHandoffRequiresDifferentScopeAtQueueHead(t *testing.T) {
	st := hire{}
	active := job{ID: "active", Sender: "same"}
	active.Scope = st.inputScope(active)
	waiting := job{ID: "waiting", Sender: "same", Tries: 1}
	other := job{ID: "other", Sender: "different"}
	st.Pending = []job{active, waiting, other}
	if handoffNeeded(st, active, nil) {
		t.Fatal("a compatible but unoffered input or one behind it cannot stop the active run")
	}
	if !handoffNeeded(st, active, []string{waiting.ID}) {
		t.Fatal("the first unoffered input needs a handoff when it has another authority")
	}
	app := job{ID: "app", API: &apiRef{Key: "test", Conversation: "room"}}
	app.Scope = st.inputScope(app)
	waiting.API = app.API
	st.Pending = []job{app, waiting}
	if handoffNeeded(st, app, nil) {
		t.Fatal("same app and conversation are separately receipted, not interrupted")
	}
}

func TestInboxReceiptOrder(t *testing.T) {
	replay, sent := []string{"a"}, []string{"a", "b"}
	for _, invalid := range [][]string{{"a", "a"}, {"b", "a"}, {"unknown"}} {
		if validReceipt(replay, sent, invalid) {
			t.Fatalf("accepted %v", invalid)
		}
	}
}

// The successor can be recovering the very same turn. Even a valid receipt
// from the old socket must not remove inputs after a lease change.
func TestOldOwnerCannotFinishAfterTakeover(t *testing.T) {
	w := newInboxWorker(t, job{ID: "primary", Sender: "a"}, job{ID: "offer", Sender: "a"})
	w.connect()
	w.read("input", "primary")
	w.read("input", "offer")
	w.mu.Lock()
	w.agent.Host = hostOf("new-lease")
	w.agent.Unsettled = "primary"
	w.mu.Unlock()
	w.receipt("primary", 200, "offer")
	w.wait()
	a := w.agent
	if a.Turn != "primary" || a.Unsettled != "primary" || len(a.Pending) != 2 || a.Pending[1].Steer != "primary" {
		t.Fatal("old receipt settled the successor's inputs")
	}
}
