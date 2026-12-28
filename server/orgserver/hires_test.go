package orgserver

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/client/local"
	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/core/requiretest"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/server/hires"
	"contextdrop.dev/context-drop/server/orgserver/workertest"
)

const workerSecret = workertest.WorkerSecret
const meteredSeconds = workertest.MeteredSeconds

type workerTurn = workertest.WorkerTurn
type workerModel = workertest.WorkerModel
type entry = workertest.Entry
type fakeWorker struct {
	*workertest.FakeWorker
	subs *fakeSubs
}

func newFakeWorker(t *testing.T) *fakeWorker {
	w := &fakeWorker{FakeWorker: workertest.NewFakeWorker(t, "message_ext", "read_ext")}
	w.Subscriptions = func(action, provider, state string, credentials json.RawMessage) (int, any) {
		return w.subs.serve(action, provider, state, credentials)
	}
	return w
}

// staffed is an org whose server can run hires, with one laptop agent.
type staffed struct {
	*org
	laptop *fakeMachine
	c      pool.Client
}

// newAgents is a hire extension whose worker is the stand-in.
func newAgents(t *testing.T, _ string) *hires.Ext {
	w := newFakeWorker(t)
	fakeWorkers.Store(w.URL, w)
	// Every hire has a computer, so the server here has an E2B account for them, as a hosted one does.
	return &hires.Ext{Every: 20 * time.Millisecond, Retry: 20 * time.Millisecond, Worker: w.URL, WorkerToken: workerSecret, E2BKey: "e2b-server-key"}
}

// fakeWorkers are the stand-ins newAgents made, by address.
var fakeWorkers sync.Map

func fakeWorkerOf(t *testing.T, ext *hires.Ext) *fakeWorker {
	w, ok := fakeWorkers.Load(ext.Worker)
	requiretest.That(t, ok, "no stand-in worker at %s", ext.Worker)
	return w.(*fakeWorker)
}

func staffedOrg(t *testing.T, exts ...*hires.Ext) *staffed {
	t.Helper()
	ch := newAgents(t, t.TempDir())
	if len(exts) > 0 {
		ch = exts[0]
	}
	o := newOrg(t, ch)
	laptop := &fakeMachine{name: "laptop", agents: []pool.Agent{agent("laptop", "cc-00000001", "/work/app", "main", "", "2026-11-17T10:00:00Z")}}
	c := o.join(laptop)
	waitFor(t, "the laptop's agents", func() bool { return len(o.server.agents("acme")) == 1 })
	return &staffed{org: o, laptop: laptop, c: c}
}

// create makes a hire from c, with a key of the org's own unless the settings name one, and
// waits until it is listed.
func (o *staffed) create(t *testing.T, c pool.Client, in hireapi.Settings) string {
	t.Helper()
	if in.Machines == nil {
		in.Machines = []string{hireapi.All}
	}
	if in.People == "" {
		in.People = hireapi.PeopleOrg
	}
	if in.Key == "" {
		in.Key = "sk-ant-right"
	}
	var st hireapi.Status
	must(t, c, "agents/create", in, &st)
	if machine, _, ok := pool.SplitID(st.Agent); !ok || machine != hireapi.Machine(in.Name) {
		t.Fatalf("made, the status is %+v", st)
	}
	waitFor(t, "the hire among the org's agents", func() bool {
		return slices.ContainsFunc(o.server.agents("acme"), func(a pool.Agent) bool { return a.ID == st.Agent && a.Status != pool.StatusOffline })
	})
	return st.Agent
}

// ops makes the org's hire, ops, from the laptop.
func (o *staffed) ops(t *testing.T) string { return o.create(t, o.c, hireapi.Settings{Name: "ops"}) }

func TestAnAgentAndTheHireMessageEachOther(t *testing.T) {
	o := staffedOrg(t)
	front := o.ops(t)
	_, err := o.c.Send(context.Background(), pool.SendRequest{Target: pool.Selector{ID: front}, Text: "the deploy is done", Agent: "cc-00000001"})
	requiretest.NoError(t, err)
	waitFor(t, "the hire's answer to the agent", func() bool { return o.laptop.sentCount() == 1 })
	o.laptop.mu.Lock()
	defer o.laptop.mu.Unlock()
	// It answers as itself, so the agent's reply finds it again.
	if got := o.laptop.sent[0]; got.ID != "cc-00000001" || got.Text != "you said: the deploy is done" || got.ReplyTo != front {
		t.Fatalf("the agent got %+v, want the hire's answer, from %s", got, front)
	}
}

