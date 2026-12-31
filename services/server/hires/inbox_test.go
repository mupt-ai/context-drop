package hires

import (
	"cmp"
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

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/requiretest"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/services/server/corehost"
)

// inboxHost is an in-memory CoreHost for synthetic runtime tests.
type inboxHost struct {
	corehost.CoreHost
	mu                sync.Mutex
	agent             hire
	revoked, failOnce bool
	updates           int
	afterUpdate       func()
}

func (h *inboxHost) Loopback() string                  { return "http://synthetic.invalid" }
func (h *inboxHost) Log() *slog.Logger                 { return slog.Default() }
func (h *inboxHost) RepoConnected(string) (bool, bool) { return false, false }
func (h *inboxHost) ExtensionTools(context.Context, string, sdk.ToolAudience) []sdk.RegisteredTool {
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
func (h *inboxHost) KeySince(string, string, string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.revoked {
		return "", nil
	}
	return "epoch", nil
}

// inboxHeld is the host while it holds the hire, whose apps hear nothing here.
type inboxHeld struct{ *inboxHost }

func (h inboxHeld) ReadWeb(string, string) error                 { return nil }
func (h inboxHeld) Current(string, string, string) (bool, error) { return !h.revoked, nil }
func (h inboxHeld) Answer(string, string, string, agentapi.App, corehost.Answer) error {
	return corehost.ErrKeyRevoked
}

func (h *inboxHost) UpdateAsHost(_ context.Context, _, _, _, cred string, v any, fn func(corehost.Held) error) error {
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
	err := fn(inboxHeld{h})
	after := h.afterUpdate
	h.mu.Unlock()
	if after != nil {
		after()
	}
	return err
}

type inboxWorker struct {
	*inboxHost
	t    *testing.T
	ctx  context.Context
	url  string
	done chan error
	wake chan struct{}
	ext  *Ext
	*websocket.Conn
}

func newInboxWorker(t *testing.T, jobs ...job) *inboxWorker {
	const token = "fake-lease"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	h := &inboxHost{agent: hire{Name: "team", Session: "session", Host: hostOf(token), BroughtIn: true, Pending: jobs}}
	e := &Ext{host: h, Key: "fake-key", API: "http://synthetic.invalid", Default: hireapi.Model{Provider: "custom", Model: "fake"}, TurnTimeout: 300 * time.Millisecond}
	e.bindPolicy(orgState{}, &h.agent)
	r := &runner{e: e, org: "test", name: "team", session: "session", token: token}
	w := &inboxWorker{inboxHost: h, t: t, ctx: ctx, done: make(chan error, 1), wake: make(chan struct{}, 1), ext: e}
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

func (w *inboxWorker) dial() {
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
	if err := wsjson.Read(w.ctx, w.Conn, &f); err != nil || f.Type != kind || cmp.Or(f.Input.ID, f.ID) != id {
		w.t.Fatalf("read %s %s: got %s %s (%v)", kind, id, f.Type, cmp.Or(f.Input.ID, f.ID), err)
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
	t.Run("reconnects keep replay without retry budget", func(t *testing.T) {
		w := newInboxWorker(t, job{ID: "primary", Sender: "machine/alpha"}, job{ID: "offer", Sender: "machine/beta"}, job{ID: "next", Sender: "extension/x"})
		for i := range 8 {
			w.dial()
			in := w.read("input", "primary")
			requiretest.That(t, !(i > 0 && !slices.Equal(in.Replay, []string{"offer"})), "lost replay: %v", in.Replay)
			w.read("input", "offer")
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
		requiretest.That(t, len(w.agent.Pending) == 0 && w.agent.Turn == "", "receipt did not settle inputs")
	})

	t.Run("a message that joins has its full time", func(t *testing.T) {
		w := newInboxWorker(t, job{ID: "primary", Sender: "machine/alpha"})
		w.ext.TurnTimeout = 600 * time.Millisecond
		w.dial()
		w.read("input", "primary")
		time.Sleep(200 * time.Millisecond)
		w.mu.Lock()
		w.agent.Pending = append(w.agent.Pending, job{ID: "offer", Sender: "machine/beta"})
		w.mu.Unlock()
		w.wake <- struct{}{}
		w.read("input", "offer")
		time.Sleep(500 * time.Millisecond)
		w.receipt("primary", 200, "offer")
		requiretest.NoError(t, w.wait())
		requiretest.Equal(t, len(w.agent.Pending), 0)
	})

	t.Run("reconnect after mid-turn machine grant resumes the turn", func(t *testing.T) {
		w := newInboxWorker(t, job{ID: "primary", Sender: "machine/alpha"}, job{ID: "follow", Sender: "machine/alpha"})
		w.mu.Lock()
		w.agent.Machines = []string{"mini"}
		w.mu.Unlock()

		w.dial()
		first := w.read("input", "primary")
		w.read("input", "follow")

		// Expand machine access mid-turn, then drop the connection so routeInbox retries prepareInput (Tries == 2).
		w.mu.Lock()
		w.agent.MachineAccess = map[string]machineAccessPolicy{
			"desk": {Target: "m-desk", Generation: "g1", Owner: "u_bob", OwnerSince: "2026-01-01T00:00:00Z", Grant: &machineScope{Read: true}},
		}
		w.mu.Unlock()
		w.CloseNow()
		requiretest.That(t, w.wait() != nil, "expected disconnect error")

		// The turn starts again in the same log, with what it had been offered.
		w.dial()
		resumed := w.read("input", "primary")
		requiretest.Equal(t, resumed.Scope, first.Scope)
		requiretest.That(t, slices.Equal(resumed.Replay, []string{"follow"}), "lost replay: %v", resumed.Replay)
		w.read("input", "follow")
		w.receipt("primary", 200, "follow")
		requiretest.NoError(t, w.wait())
		requiretest.That(t, len(w.agent.Pending) == 0 && w.agent.Turn == "", "turns did not settle cleanly: %+v", w.agent.Pending)
	})

	t.Run("locked receipt fails its message and the log goes on", func(t *testing.T) {
		w := newInboxWorker(t, job{ID: "primary", Sender: "machine/alpha"}, job{ID: "offer", Sender: "machine/beta"}, job{ID: "outside", Sender: "extension/x"})
		w.dial()
		in := w.read("input", "primary")
		w.read("input", "offer")
		w.receipt("primary", 423)
		offer := w.read("input", "offer")
		requiretest.That(t, offer.Scope == in.Scope && len(offer.Replay) == 0, "the org's log did not go on: %+v", offer)
		w.receipt("offer", 200)
		outside := w.read("input", "outside")
		requiretest.That(t, outside.Scope != in.Scope, "crossed scopes")
		w.receipt("outside", 200)
		requiretest.NoError(t, w.wait())
		requiretest.That(t, len(w.agent.Pending) == 0 && len(w.agent.Recent) == 3 && w.agent.Recent[2].Failed && w.agent.Recent[2].Messages == 1, "lost failure or queued work: %+v", w.agent.Recent)
	})

	for _, kind := range []string{"member", "app"} {
		t.Run("revocation/"+kind, func(t *testing.T) {
			j := job{ID: "private", Requester: "member", MemberSince: "epoch"}
			if kind == "app" {
				j = job{ID: "private", OrgKey: "key", MemberSince: "epoch", App: &agentapi.App{Thread: "private", Message: "m"}}
			}
			w := newInboxWorker(t, j, job{ID: "next", Sender: "extension/x"})
			w.dial()
			w.read("input", "private")
			w.mu.Lock()
			w.revoked = true
			w.mu.Unlock()
			if kind == "member" {
				w.CloseNow()
			} else {
				w.wake <- struct{}{}
			}
			w.wait()
			w.dial()
			w.read("input", "next")
			w.receipt("next", 200)
			requiretest.NoError(t, w.wait())
			requiretest.That(t, len(w.agent.Pending) == 0 && w.agent.Recent[1].Failed, "revocation did not fence private journal")
		})
	}

	t.Run("old lease receipt ignored after takeover", func(t *testing.T) {
		w := newInboxWorker(t, job{ID: "primary", Sender: "a"}, job{ID: "offer", Sender: "a"})
		w.dial()
		w.read("input", "primary")
		w.read("input", "offer")
		w.mu.Lock()
		w.agent.Host, w.agent.Unsettled = hostOf("new-lease"), "primary"
		w.mu.Unlock()
		w.receipt("primary", 200, "offer")
		w.wait()
		a := w.agent
		requiretest.That(t, a.Turn == "primary" && a.Unsettled == "primary" && len(a.Pending) == 2 && a.Pending[1].Steer == "primary", "old receipt settled successor inputs")
	})
}

func TestSenderRecovery(t *testing.T) {
	t.Run("confirmation retries queue write only", func(t *testing.T) {
		j := job{ID: "first", Grant: &senderGrant{}}
		h := &inboxHost{failOnce: true, agent: hire{Name: "team", Session: "test", Host: hostOf("fake-lease"), ModelFrom: senderPlan, Turn: j.ID, Unsettled: j.ID, Pending: []job{j, {ID: "next"}}}}
		r := runner{e: &Ext{host: h}, session: "test", name: "team", token: "fake-lease"}
		with := h.agent.thinking()
		r.finish(t.Context(), j, turnResult{with: &with, confirmedSender: true})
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
			err := r.markSenderTurn(ctx, j)
			requiretest.That(t, errors.Is(err, context.Canceled) && h.agent.Unsettled == prev, "deadline did not preserve pre-dispatch state")
		}
	})

	for _, status := range []int{http.StatusOK, http.StatusConflict} {
		t.Run("reconcile/"+http.StatusText(status), func(t *testing.T) {
			const token = "fake-lease"
			j := job{ID: "alpha", Tries: 1, Scope: "alpha-scope", Grant: &senderGrant{}}
			h := &inboxHost{agent: hire{Name: "team", Session: "session", Host: hostOf(token), ModelFrom: senderPlan, Turn: j.ID, Unsettled: j.ID, UnsettledScope: j.Scope, Pending: []job{j, {ID: "beta", Org: true}}}}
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
			requiretest.Equal(t, calls, 1)
			if status == http.StatusOK {
				requiretest.That(t, ok && len(h.agent.Pending) == 1 && h.agent.Pending[0].ID == "beta" && h.agent.Unsettled == "" && h.agent.Turn == "", "not reconciled: %+v", h.agent)
				h.agent.Unsettled, h.agent.UnsettledScope = j.ID, j.Scope
				beta, _ := r.claim()
				prevPolicy := beta.turnJob().Policy
				h.agent.Model = hireapi.Model{Provider: "custom", Model: "changed"}
				requiretest.That(t, r.reconcileSender(t.Context(), beta, *beta.turnJob(), token) && h.agent.Unsettled == "", "orphan not cleared")
				fresh, err := r.claim()
				requiretest.That(t, err == nil && fresh.turnJob().Tries == 1 && fresh.turnJob().Policy != prevPolicy, "orphan recovery must keep try 1 and rebind policy")
			} else if ok || len(h.agent.Pending) != 2 || h.agent.Unsettled != "alpha" || h.agent.Turn != "alpha" {
				t.Fatalf("denied probe released payer: %+v", h.agent)
			}
		})
	}
}

func TestWhatJoinsATurn(t *testing.T) {
	app := &agentapi.App{Thread: "c1"}
	ada := job{ID: "a", Requester: "ada", MemberSince: "1", Sender: "website"}
	for _, tc := range []struct {
		name  string
		turn  job
		wait  job
		joins bool
	}{
		{"the same chat", ada, job{Requester: "ada", MemberSince: "1", Sender: "website"}, true},
		{"another person", ada, job{Requester: "bob", MemberSince: "1", Sender: "extension/slack/D1"}, true},
		{"another agent", job{ID: "a", Sender: "machine/a"}, job{Sender: "machine/b"}, true},
		{"an older hire without an org mark", ada, job{Sender: "isolated/b", Requester: "ada", MemberSince: "1"}, false},
		{"the org itself", ada, job{Org: true}, true},
		{"nobody the server knows of", ada, job{}, false},
		{"someone unknown", ada, job{Sender: "extension/slack/C1"}, false},
		{"an API key", ada, job{Requester: "ada", MemberSince: "1", OrgKey: "key", KeyOwner: "ada"}, false},
		{"an app", ada, job{OrgKey: "key", App: app}, false},
		{"an app's own thread", job{ID: "a", OrgKey: "key", App: app}, job{OrgKey: "key", App: app}, false},
		{"one its sender pays for", ada, job{Requester: "ada", MemberSince: "1", Grant: &senderGrant{}}, false},
		{"one started before", ada, job{Requester: "ada", MemberSince: "1", Tries: 1}, false},
		{"the same outsider", job{ID: "a", Sender: "extension/x"}, job{Sender: "extension/x"}, true},
		{"another outsider", job{ID: "a", Sender: "extension/x"}, job{Sender: "extension/y"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.wait.ID = "b"
			h := hire{Turn: "a", Pending: []job{tc.turn, tc.wait}}
			h.Pending[0].Scope, h.Pending[0].Policy = h.inputScope(tc.turn), h.baseInputScope(tc.turn)
			got, changed, err := h.steer("a", nil, maxPending, nil)
			requiretest.NoError(t, err)
			requiretest.That(t, changed == tc.joins && len(got) == len(h.Pending[1].Steer), "joined: %v, marked %q", got, h.Pending[1].Steer)
		})
	}

	// After a while a turn takes in only more from the chats it is on, so that it ends.
	h := hire{Turn: "a", Pending: []job{ada, {ID: "b", Requester: "bob", MemberSince: "1"}, {ID: "c", Requester: "ada", MemberSince: "1", Sender: "website"}}}
	t0 := &h.Pending[0]
	t0.Scope, t0.Policy, t0.OpenUntil = orgScope, h.baseInputScope(ada), time.Now().Add(-time.Second)
	got, _, err := h.steer("a", nil, maxPending, nil)
	requiretest.NoError(t, err)
	requiretest.That(t, len(got) == 1 && got[0].ID == "c", "joined a turn that takes no one else: %+v", got)

	// Only an answer to a chat with something newer waits for it.
	h.Pending[1].Steer = "a"
	requiretest.Equal(t, strings.Join(h.unseenSteers([]string{}), " "), "c")
	requiretest.Equal(t, len(h.unseenSteers([]string{"c"})), 0)

	for _, invalid := range [][]string{{"a", "a"}, {"unknown"}} {
		requiretest.That(t, !validReceipt([]string{"a"}, []string{"a", "b"}, invalid), "accepted invalid receipt %v", invalid)
	}
}

// What joins a turn brings no more than one message's worth of images, which is what an entry of the log has room for. The
// rest waits, and keeps no answer in its chat waiting with it.
func TestImagesThatJoinATurnAreBounded(t *testing.T) {
	image := func(size int64) []agentapi.Attachment { return []agentapi.Attachment{{Size: size}} }
	ada := func(id string, files []agentapi.Attachment) job {
		return job{ID: id, Requester: "ada", MemberSince: "1", Sender: "website", Files: files}
	}
	h := hire{Turn: "a", Pending: []job{ada("a", image(maxAttachedBytes)), ada("b", image(6<<20)), ada("c", image(5<<20)), ada("d", nil), ada("e", image(4<<20)), ada("f", image(1))}}
	t0 := &h.Pending[0]
	t0.Scope, t0.Policy = orgScope, h.baseInputScope(*t0)
	got, _, err := h.steer("a", nil, maxPending, nil)
	requiretest.NoError(t, err)
	var ids []string
	for _, j := range got {
		ids = append(ids, j.ID)
	}
	requiretest.Slice(t, ids, []string{"b", "d", "e"})
	requiretest.Slice(t, h.unseenSteers([]string{"b"}), []string{"d", "e"})
	requiretest.Equal(t, len(h.unseenSteers(ids)), 0)
}

func TestLegacyParkedRestart(t *testing.T) {
	w := newInboxWorker(t)
	first := job{ID: "first", Sender: "machine/alpha", LegacyParked: true, Tries: 1}
	first.Scope = w.agent.ownScope(first)
	other := w.agent.inputScope(job{Sender: "machine/beta"})
	w.agent.Pending = []job{first, {ID: "offer", Steer: first.ID, Scope: first.Scope}, {ID: "legacy", LegacyParked: true}, {ID: "next", Sender: "machine/alpha"}}
	w.agent.Unsettled, w.agent.UnsettledScope = first.ID, first.Scope
	for range 2 {
		data, err := json.Marshal(orgState{Agents: map[string]*hire{"team": &w.agent}})
		requiretest.NoError(t, err)
		var state orgState
		requiretest.NoError(t, json.Unmarshal(data, &state))
		policy := w.agent.scopePolicy
		w.agent = *state.Agents["team"]
		w.agent.scopePolicy = policy
		requiretest.That(t, len(w.agent.Pending) == 1 && w.agent.Pending[0].ID == "next" && w.agent.Unsettled == "" && w.agent.Failed == uncertainFailure && len(w.agent.Recent) == 2, "restart lost or replayed work: %+v", w.agent.Pending)
		requiretest.Equal(t, w.agent.inputScope(job{Sender: "machine/beta"}), other)
	}
	w.dial()
	next := w.read("input", "next")
	requiretest.That(t, next.Scope == orgScope && len(next.Replay) == 0, "reopened retired scope")
	w.receipt("next", 200)
	requiretest.NoError(t, w.wait())
}

func TestLegacyRecoveryKeepsInFlightOffersTogether(t *testing.T) {
	var st orgState
	requiretest.NoError(t, json.Unmarshal([]byte(`{"agents":{"team":{"turn":"active","pending":[
 {"id":"old","parked":true,"scope":"old-scope"},
 {"id":"waiting"},
 {"id":"active","tries":1,"scope":"other"},
 {"id":"later"},
 {"id":"offer","steer":"active","scope":"other"}
 ]}}}`), &st))
	c := st.Agents["team"]
	requiretest.Equal(t, c.Turn, "active")
	requiretest.Equal(t, len(c.Pending), 4)
	for i, id := range []string{"active", "offer", "waiting", "later"} {
		requiretest.Equal(t, c.Pending[i].ID, id)
	}
}

func TestRecentActivityCountsOnlyCompletedMessages(t *testing.T) {
	var c hire
	for i := range 7 {
		c.Turn = "active"
		c.Pending = []job{{ID: c.Turn}, {ID: "joined", Steer: c.Turn}, {ID: "waiting", Steer: c.Turn}}
		res := turnResult{steered: []string{"joined"}}
		if i == 6 {
			res.failed = "model error details"
		}
		if err := c.finish(c.Pending[0], res); err != nil {
			t.Fatal(err)
		}
	}
	if len(c.Recent) != 5 || !c.Recent[0].Failed || c.Recent[1].Failed || c.Recent[0].Messages != 2 || c.Recent[0].At.IsZero() {
		t.Fatalf("recent activity: %+v", c.Recent)
	}
}

func TestTurnScopeMachineAccessBoundaries(t *testing.T) {
	deskTarget := corehost.MachineAccessTarget{
		ID: "m-desk", Name: "desk", Owner: "u_bob", OwnerSince: "2026-01-01T00:00:00Z", CredentialHash: "cred-desk",
	}
	laptopTarget := corehost.MachineAccessTarget{
		ID: "m-laptop", Name: "laptop", Owner: "u_ada", OwnerSince: "2026-01-01T00:00:00Z", CredentialHash: "cred-laptop",
	}
	grant := func(read, start, allFolders, args bool, folders ...string) *machineScope {
		if folders == nil {
			folders = []string{}
		}
		return &machineScope{Read: read, Start: start, HireStartScope: agentapi.HireStartScope{Folders: folders, AllFolders: allFolders, Args: args}}
	}
	policy := func(target corehost.MachineAccessTarget, gen string, g *machineScope) machineAccessPolicy {
		p := machineAccessPolicy{Target: target.ID, Generation: gen, Grant: g}
		if g != nil {
			p.Owner, p.OwnerSince = target.Owner, target.OwnerSince
		}
		return p
	}
	claimed := func(base hire) (hire, job) {
		j := job{ID: "turn-1", Direct: true, Requester: "u_ada", MemberSince: "2026-01-01T00:00:00Z", Tries: 1}
		j.Scope, j.Policy = base.inputScope(j), base.baseInputScope(j)
		j.TurnAccess = base.snapshotMachineAccess()
		// Round-trip through JSON to match storage persistence.
		raw, err := json.Marshal(j)
		requiretest.NoError(t, err)
		var persisted job
		requiretest.NoError(t, json.Unmarshal(raw, &persisted))
		base.Turn = persisted.ID
		base.Pending = []job{persisted}
		return base, persisted
	}

	t.Run("stop own is capped by the turn and revocable", func(t *testing.T) {
		start := grant(false, true, true, false)
		stop := grant(false, true, true, false)
		stop.StopOwn = true
		h, j := claimed(hire{MachineAccess: map[string]machineAccessPolicy{"desk": policy(deskTarget, "start", start)}})
		h.MachineAccess["desk"] = policy(deskTarget, "stop", stop)
		capped := h.turnMachineAccessFor(j.TurnAccess, deskTarget)
		requiretest.That(t, h.turnScopeValid(j) && capped.Start != nil && !capped.Start.StopOwn, "existing turn acquired stop permission")
		h, j = claimed(h)
		h.MachineAccess["desk"] = policy(deskTarget, "start", start)
		requiretest.That(t, !h.turnScopeValid(j), "turn survived stop revocation")
	})

	// 1. Adding a new machine grant alongside an existing legacy machine stays valid, while capping the new machine.
	h, j := claimed(hire{Machines: []string{"legacy-mini"}})
	h.MachineAccess = map[string]machineAccessPolicy{"desk": policy(deskTarget, "g1", grant(true, true, false, false, "/work"))}
	requiretest.That(t, h.inputScope(j) == j.Scope && !h.unchanged(j), "a grant should close the turn to others and keep the log")
	requiretest.That(t, h.turnScopeValid(j), "additive grant should not fence in-flight turn")
	capped := h.turnMachineAccessFor(j.TurnAccess, deskTarget)
	requiretest.That(t, capped.ID != "" && !capped.Read && capped.Start == nil, "in-flight turn must not gain new machine: %+v", capped)
	requiretest.That(t, h.turnMachineAccessFor(j.TurnAccess, corehost.MachineAccessTarget{Name: "legacy-mini"}).ID == "", "existing legacy machine stays unaffected")

	// 2. Widening an existing scoped grant stays valid and caps in-flight tool access to the pre-grant scope.
	h, j = claimed(hire{
		Machines:      []string{},
		MachineAccess: map[string]machineAccessPolicy{"desk": policy(deskTarget, "g1", grant(true, true, false, false, "/work/a"))},
	})
	h.MachineAccess["desk"] = policy(deskTarget, "g2", grant(true, true, false, true, "/work/a", "/work/b"))
	requiretest.That(t, h.turnScopeValid(j), "widening grant should not fence in-flight turn")
	capped = h.turnMachineAccessFor(j.TurnAccess, deskTarget)
	requiretest.That(t, capped.Read && capped.Start != nil && !capped.Start.Args && len(capped.Start.Folders) == 1 && capped.Start.Folders[0] == "/work/a",
		"in-flight turn must remain capped to pre-grant scope: %+v", capped)

	// 3. Re-granting a previously revoked machine stays valid for the in-flight turn while keeping it denied.
	h, j = claimed(hire{
		Machines:      []string{hireapi.All},
		MachineAccess: map[string]machineAccessPolicy{"desk": policy(deskTarget, "rev-1", nil)},
	})
	h.MachineAccess["desk"] = policy(deskTarget, "g-new", grant(true, false, false, false))
	requiretest.That(t, h.turnScopeValid(j), "re-granting previously denied machine should not fence")
	capped = h.turnMachineAccessFor(j.TurnAccess, deskTarget)
	requiretest.That(t, capped.ID == "rev-1" && !capped.Read && capped.Start == nil, "previously denied machine must stay denied mid-turn: %+v", capped)

	// 4. Every narrowing, revocation, legacy-to-scoped replacement, ownership change, or non-machine edit fences immediately.
	cases := []struct {
		name   string
		start  hire
		mutate func(*hire, *job)
	}{
		{
			name:  "revoke scoped grant",
			start: hire{Machines: []string{}, MachineAccess: map[string]machineAccessPolicy{"desk": policy(deskTarget, "g1", grant(true, false, false, false))}},
			mutate: func(c *hire, _ *job) {
				c.MachineAccess["desk"] = policy(deskTarget, "rev", nil)
			},
		},
		{
			name:  "drop read permission",
			start: hire{Machines: []string{}, MachineAccess: map[string]machineAccessPolicy{"desk": policy(deskTarget, "g1", grant(true, true, false, false, "/work"))}},
			mutate: func(c *hire, _ *job) {
				c.MachineAccess["desk"] = policy(deskTarget, "g2", grant(false, true, false, false, "/work"))
			},
		},
		{
			name:  "drop start folder",
			start: hire{Machines: []string{}, MachineAccess: map[string]machineAccessPolicy{"desk": policy(deskTarget, "g1", grant(true, true, false, false, "/work/a", "/work/b"))}},
			mutate: func(c *hire, _ *job) {
				c.MachineAccess["desk"] = policy(deskTarget, "g2", grant(true, true, false, false, "/work/a"))
			},
		},
		{
			name:  "drop args permission",
			start: hire{Machines: []string{}, MachineAccess: map[string]machineAccessPolicy{"desk": policy(deskTarget, "g1", grant(false, true, true, true))}},
			mutate: func(c *hire, _ *job) {
				c.MachineAccess["desk"] = policy(deskTarget, "g2", grant(false, true, true, false))
			},
		},
		{
			name:  "change machine owner epoch",
			start: hire{Machines: []string{}, MachineAccess: map[string]machineAccessPolicy{"desk": policy(deskTarget, "g1", grant(true, false, false, false))}},
			mutate: func(c *hire, _ *job) {
				p := c.MachineAccess["desk"]
				p.OwnerSince = "2026-02-01T00:00:00Z"
				c.MachineAccess["desk"] = p
			},
		},
		{
			name:  "replace legacy named machine with scoped grant",
			start: hire{Machines: []string{"desk"}},
			mutate: func(c *hire, _ *job) {
				c.Machines = []string{}
				c.MachineAccess = map[string]machineAccessPolicy{"desk": policy(deskTarget, "g1", grant(true, true, true, true))}
			},
		},
		{
			name:  "revoke legacy named machine",
			start: hire{Machines: []string{"desk"}},
			mutate: func(c *hire, _ *job) {
				c.Machines = []string{}
				c.MachineAccess = map[string]machineAccessPolicy{"desk": policy(deskTarget, "rev", nil)}
			},
		},
		{
			name:  "override machine under legacy wildcard with scoped grant",
			start: hire{Machines: []string{hireapi.All}},
			mutate: func(c *hire, _ *job) {
				c.MachineAccess = map[string]machineAccessPolicy{"laptop": policy(laptopTarget, "g1", grant(true, true, true, true))}
			},
		},
		{
			name:  "revoke legacy wildcard",
			start: hire{Machines: []string{hireapi.All}},
			mutate: func(c *hire, _ *job) {
				c.Machines = []string{"desk"}
			},
		},
		{
			name:  "non-machine change alongside additive grant",
			start: hire{Machines: []string{}},
			mutate: func(c *hire, _ *job) {
				c.MachineAccess = map[string]machineAccessPolicy{"desk": policy(deskTarget, "g1", grant(true, false, false, false))}
				c.Denied = []string{"start_agent"}
			},
		},
		{
			name:  "legacy job without TurnAccess snapshot",
			start: hire{Machines: []string{}},
			mutate: func(c *hire, j *job) {
				j.TurnAccess = nil
				c.MachineAccess = map[string]machineAccessPolicy{"desk": policy(deskTarget, "g1", grant(true, false, false, false))}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, turn := claimed(tc.start)
			tc.mutate(&c, &turn)
			requiretest.That(t, !c.turnScopeValid(turn), "expected fence for %s", tc.name)
		})
	}
}
