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
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/core/requiretest"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/server/corehost"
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
func (h inboxHeld) Answer(string, string, string, pool.App, corehost.Answer) error {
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
	*websocket.Conn
}

func newInboxWorker(t *testing.T, jobs ...job) *inboxWorker {
	const token = "fake-lease"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	h := &inboxHost{agent: hire{Name: "team", Session: "session", Host: hostOf(token), Pending: jobs}}
	e := &Ext{host: h, Key: "fake-key", API: "http://synthetic.invalid", Default: hireapi.Model{Provider: "custom", Model: "fake"}, TurnTimeout: 300 * time.Millisecond}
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
		w := newInboxWorker(t, job{ID: "primary", Sender: "alpha"}, job{ID: "offer", Sender: "alpha"}, job{ID: "next", Sender: "beta"})
		for i := range 8 {
			w.dial()
			in := w.read("input", "primary")
			requiretest.That(t, !(i > 0 && !slices.Equal(in.Replay, []string{"offer"})), "lost replay: %v", in.Replay)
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
		requiretest.That(t, len(w.agent.Pending) == 0 && w.agent.Turn == "", "receipt did not settle inputs")
	})

	t.Run("reconnect after mid-turn machine grant resumes original scope", func(t *testing.T) {
		w := newInboxWorker(t, job{ID: "primary", Sender: "alpha"}, job{ID: "follow", Sender: "alpha"})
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

		// Reconnecting resumes primary in its original pre-grant scope without parking or expanding its permissions,
		// and requests handoff because follow now belongs to the post-grant scope.
		w.dial()
		resumed := w.read("input", "primary")
		requiretest.Equal(t, resumed.Scope, first.Scope)
		w.read("handoff", "primary")
		w.receipt("primary", 200)

		// The follow-up message was not accepted by primary and now starts its own turn in the new post-grant scope.
		next := w.read("input", "follow")
		requiretest.That(t, next.Scope != first.Scope, "post-grant follow-up reused pre-grant scope")
		w.receipt("follow", 200)
		requiretest.NoError(t, w.wait())
		requiretest.That(t, len(w.agent.Pending) == 0 && w.agent.Turn == "", "turns did not settle cleanly: %+v", w.agent.Pending)
	})

	t.Run("locked receipt parks uncertain scope", func(t *testing.T) {
		w := newInboxWorker(t, job{ID: "primary", Sender: "alpha"}, job{ID: "offer", Sender: "alpha"}, job{ID: "other", Sender: "beta"}, job{ID: "later", Sender: "alpha"})
		w.dial()
		in := w.read("input", "primary")
		w.read("input", "offer")
		w.read("handoff", "primary")
		w.receipt("primary", 423)
		other := w.read("input", "other")
		requiretest.That(t, other.Scope != in.Scope && len(other.Replay) <= 0, "crossed scopes")
		w.receipt("other", 200)
		w.wait()
		p := w.agent.Pending
		requiretest.That(t, len(p) == 3 && p[0].Parked && p[1].Steer == "primary" && p[2].ID == "later" && p[2].Tries == 0, "uncertain scope lost or resumed")
	})

	for _, kind := range []string{"member", "app"} {
		t.Run("revocation/"+kind, func(t *testing.T) {
			j := job{ID: "private", Requester: "member", MemberSince: "epoch"}
			if kind == "app" {
				j = job{ID: "private", OrgKey: "key", MemberSince: "epoch", App: &pool.App{Thread: "private", Message: "m"}}
			}
			w := newInboxWorker(t, j, job{ID: "next", Sender: "other"})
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
			w.wait()
			if ready := w.agent.runnable(); len(ready) != 1 || ready[0].ID != "next" || !w.agent.Pending[0].Parked {
				t.Fatal("revocation did not fence private journal")
			}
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
			requiretest.Equal(t, calls, 1)
			if status == http.StatusOK {
				requiretest.That(t, ok && len(h.agent.Pending) == 1 && h.agent.Pending[0].ID == "beta" && h.agent.Unsettled == "" && h.agent.Turn == "", "not reconciled: %+v", h.agent)
				h.agent.Unsettled, h.agent.UnsettledScope = j.ID, j.Scope
				beta, _ := r.claim()
				prevScope := beta.turnJob().Scope
				h.agent.Model = hireapi.Model{Provider: "custom", Model: "changed"}
				requiretest.That(t, r.reconcileSender(t.Context(), beta, *beta.turnJob(), token) && h.agent.Unsettled == "", "orphan not cleared")
				fresh, err := r.claim()
				requiretest.That(t, err == nil && fresh.turnJob().Tries == 1 && fresh.turnJob().Scope != prevScope, "orphan recovery must keep try 1 and rebind policy")
			} else if ok || len(h.agent.Pending) != 2 || h.agent.Unsettled != "alpha" || h.agent.Turn != "alpha" {
				t.Fatalf("denied probe released payer: %+v", h.agent)
			}
		})
	}
}