// people gives the laptop to Ada and a desk to Bob, and returns the desk's client.
func (o *staffed) people(t *testing.T) (desk *fakeMachine, c pool.Client) {
	t.Helper()
	desk = &fakeMachine{name: "desk", agents: []pool.Agent{agent("desk", "cc-00000002", "/work/site", "main", "", "2026-11-17T10:00:00Z")}}
	c = o.join(desk)
	db := o.server.store.db
	for _, p := range []struct{ id, name, machine string }{{"u_ada", "Ada", "laptop"}, {"u_bob", "Bob", "desk"}} {
		if _, err := db.Exec(`INSERT INTO users (id, email, name, created_at) VALUES (?, ?, ?, ?)`, p.id, p.id+"@example.com", p.name, now()); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO org_members (org, user_id, role, added_at) VALUES ('acme', ?, 'member', ?)`, p.id, now()); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO machine_owners (org, machine, user_id) VALUES ('acme', ?, ?)`, p.machine, p.id); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "the desk's agents", func() bool { return len(o.server.agents("acme")) == 2 })
	return desk, c
}

func TestOnlyCreatorCanChangeCreatorControlledHire(t *testing.T) {
	o := staffedOrg(t)
	_, desk := o.people(t)
	o.create(t, o.c, hireapi.Settings{Name: "ada", People: hireapi.PeopleOwner})
	ctx := context.Background()
	requiretest.Equal(t, code(desk.Post(ctx, "agents/edit", hireapi.Settings{Name: "ada", People: "org"}, nil)), "forbidden")
	requiretest.Equal(t, code(desk.Post(ctx, "agents/remove", map[string]string{"name": "ada"}, nil)), "forbidden")
	nobody := o.join(&fakeMachine{name: "kiosk"})
	for _, people := range []string{hireapi.PeopleOwner, "me", "mine"} {
		requiretest.Equal(t, code(nobody.Post(ctx, "agents/create", hireapi.Settings{Name: "kiosk", People: people, Key: "sk-ant-right"}, nil)), "forbidden")
	}
}

// On a server with no E2B account, a hire is made only with a key for its computer, and the
// refusal has a code of its own so the CLI asks for one.
func TestAHireIsNotMadeWithoutAComputer(t *testing.T) {
	ext := newAgents(t, t.TempDir())
	ext.E2BKey = ""
	o := staffedOrg(t, ext)
	// A key E2B will not take is refused here, not when the agent first runs a command.
	for key, why := range map[string]string{"": "", "e2b-wrong": "Invalid API key"} {
		err := o.c.Post(context.Background(), "agents/create", hireapi.Settings{Name: "ops", Key: "sk-ant-right", E2BKey: key}, nil)
		requiretest.That(t, code(err) == "e2b_required" && strings.Contains(err.Error(), why), "made with E2B key %q: %v, want e2b_required and E2B's reason", key, err)
	}
	var st hireapi.Status
	must(t, o.c, "agents/create", hireapi.Settings{Name: "ops", Key: "sk-ant-right", E2BKey: "e2b-org-key"}, &st)
	requiretest.That(t, st.Sandbox && st.OwnE2B, "with the org's own E2B key: %+v", st)
}

func TestAHiresComputerIsInTheAccountItWasGivenAndThrownAwayWithIt(t *testing.T) {
	ext := newAgents(t, t.TempDir())
	worker := fakeWorkerOf(t, ext)
	o := staffedOrg(t, ext)
	front := o.ops(t)
	ran := func(what, key string) {
		t.Helper()
		tell(t, o.c, front, "run: "+what)
		said(t, o.c, front, "tool bash: ran "+what+" in "+key)
	}
	// The worker finds its computer by its name and session: one made again under the name finds none of its.
	_, session, _ := pool.SplitID(front)
	killed := func(keys ...string) {
		t.Helper()
		var want []string
		for _, key := range keys {
			want = append(want, "ops/"+session+" in "+key)
		}
		worker.Mu.Lock()
		defer worker.Mu.Unlock()
		requiretest.Slice(t, worker.Killed, want)
	}
	// Made with none of the org's own, it is in the server's account.
	ran("echo one", "e2b-server-key")
	// Moved to the org's own account, the one in the server's is thrown away.
	must(t, o.c, "agents/edit", hireapi.Settings{Name: "ops", E2BKey: "e2b-org-key"}, nil)
	killed("e2b-server-key")
	ran("echo two", "e2b-org-key")
	// It goes with the hire when it is removed.
	must(t, o.c, "agents/remove", map[string]string{"name": "ops"}, nil)
	killed("e2b-server-key", "e2b-org-key")
	// It is not listed afterwards, not even as an offline agent.
	waitFor(t, "the removed hire to leave the org's agent list", func() bool {
		list, err := o.server.store.Agents("acme")
		return err == nil && !slices.ContainsFunc(list, func(a pool.Agent) bool { return a.ID == front })
	})
}