func TestSteerHandoffAndParkedScope(t *testing.T) {
	app := &pool.App{Thread: "c1"}
	for _, tc := range [][2]job{
		{{ID: "a", App: app}, {ID: "b", App: app}}, {{ID: "a", Grant: &senderGrant{}}, {ID: "b", Steer: "a"}},
		{{ID: "a"}, {ID: "b", Grant: &senderGrant{}, Steer: "a"}}, {{ID: "a", MemberSince: "now"}, {ID: "b", MemberSince: "then", Steer: "a"}},
		{{ID: "a", MemberSince: "now"}, {ID: "b"}}, {{ID: "a"}, {ID: "b"}},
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

	active := job{ID: "active", Sender: "same"}
	active.Scope = (&hire{}).inputScope(active)
	wait := job{ID: "waiting", Sender: "same", Tries: 1}
	if st := (hire{Pending: []job{active, wait, {ID: "other", Sender: "different"}}}); handoffNeeded(st, active, nil) || !handoffNeeded(st, active, []string{wait.ID}) {
		t.Fatal("handoffNeeded queue-head rule failed")
	}
	appJob := job{ID: "app", App: app}
	appJob.Scope = (&hire{}).inputScope(appJob)
	wait.App = app
	requiretest.That(t, !handoffNeeded(hire{Pending: []job{appJob, wait}}, appJob, nil), "same app conversation triggered handoff")
	for _, invalid := range [][]string{{"a", "a"}, {"b", "a"}, {"unknown"}} {
		requiretest.That(t, !validReceipt([]string{"a"}, []string{"a", "b"}, invalid), "accepted invalid receipt %v", invalid)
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
	requiretest.Equal(t, len(p.runnable()), 0)
	p.Denied = []string{"send_to_agents"}
	requiretest.NoError(t, p.archiveParked(first.ID))
	p.Denied = nil
	gen2 := p.inputScope(job{ID: "next", Sender: "alpha"})
	requiretest.That(t, gen2 != first.Scope && p.inputScope(job{ID: "other", Sender: "beta"}) == otherScope, "archive reopened parked scope or rotated other sender")
	p.Pending = []job{{ID: "next", Sender: "alpha", Scope: gen2, Parked: true}}
	requiretest.NoError(t, p.archiveParked("next"))
	if gen3 := p.inputScope(job{ID: "third", Sender: "alpha"}); gen3 == first.Scope || gen3 == gen2 {
		t.Fatal("second archive reopened retired generation")
	}
	leg := hire{Pending: []job{{ID: "leg", Tries: 2, Parked: true}, {ID: "off", Steer: "leg"}, {ID: "new", Sender: "alpha"}}, Unsettled: "leg"}
	if len(leg.runnable()) != 0 || leg.archiveParked("leg") != nil || leg.Unsettled != "" || len(leg.Archived) != 2 || len(leg.runnable()) != 1 || leg.ScopeGeneration[""] != "" {
		t.Fatalf("legacy parked archive failed: %+v", leg)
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
		return &machineScope{Read: read, Start: start, HireStartScope: pool.HireStartScope{Folders: folders, AllFolders: allFolders, Args: args}}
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
		j.Scope = base.inputScope(j)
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
	requiretest.That(t, h.inputScope(j) != j.Scope, "grant should advance live scope")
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
			name:  "archive rotation on scope",
			start: hire{Machines: []string{}},
			mutate: func(c *hire, j *job) {
				c.ScopeGeneration = map[string]string{j.Scope: "archived-1"}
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

func TestParkedSummaryDistinguishesActiveAndSupersededScopes(t *testing.T) {
	t1 := time.Date(2026, 12, 29, 5, 7, 38, 0, time.UTC)
	t2 := t1.Add(time.Minute)

	h := hire{scopePolicy: "p1", Machines: []string{"mini"}}
	first := job{ID: "p1", Sender: "slack/C1", At: t1, Parked: true}
	first.Scope = h.inputScope(first)
	follow := job{ID: "f1", Sender: "slack/C1", At: t2}
	h.Pending = []job{first, follow}

	// Active scope: parked input blocks follow-up in the same scope.
	active := h.parkedSummary()
	requiretest.That(t, active != nil && active.Inputs == 1 && active.Held == 1 && active.ActiveScope && active.OldestAt.Equal(t1),
		"active parked summary: %+v", active)

	// After a machine grant change, the parked input belongs to an earlier superseded scope;
	// current conversations (including new messages in slack/C1) are not held.
	h.MachineAccess = map[string]machineAccessPolicy{
		"laptop": {Target: "m1", Generation: "g1", Grant: &machineScope{Read: true}},
	}
	superseded := h.parkedSummary()
	requiretest.That(t, superseded != nil && superseded.Inputs == 1 && superseded.Held == 0 && !superseded.ActiveScope && superseded.OldestAt.Equal(t1),
		"superseded parked summary: %+v", superseded)

	// A legacy unscoped parked job always marks ActiveScope because runnable() halts the queue.
	unscoped := (hire{Pending: []job{{ID: "legacy", At: t1, Parked: true}, {ID: "next", At: t2}}}).parkedSummary()
	requiretest.That(t, unscoped != nil && unscoped.Inputs == 1 && unscoped.Held == 1 && unscoped.ActiveScope,
		"unscoped parked summary: %+v", unscoped)
}

func TestDelegationCallbackSurvivesAdditiveMachineGrantButDetachesOnRevocation(t *testing.T) {
	const (
		child  = "mini/cc-child"
		source = "machine/mini/2026-01-01T00:00:00Z"
	)
	deskTarget := corehost.MachineAccessTarget{
		ID: "m-desk", Name: "desk", Owner: "u_bob", OwnerSince: "2026-01-01T00:00:00Z",
	}

	e := &Ext{}
	h := hire{Name: "team", Session: "session", Machines: []string{"mini"}}
	e.bindPolicy(orgState{}, &h)
	parent := job{ID: "parent-1", Direct: true, Address: "console", Requester: "u_ada", MemberSince: "2026-01-01T00:00:00Z"}
	parent.Scope = h.inputScope(parent)
	parent.TurnAccess = h.snapshotMachineAccess()
	h.delegate(parent, child, source)

	// 1. Additive machine grant before child reports: resume binds callback into the live direct scope.
	h.MachineAccess = map[string]machineAccessPolicy{
		"desk": {Target: deskTarget.ID, Generation: "g1", Owner: deskTarget.Owner, OwnerSince: deskTarget.OwnerSince, Grant: &machineScope{Read: true}},
	}
	report := job{ID: "rep-1", Sender: source, Requester: "u_ada", MemberSince: "2026-01-01T00:00:00Z", ReplyAgent: child}
	h.resume(&report, child)
	liveScope := h.inputScope(job{Direct: true, Requester: "u_ada", MemberSince: "2026-01-01T00:00:00Z"})
	requiretest.That(t, report.Direct && report.Callback == child && report.Address == "console" && report.CallbackScope == liveScope,
		"child callback detached after additive grant: %+v", report)

	// 2. A second additive machine grant while the report is already queued and bound: claim re-binds to the newest scope.
	h.MachineAccess["desk"] = machineAccessPolicy{
		Target: deskTarget.ID, Generation: "g2", Owner: deskTarget.Owner, OwnerSince: deskTarget.OwnerSince,
		Grant: &machineScope{Read: true, Start: true, HireStartScope: pool.HireStartScope{AllFolders: true}},
	}
	h.Pending = []job{report}
	host := &inboxHost{agent: h}
	const token = "fake-lease"
	host.agent.Host = hostOf(token)
	e.host = host
	r := &runner{e: e, org: "test", name: "team", session: "session", token: token}
	claimed, err := r.claim()
	requiretest.NoError(t, err)
	got := claimed.turnJob()
	newestScope := claimed.inputScope(job{Direct: true, Requester: "u_ada", MemberSince: "2026-01-01T00:00:00Z"})
	requiretest.That(t, got != nil && got.Direct && got.Callback == child && got.CallbackScope == newestScope && got.Scope == newestScope,
		"queued callback detached on second additive grant: %+v", got)

	// 3. Revoking the pre-grant legacy machine detaches the callback on resume and claim.
	host.agent.Machines = []string{}
	host.agent.MachineAccess["mini"] = machineAccessPolicy{Target: "m-mini", Generation: "rev-mini"}
	revokedReport := job{ID: "rep-2", Sender: source, Requester: "u_ada", MemberSince: "2026-01-01T00:00:00Z", ReplyAgent: child}
	host.agent.resume(&revokedReport, child)
	requiretest.That(t, !revokedReport.Direct && revokedReport.Callback == "", "callback stayed bound after revocation: %+v", revokedReport)

	// 4. Archiving the originating scope detaches the callback even when machine access only expanded.
	h.ScopeGeneration = map[string]string{parent.Scope: "archived-1"}
	archivedReport := job{ID: "rep-3", Sender: source, Requester: "u_ada", MemberSince: "2026-01-01T00:00:00Z", ReplyAgent: child}
	h.resume(&archivedReport, child)
	requiretest.That(t, !archivedReport.Direct && archivedReport.Callback == "", "callback stayed bound across archive rotation: %+v", archivedReport)
}