func TestMakingAHireTriesTheModelAndKeepsTheKeySealed(t *testing.T) {
	o := staffedOrg(t)
	ctx := context.Background()
	err := o.c.Post(ctx, "agents/create", hireapi.Settings{Name: "ops", Key: "sk-ant-wrong"}, nil)
	requiretest.That(t, err != nil && strings.Contains(err.Error(), "invalid x-api-key"), "a key its provider refuses made a hire, or did not say why: %v", err)
	var l hireapi.List
	must(t, o.c, "agents/list", struct{}{}, &l)
	requiretest.Equal(t, len(l.Agents), 0)
	// With no key, and none of the server's, the org is asked for one.
	requiretest.Equal(t, code(o.c.Post(ctx, "agents/create", hireapi.Settings{Name: "ops"}, nil)), "key_required")
	o.ops(t)
	var saved string
	requiretest.NoError(t, o.server.store.db.QueryRow(`SELECT data FROM extension_state WHERE name = 'agents' AND org = 'acme'`).Scan(&saved))
	requiretest.That(t, !strings.Contains(saved, "sk-ant-right"), "the org's model key is stored in the clear")
}

// A Dari key makes an agent that thinks with a Dari router: the account's default one, or the one whose
// endpoint is given. The router picks the model, so another model is refused.
func TestAHireThinksWithADariRouter(t *testing.T) {
	o := staffedOrg(t)
	var st hireapi.Status
	must(t, o.c, "agents/create", hireapi.Settings{Name: "ops", Key: "dari_right"}, &st)
	requiretest.Equal(t, st.Model, (hireapi.Model{Provider: "dari", Model: "dari/routing"}))
	const router = "https://routing.dari.dev/rtr_abc/v1"
	must(t, o.c, "agents/edit", hireapi.Settings{Name: "ops", Model: hireapi.Model{BaseURL: router}, Key: "dari_right"}, &st)
	requiretest.Equal(t, st.Model, (hireapi.Model{Provider: "dari", Model: "dari/routing", BaseURL: router}))
	err := o.c.Post(context.Background(), "agents/edit", hireapi.Settings{Name: "ops", Model: hireapi.Model{Provider: "dari", Model: "gpt-6.2-sol"}, Key: "dari_right"}, nil)
	requiretest.That(t, err != nil && strings.Contains(err.Error(), "picks the model itself"), "a Dari router asked for one model: %v, want it refused", err)
}

// staff makes a hire on a plain org, from c, and returns its agent ID.
func staff(t *testing.T, c pool.Client) string {
	t.Helper()
	var st hireapi.Status
	must(t, c, "agents/create", hireapi.Settings{Name: "ops", Key: "sk-ant-right"}, &st)
	return st.Agent
}

// hostsOps reports whether o's server is the one that runs the org's hire, ops.
func hostsOps(o *org) bool {
	server, found, err := o.server.store.Where("acme", hireapi.Machine("ops"))
	return err == nil && found && server == o.server.ID
}

// A deploy starts servers on new code beside the ones it replaces, which live on while their connections
// are open: an hour, where machines hold theirs that long. A hire left on one of those runs the
// old code all that time (its messages on Slack kept 📨 and never got 👀, which only the new code gave
// them). So the new build's server takes it over: between its messages and not in the middle of one,
// which the old server finishes and which is answered once. A server of the same build leaves it alone.
func TestANewBuildsServerTakesAHireOverBetweenItsMessages(t *testing.T) {
	store := testStore(t)
	one, slow := steeringAgents(t)
	old := builtOn(t, store, "rev-1", one)
	c := old.join(&fakeMachine{name: "laptop"})
	agent := staff(t, c)
	staysOn := func(o *org, when string) {
		t.Helper()
		time.Sleep(300 * time.Millisecond)
		requiretest.That(t, hostsOps(o), "the agent moved %s", when)
	}
	waitFor(t, "the first server to run the hire", func() bool { return hostsOps(old) })
	builtOn(t, store, "rev-1", newAgents(t, ""))
	staysOn(old, "to another server of the same build, which is no deploy")
	stalledOn(t, slow, func() { tell(t, c, agent, "stall once") })
	next := builtOn(t, store, "rev-2", newAgents(t, ""))
	staysOn(old, "in the middle of a message")
	close(slow.Resume)
	waitFor(t, "the new build's server to run the hire", func() bool { return hostsOps(next) })
	// The message in hand when the deploy came was finished, once, and is in the conversation there.
	c.Server = next.srv.URL
	waitFor(t, "the moved agent's conversation to hold the message once", func() bool { return handledOnce(c, agent, "stall once") && waiting(c) == 0 })
	// The old build starts another server of its own, as when it replaces one: later than the new
	// build's, and still the build that was deployed before it. The agent stays on the new code.
	builtOn(t, store, "rev-1", newAgents(t, ""))
	staysOn(next, "back to a server of the old build that started later")
	tell(t, c, agent, "after the deploy")
	waitFor(t, "the new build's server to answer the next message", func() bool { return handledOnce(c, agent, "after the deploy") && waiting(c) == 0 })
	requiretest.That(t, hostsOps(next), "the agent left the new build's server")
}

// A hire's own calls (its log and its tools) carry a credential that any server sharing the database
// knows, since the worker reaches whichever server the load balancer gives it.
func TestAHostedMachinesCredentialIsKnownToEveryServerAndEndsWithItsHosting(t *testing.T) {
	store := testStore(t)
	a, b := newOrgOn(t, store), newOrgOn(t, store)
	ctx, stop := context.WithCancel(context.Background())
	name := hireapi.Machine("ops")
	h, err := a.server.hostMachine(ctx, "acme", name, &fakeMachine{name: name})
	requiretest.NoError(t, err)
	list := func(o *org) error {
		_, err := asHire(o, workerTurn{Token: h.Credential}).List(context.Background(), pool.Selector{All: true})
		return err
	}
	for _, o := range []*org{a, b} {
		requiretest.NoError(t, list(o))
	}
	stop()
	waitFor(t, "the credential to stop working on both servers", func() bool { return list(a) != nil && list(b) != nil })
}

func TestNoComputerJoinsUnderAHiresName(t *testing.T) {
	o := newOrg(t)
	_, err := pool.Join(context.Background(), nil, o.srv.URL, o.token, hireapi.Machine("ops"))
	if err == nil || !strings.Contains(err.Error(), "kept for the org's hires") {
		t.Fatalf("joining as %s: %v, want it refused as a hire's name", hireapi.Machine("ops"), err)
	}
}

// On a tailnet a machine's credential works only from its own device. A hire's machine is the
// server's own and has no device, and its host calls the server over loopback, where the tailnet
// vouches for nobody.
func TestOnATailnetTheHostedMachineReachesItsServerWithNoDevice(t *testing.T) {
	f := newTailnet(t)
	ada := f.start(adaLaptop, "acme", "ada-laptop")
	requiretest.Equal(t, f.lists(nil, ada), http.StatusUnauthorized)
	name := hireapi.Machine("ops")
	h, err := f.server.hostMachine(t.Context(), "acme", name, &fakeMachine{name: name})
	requiretest.NoError(t, err)
	requiretest.Equal(t, f.lists(nil, pool.JoinResponse{Org: "acme", Machine: name, Credential: h.Credential}), http.StatusOK)
}

// Behind a load balancer, two servers share one database, and a hire runs on one of them.
func TestTwoServersRunOneHireAndTheOtherTakesItOver(t *testing.T) {
	server := postgresServers(t)
	a, b := server(newAgents(t, "")), server(newAgents(t, ""))
	c := a.join(&fakeMachine{name: "laptop"})
	agent := staff(t, c)
	finished := func(via *org, text string) {
		t.Helper()
		waitFor(t, "the hire to finish "+text, func() bool { return handledOnce(on(c, via), agent, text) && waiting(on(c, via)) == 0 })
	}
	waitFor(t, "one server to run the hire", func() bool { return hostsOps(a) != hostsOps(b) })
	// A message through either server reaches it where it runs.
	for _, via := range []*org{a, b} {
		tell(t, on(c, via), agent, "through "+via.srv.URL)
		finished(via, "through "+via.srv.URL)
	}
	if hostsOps(a) == hostsOps(b) {
		t.Fatalf("server a runs it: %v, server b runs it: %v; want exactly one", hostsOps(a), hostsOps(b))
	}
	// The server that ran it stops; the other takes it over, conversation and all.
	running, left := a, b
	if hostsOps(b) {
		running, left = b, a
	}
	running.stop()
	waitFor(t, "the other server to take the hire", func() bool {
		_, err := on(c, left).Send(context.Background(), pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "after the move"})
		return err == nil
	})
	finished(left, "after the move")
	finished(left, "through "+a.srv.URL)
}

// A message waits out a worker that is down and is answered once, and one its model fails in the middle of is let
// go, with a tool call's result in the conversation, so the hire answers the next.
func TestAHireAnswersAfterItsWorkerWasDownAndAfterItsModelFailed(t *testing.T) {
	ext := newAgents(t, "")
	o := newOrg(t, ext)
	c := o.join(&fakeMachine{name: "laptop"})
	agent := staff(t, c)
	fakeWorkerOf(t, ext).Down.Store(3)
	tell(t, c, agent, "hold on")
	waitFor(t, "the message to be answered once the worker is back", func() bool { return handledOnce(c, agent, "hold on") && waiting(c) == 0 })
	tell(t, c, agent, "run: make: break")
	waitFor(t, "the failed message to be let go", func() bool { return waiting(c) == 0 })
	entries := fixtureEntries(t, o, "acme", agent)
	if last := entries[len(entries)-1]; last.Role != "tool" {
		t.Fatalf("the model did not fail after its tool call: %+v", last)
	}
	tell(t, c, agent, "after")
	waitFor(t, "the answer after the failure", func() bool { return handledOnce(c, agent, "after") })
}

func TestAServerWithNoWorkerRunsNoHiresAndSaysWhy(t *testing.T) {
	o := newOrg(t, &hires.Ext{Every: 20 * time.Millisecond})
	c := o.join(&fakeMachine{name: "laptop"})
	err := c.Post(context.Background(), "agents/create", hireapi.Settings{Name: "ops", Key: "sk-ant-right"}, nil)
	if code(err) != "no_worker" || !strings.Contains(err.Error(), "CONTEXT_DROP_AGENTS_WORKER") {
		t.Fatalf("making a hire with no worker: %v, want no_worker, naming the setting", err)
	}
}

// A folder whose origin git cannot tell is shown by its path alone, not as one with no origin.
// client/local tests git being slow, and the origins it can tell.
func TestUnknownGitOriginsKeepTheGrantedPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell stub")
	}
	dir := t.TempDir()
	requiretest.NoError(t, os.Mkdir(filepath.Join(dir, ".git"), 0755))
	shared := local.Shared{AllowStart: []string{pool.StartOrg}, Folders: func() []string { return []string{dir} }}
	for name, git := range map[string]string{
		"missing git":             "",
		"git error":               "echo 'error: corrupt config' >&2; exit 2",
		"unrecognized origin URL": "echo 'file:///local/repo'",
	} {
		t.Run(name, func(t *testing.T) {
			bin := t.TempDir()
			t.Setenv("PATH", bin)
			if git != "" {
				requiretest.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n"+git+"\n"), 0755))
			}
			place, err := shared.StartsIn(t.Context(), pool.LocalStartsIn{Origin: &pool.Origin{Machine: "agent-ops"}, Details: true})
			requiretest.That(t, err == nil && slices.Equal(place.Folders, []string{dir}) && len(place.FolderDetails) == 1, "starts_in = %+v, %v", place, err)
			requiretest.Equal(t, startFolderText(dir, map[string]pool.FolderInfo{dir: place.FolderDetails[0]}), dir)
		})
	}
}

type startPlacesMachine struct {
	local.Shared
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

func TestAHireListsOnlyItsMachinesAndSharedLiveMainAgents(t *testing.T) {
	o := staffedOrg(t)
	o.people(t) // Ada owns laptop, Bob owns desk.
	ctx := context.Background()
	online := map[string]bool{}
	join := func(name string, m *startPlacesMachine, agents ...pool.Agent) (*startPlacesMachine, context.CancelFunc) {
		t.Helper()
		m.Machine, m.Local = name, &fakeMachine{name: name, agents: agents}
		membership, err := pool.Join(ctx, nil, o.srv.URL, o.token, name)
		requiretest.NoError(t, err)
		ctx, cancel := context.WithCancel(ctx)
		o.cancel = append(o.cancel, cancel)
		go local.Daemon{Membership: membership, Local: m, AllowStart: m.AllowStart, ScanEvery: 20 * time.Millisecond}.Run(ctx)
		online[name] = true
		return m, cancel
	}
	lets := []string{pool.StartOrg}
	mini, _ := join("mini", &startPlacesMachine{
		Shared: local.Shared{Folders: func() []string { return []string{"/shared"} }, Accept: pool.AcceptNone, AllowStart: lets},
		place: pool.StartPlace{Folders: []string{"/shared/repo", "/scratch", "/old", "/"}, FolderDetails: []pool.FolderInfo{
			{Path: "/shared/repo", Exists: true, Repo: "org/repo"}, {Path: "/scratch", Exists: true, NoOrigin: true}, {Path: "/old"},
			{Path: "/", Exists: true}, {Path: "/not-granted", Exists: true, Repo: "private/hidden"},
		}}},
		pool.Agent{ID: "mini/cc-00000001", Role: pool.RoleMain, Status: "idle", Cwd: "/shared/repo"},
		pool.Agent{ID: "mini/cc-00000002", Role: pool.RoleSubagent, Status: "working", Cwd: "/shared/repo"},
		pool.Agent{ID: "mini/cc-00000003", Role: pool.RoleMain, Status: "working", Cwd: "/private"},
		pool.Agent{ID: "mini/cc-00000004", Role: pool.RoleMain, Status: pool.StatusOffline, Cwd: "/shared/repo"})
	all := local.Shared{All: true, AllowStart: lets}
	join("legacy", &startPlacesMachine{Shared: all, place: pool.StartPlace{Folders: []string{"/old-build"}}})
	join("empty", &startPlacesMachine{Shared: all, place: pool.StartPlace{Folders: []string{}}})
	join("unknown", &startPlacesMachine{Shared: all, err: pool.Errorf("unsupported", "old daemon")})
	join("refused", &startPlacesMachine{Shared: all, err: pool.Errorf("forbidden", "start grant was revoked")})
	hidden, _ := join("hidden", &startPlacesMachine{Shared: all})
	denied, _ := join("no-start", &startPlacesMachine{Shared: local.Shared{All: true}})
	gone, offline := join("gone", &startPlacesMachine{Shared: all}, pool.Agent{ID: "gone/cc-00000001", Role: pool.RoleMain, Status: "idle"})
	waitFor(t, "the reported agents", func() bool {
		list := o.server.agents("acme")
		return slices.ContainsFunc(list, func(a pool.Agent) bool { return a.ID == "mini/cc-00000002" }) &&
			slices.ContainsFunc(list, func(a pool.Agent) bool { return a.ID == "gone/cc-00000001" && a.Status != pool.StatusOffline })
	})
	offline()
	online["gone"] = false
	waitFor(t, "the machines to connect or go offline", func() bool {
		list, _ := o.server.store.Machines("acme")
		settled := 0
		for _, m := range list {
			if want, joined := online[m.Name]; joined && m.Online == want {
				settled++
			}
		}
		return settled == len(online)
	})
	ops := o.create(t, o.c, hireapi.Settings{Name: "ops", Machines: []string{"mini", "legacy", "gone", "no-start", "unknown", "empty", "refused"},
		Deny: []string{"list_agents"}})
	tell(t, o.c, ops, "call list_machines {}")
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
	requiretest.Equal(t, toolSaid(t, o, ops, "list_machines", 1), want)
	requiretest.That(t, hidden.asks.Load() == 0 && denied.asks.Load() == 0 && gone.asks.Load() == 0 && mini.asks.Load() == 1 && mini.details.Load() == 1, "unexpected starts_in calls")
	must(t, o.c, "agents/edit", hireapi.Settings{Name: "ops", Machines: []string{"mini"}, Deny: []string{"start_agent"}}, nil)
	tell(t, o.c, ops, "call list_machines {}")
	if got := toolSaid(t, o, ops, "list_machines", 2); got != "tool list_machines: mini: online, does not let you start agents, 1 active agent" || mini.asks.Load() != 1 {
		t.Fatalf("without start_agent, list_machines = %q and mini was asked %d times", got, mini.asks.Load())
	}
	must(t, o.c, "agents/edit", hireapi.Settings{Name: "ops", Deny: []string{"list_machines"}}, nil)
	tell(t, o.c, ops, "force call list_machines {}")
	said(t, o.c, ops, "tool list_machines: refused: you were not given list_machines")

	caller := Caller{"acme", sdk.ToolCaller{ReplyTo: ops, UserID: "u_ada", Mine: true}}
	if got, err := o.server.CallTool(ctx, caller, "list_machines", nil); err != nil || got != "laptop: owned by Ada, who you are working for now, online, does not let you start agents, 1 active agent" {
		t.Fatalf("only Ada's machines: %q, %v", got, err)
	}
	console := o.server.AgentMachines(ctx, caller, true)
	if mini.asks.Load() != 2 || mini.details.Load() != 1 {
		t.Fatalf("list_machines and Console requested details %d times across %d calls", mini.details.Load(), mini.asks.Load())
	}
	for _, machine := range console {
		requiretest.That(t, !(machine.Name == "mini" && (!slices.Equal(machine.Folders, mini.place.Folders) || machine.FolderDetails != nil)), "Console start place = %+v", machine)
	}
	caller.Machines = []string{}
	if got, err := o.server.CallTool(ctx, caller, "list_machines", nil); err != nil || got != "You were not given any machines." {
		t.Fatalf("no machines given: %q, %v", got, err)
	}
}

// startsLab is an org whose hire, ops, asks machines to start agents.
type startsLab struct {
	*staffed
	ops     string
	answers map[string]int
}

// lets joins a machine that lets who start agents on it, with arguments of their own if args says so.
func (l *startsLab) lets(name string, args func(string) bool, who ...string) *startingMachine {
	m := &startingMachine{fakeMachine: &fakeMachine{name: name}}
	l.joinAs(name, local.Shared{Local: m, All: true, Machine: name, AllowStart: who, StartIn: func(string) []string { return []string{"/work"} }, StartArgs: args})
	return m
}

func (l *startsLab) connected(t *testing.T, n int) {
	t.Helper()
	waitFor(t, "the machines to connect", func() bool {
		list, err := l.c.Machines(context.Background())
		return err == nil && len(list) >= n && !slices.ContainsFunc(list, func(m pool.MachineInfo) bool { return !m.Online })
	})
}

// ask has ops call tool by what text says, and returns the tool's answer.
func (l *startsLab) ask(t *testing.T, tool, text string) string {
	t.Helper()
	tell(t, l.c, l.ops, text)
	l.answers[tool]++
	return toolSaid(t, l.staffed, l.ops, tool, l.answers[tool])
}

func newStartsLab(t *testing.T) *startsLab {
	o := staffedOrg(t)
	return &startsLab{staffed: o, ops: o.ops(t), answers: map[string]int{}}
}

// A hire starts an agent on a machine that lets it by its full ID, and the machine starts it its
// own way. A machine that only lets its owner's machines refuses the org's agent, and says how its owner lets
// it in, as does one that names its machine alone (agent-ops), which lets in only an agent its name made before
// agents had sessions of their own; a machine the agent was not given is never asked.
func TestAHireStartsAgentsOnlyWhereAMachineLetsIt(t *testing.T) {
	l := newStartsLab(t)
	desk, devbox, attic := l.lets("desk", nil, l.ops), l.lets("devbox", nil, pool.StartMine), l.lets("attic", nil, pool.StartMachine(hireapi.Machine("ops")))
	l.connected(t, 4)
	for _, tc := range []struct{ tool, text, want string }{
		{"start_agent", "start claude on desk: fix the build", "a short Title Case name for the task, shown as the tab's label"},
		{"start_agent", "start claude on devbox as Fix The Build: fix the build", "devbox does not let agent-ops start agents on it"},
		{"start_agent", "start claude on devbox as Fix The Build: fix the build", "Request access in Hire Settings"},
		{"start_agent", "start claude on attic as Fix The Build: fix the build", "attic does not let agent-ops start agents on it"},
		// Which of the machine's sessions the agent opens in is the one thing of how it starts that ops may
		// choose. A machine tells its sessions only to whom it lets start agents on it.
		{"list_sessions", "sessions on desk", "Its sessions: evals, context-drop."},
		{"list_sessions", "sessions on desk", "start_agent's session"},
		{"list_sessions", "sessions on devbox", "devbox does not let agent-ops start agents on it"},
	} {
		requiretest.Contains(t, l.ask(t, tc.tool, tc.text), tc.want)
	}
	requiretest.Equal(t, desk.starts(), 0)
	l.ask(t, "start_agent", "start claude on desk as Fix Login Bug: fix the login bug")
	if got := l.ask(t, "start_agent", "start claude on desk in evals as Triage Flaky Test: triage the flaky test"); !strings.Contains(got, "Started desk/cc-0000000a in") || !strings.Contains(got, "in the tmux session evals.") {
		t.Fatalf("ops was told %q, want where the agent opened", got)
	}
	requiretest.Equal(t, desk.starts(), 2)
	if got := desk.started[0]; got.Origin == nil || got.Origin.Machine != "agent-ops" || got.ReplyTo != l.ops || got.Kind != "claude" || got.Prompt != "fix the login bug" || got.Name != "Fix Login Bug" || !reflect.DeepEqual(got.StartOptions, pool.StartOptions{}) ||
		got.Dir != "/work" || !got.Unattended {
		t.Fatalf("desk was asked to start %+v, want it from agent-ops, answering to %s, started the machine's own way in the folder it gave ops, asking nobody", got, l.ops)
	}
	if got := desk.started[1]; !reflect.DeepEqual(got.StartOptions, pool.StartOptions{Session: "evals"}) || got.Dir != "/work" || !got.Unattended {
		t.Fatalf("desk was asked to start %+v, want only the session evals named, in the folder it gave ops, asking nobody", got)
	}
	// Kept to the laptop, it does not ask desk at all.
	must(t, l.c, "agents/edit", hireapi.Settings{Name: "ops", Machines: []string{"laptop"}}, nil)
	tell(t, l.c, l.ops, "start codex on desk as One More: one more")
	said(t, l.c, l.ops, "ops was not given machine desk")
	if desk.starts() != 2 || devbox.starts() != 0 || attic.starts() != 0 {
		t.Fatalf("desk started %d agents, devbox %d and attic %d, want 2, 0 and 0", desk.starts(), devbox.starts(), attic.starts())
	}
}

// A hire may start an agent through a launcher it names, `dari pi --private` on the
// machine's local model, and the machine holds the words it gives to its owner's say, which client/local tests.
// Words that cannot be read start nothing.
func TestAHireStartsAnAgentThroughALauncher(t *testing.T) {
	l := newStartsLab(t)
	var letArgs atomic.Bool
	desk := l.lets("desk", func(who string) bool { return letArgs.Load() && who == l.ops }, l.ops)
	l.connected(t, 2)
	start := func(how, want string) {
		t.Helper()
		got := l.ask(t, "start_agent", `call start_agent {"machine": "desk", "harness": "pi", "name": "Plan My Week", "prompt": "plan my week", `+how+`}`)
		requiretest.Contains(t, got, want)
	}
	start(`"launcher": "dari", "launcher_args": ["--private"]`, "through `dari pi --private`")
	// Never plain Pi, on whatever model it would pick.
	start(`"launcher": "dari", "launcher_args": "--local"`, "cannot unmarshal")
	start(`"launcher": "sh", "launcher_args": ["-c", "pi"]`, `no launcher named "sh"`)
	start(`"args": ["--add-dir", "/"]`, "cdrop hire start-here ops --args")
	letArgs.Store(true)
	// Arguments of its own reach the machine each word as written.
	start(`"args": ["--name", "it's \"$HOME\"; rm -rf ~"]`, "Started desk/cc-0000000a")
	requiretest.Equal(t, desk.starts(), 2)
	for i, want := range []pool.StartOptions{{Launcher: "dari", LauncherArgs: []string{"--private"}}, {Args: []string{"--name", `it's "$HOME"; rm -rf ~`}}} {
		if got := desk.started[i]; !reflect.DeepEqual(got.StartOptions, want) || got.Kind != "pi" || got.Dir != "/work" || !got.Unattended {
			t.Fatalf("desk was asked to start %+v, want pi with %+v, in the folder it gave ops, asking nobody", got, want)
		}
	}
}

// Machine/CLI `agents/create` calls AddApp on every ready source extension (just as the console
// does) and returns only the apps that still need approval/installation at their provider.
func TestMachineCreateAddsSourceAppsAndReturnsPendingInstallURLs(t *testing.T) {
	source := func(kind, title string, ready, installed bool) *fakeExt {
		ext := newFakeExt(kind, title)
		ext.connected["acme"], ext.ready = true, ready
		ext.addAppFn = func(_, _, _, name string) (sdk.App, error) {
			return sdk.App{ID: "A1", Name: name, Installed: installed, InstallURL: "https://" + kind + ".example/approve/" + name}, nil
		}
		return ext
	}
	pending, installed, unready := source("chat", "TeamChat", true, false), source("desk", "HelpDesk", true, true), source("pager", "Pager", false, false)
	c := newOrg(t, newAgents(t, ""), pending, installed, unready).join(&fakeMachine{name: "laptop"})
	var st hireapi.Status
	must(t, c, "agents/create", hireapi.Settings{Name: "ops", Key: "sk-ant-right"}, &st)
	if want := []string{"ops"}; !slices.Equal(pending.addedApps, want) || !slices.Equal(installed.addedApps, want) || len(unready.addedApps) != 0 {
		t.Fatalf("apps added: %v, %v and, where not ready, %v", pending.addedApps, installed.addedApps, unready.addedApps)
	}
	if want := []hireapi.StatusApp{{Kind: "chat", Title: "TeamChat", Name: "ops", InstallURL: "https://chat.example/approve/ops"}}; !reflect.DeepEqual(st.Apps, want) {
		t.Fatalf("Status.Apps = %+v, want %+v", st.Apps, want)
	}
}
