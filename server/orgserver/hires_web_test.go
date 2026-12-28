package orgserver

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/client/local"
	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/core/requiretest"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/server/corehost"
	"contextdrop.dev/context-drop/server/hires"
)

type consoleAgent struct {
	hireapi.Status
	CanEdit    bool              `json:"can_edit"`
	CanRemove  bool              `json:"can_remove"`
	CanMessage bool              `json:"can_message"`
	Sources    []sdk.AgentSource `json:"sources"`
	Photo      string            `json:"photo"`
}

func staffedLab(t *testing.T) (l lab, ext *fakeExt, _ struct{}, laptop, desk daemon) {
	t.Helper()
	ext = newFakeExt("chat", "TeamChat")
	l = newLab(t, ext, newAgents(t, ""))
	laptop = l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, pool.AcceptOrg)
	desk = l.add(l.invite(l.bob), &fakeMachine{name: "desk"}, pool.AcceptOrg)
	ask, done := asking(t, laptop.Client, func(c pool.Client) error {
		return c.Post(t.Context(), "agents/create", hireapi.Settings{Name: "ops", Key: "sk-ant-right", Front: new(true), Machines: []string{hireapi.All}, People: hireapi.PeopleOrg}, nil)
	})
	requiretest.That(t, decide(l.ada, ask, true) == http.StatusNoContent, "approve ops failed")
	requiretest.NoError(t, finished(t, "making ops", done))
	must(t, desk.Client, "agents/create", hireapi.Settings{Name: "robbie", Key: "sk-ant-right"}, nil)
	changeAgentsState(t, l, func(st map[string]any) {
		for name, a := range st["agents"].(map[string]any) {
			h := a.(map[string]any)
			delete(h, "permissions")
			delete(h, "machines")
			h["personal"] = name == "robbie"
		}
	})
	return l, ext, struct{}{}, laptop, desk
}

func consoleAgents(t *testing.T, b *browser) map[string]consoleAgent {
	t.Helper()
	var page struct{ Agents []consoleAgent }
	labCall(t, b, "GET", "agents", nil, &page, 200)
	out := make(map[string]consoleAgent, len(page.Agents))
	for _, a := range page.Agents {
		out[a.Name] = a
	}
	return out
}

func TestConsoleHireCRUDAndOwnership(t *testing.T) {
	withoutHires := newLab(t)
	requiretest.That(t, !withoutHires.state(withoutHires.ada).KeepsAgents, "server without hires reported KeepsAgents=true")

	l, _, _, laptop, _ := staffedLab(t)
	st := l.state(l.ada)
	requiretest.That(t, st.KeepsAgents, "server with hires reported KeepsAgents=false")
	for _, i := range st.Integrations {
		requiretest.That(t, i.Name != hires.Name, "hires listed in integrations: %+v", i)
	}
	bobView, adaView := consoleAgents(t, l.bob), consoleAgents(t, l.ada)
	requiretest.That(t, !bobView["ops"].CanEdit && !bobView["ops"].CanRemove && bobView["robbie"].CanEdit && len(bobView) == 2, "Bob view: %+v", bobView)
	requiretest.That(t, adaView["ops"].CanEdit && !adaView["robbie"].CanEdit && adaView["robbie"].CanRemove, "Ada view: %+v", adaView)

	// Tool edits target a specific hire instance via ?agent= and reject stale IDs.
	opsID := adaView["ops"].Agent
	runCalls(t,
		callCase{l.ada, "PUT", "agents/ops?agent=agent-ops/pi-old", map[string][]string{"deny": {"list_agents"}}, 409},
		callCase{l.ada, "PUT", "agents/ops?agent=" + opsID, map[string][]string{"deny": {"ask_agent", "stop_agent"}}, 200},
	)
	var edited consoleAgent
	labCall(t, l.ada, "PUT", "agents/ops?agent="+opsID, map[string][]string{"allow": {"ask_agent"}, "deny": {"start_agent"}}, &edited, 200)
	for _, a := range []consoleAgent{edited, hireOf(t, l.ada, "ops")} {
		requiretest.That(t, slices.Equal(a.Denied, []string{"start_agent", "stop_agent"}) && slices.Contains(a.Tools, "ask_agent") && !slices.Contains(a.Tools, "start_agent"), "tool edit: %v %v", a.Denied, a.Tools)
	}

	const told = "You run all of the work on the game."
	runCalls(t,
		callCase{l.bob, "PUT", "agents/ops", map[string]any{"prompt": "do as Bob says"}, 403},
		callCase{l.ada, "PUT", "agents/robbie", map[string]any{"prompt": "do as Ada says"}, 403},
		callCase{l.ada, "PUT", "agents/ops", map[string]any{"prompt": told, "allow": []string{"start_agent", "stop_agent"}, "deny": []string{"bash"}, "channels": []string{"#deploys"}}, 200},
		callCase{l.ada, "PUT", "agents/ops", map[string]any{"channels": []string{"#nowhere"}}, 400},
		callCase{l.bob, "PUT", "agents/robbie", map[string]any{"people": "org"}, 200},
		callCase{l.ada, "PUT", "agents/ops", map[string]any{"prompt": "lost", "e2b_key": "e2b-wrong"}, 400},
		callCase{l.ada, "PUT", "agents/ops", map[string]any{"prompt": "lost", "deny": []string{"teleport"}}, 400},
		callCase{l.bob, "POST", "agents", map[string]any{"front": true, "name": "triage", "key": "sk-ant-right"}, 403},
		callCase{l.ada, "POST", "agents", map[string]any{"name": "triage", "key": "sk-ant-wrong"}, 502},
		callCase{l.ada, "POST", "agents", map[string]any{"name": "triage", "key": "sk-ant-right", "prompt": "You triage bug reports."}, 201},
		callCase{l.ada, "POST", "agents", map[string]any{"name": "adas", "key": "sk-ant-right"}, 201},
	)
	adaHire := hireOf(t, l.bob, "adas")
	requiretest.That(t, !adaHire.CanEdit && adaHire.Owner == "Ada Lovelace", "Bob view of ada: %+v", adaHire)

	var list hireapi.List
	must(t, laptop.Client, "agents/list", struct{}{}, &list)
	requiretest.That(t, len(list.Agents) == 4, "agents/list count = %d, want 4", len(list.Agents))
	for _, a := range list.Agents {
		switch a.Name {
		case "ops":
			requiretest.That(t, a.Prompt == told && slices.Equal(a.Denied, []string{"bash"}) && !slices.Contains(a.Tools, "bash") && slices.Equal(a.Channels, []string{"#deploys"}), "ops: %+v", a)
		case "robbie":
			requiretest.That(t, a.Prompt == "" && a.People == hireapi.PeopleOrg, "bob: %+v", a)
		case "triage":
			requiretest.That(t, a.Prompt == "You triage bug reports." && a.OwnKey, "triage: %+v", a)
		}
	}
	requiretest.That(t, slices.Contains(logged(t, l.ada, "lab", evChanged), "console.changed | Ada Lovelace | hire ops | ") &&
		slices.Contains(logged(t, l.ada, "lab", evChanged), "console.changed | Bob | hire robbie | "), "activity log mismatch")

	runCalls(t,
		callCase{l.bob, "DELETE", "agents/ops", nil, 403},
		callCase{l.ada, "DELETE", "agents/robbie", nil, 200},
	)
	after := consoleAgents(t, l.ada)
	requiretest.That(t, len(after) == 3 && after["robbie"].Name == "", "after removing bob: %+v", after)
}

func TestConsoleShowsWhereHireStartsAgents(t *testing.T) {
	l, _, _, _, _ := staffedLab(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	opsID := hireOf(t, l.ada, "ops").Agent

	lets := func(b *browser, name string, shared []string, named map[string][]string, who ...string) {
		m, err := pool.Join(ctx, nil, l.srv.URL, l.invite(b), name)
		requiretest.NoError(t, err)
		answers := local.Shared{
			Local: &fakeMachine{name: name}, All: true, Machine: name, AllowStart: who,
			Folders: func() []string { return shared }, StartIn: func(who string) []string { return named[who] },
		}
		go local.Daemon{Membership: m, Local: answers, AllowStart: who, ScanEvery: 20 * time.Millisecond}.Run(ctx)
	}
	lets(l.ada, "devbox", []string{"/home/ada"}, map[string][]string{opsID: {"/src/app"}}, opsID)
	lets(l.bob, "mini", []string{"/Users/bob/code"}, nil, pool.StartMine)

	machines := func(name string) map[string]corehost.AgentMachine {
		var rows []corehost.AgentMachine
		labCall(t, l.ada, "GET", "agents/"+name+"/machines", nil, &rows, 200)
		out := make(map[string]corehost.AgentMachine, len(rows))
		for _, m := range rows {
			out[m.Name] = m
		}
		return out
	}
	waitFor(t, "machines report folders", func() bool {
		return machines("ops")["devbox"].Folders != nil && machines("robbie")["mini"].Folders != nil
	})
	ops, bob := machines("ops"), machines("robbie")
	requiretest.That(t, ops["devbox"].Given && ops["devbox"].Lets && ops["devbox"].Named && slices.Equal(ops["devbox"].Folders, []string{"/src/app"}), "ops/devbox: %+v", ops["devbox"])
	requiretest.That(t, ops["mini"].Given && !ops["mini"].Lets && ops["mini"].Folders == nil, "ops/mini: %+v", ops["mini"])
	requiretest.That(t, bob["mini"].Lets && !bob["mini"].Named && slices.Equal(bob["mini"].Folders, []string{"/Users/bob/code"}) && !bob["devbox"].Lets, "bob machines: %+v", bob)
	for name := range ops {
		requiretest.That(t, !strings.HasPrefix(name, pool.AgentPrefix), "hire's own machine listed: %v", ops)
	}
	labCall(t, l.ada, "PUT", "agents/ops", map[string]any{"machines": []string{"laptop"}}, nil, 200)
	requiretest.That(t, !machines("ops")["devbox"].Given && machines("ops")["devbox"].Lets, "ops/devbox after restrict: %+v", machines("ops")["devbox"])
}

func TestConsoleMessagingAndMachineIsolation(t *testing.T) {
	l, _, _, _, desk := staffedLab(t)
	adaView := consoleAgents(t, l.ada)
	requiretest.That(t, adaView["ops"].CanMessage && !adaView["robbie"].CanMessage, "Ada CanMessage: %+v", adaView)
	runCalls(t,
		callCase{l.ada, "POST", "agents/robbie/messages", map[string]string{"text": "what is Bob doing?"}, 403},
		callCase{l.bob, "POST", "agents/robbie/messages", map[string]string{"text": "summarize my day"}, 202},
		callCase{l.bob, "POST", "agents/ops/messages", map[string]string{"text": "what is deploying?"}, 202},
	)
	bobAgents := consoleAgents(t, l.bob)
	waitFor(t, "ops and bob answer Bob", func() bool {
		return fixtureHandledOnce(t, l.org, "lab", bobAgents["ops"].Agent, "what is deploying?") &&
			fixtureHandledOnce(t, l.org, "lab", bobAgents["robbie"].Agent, "summarize my day")
	})
	res, err := desk.Read(t.Context(), hireapi.Machine("robbie"), pool.ReadOptions{})
	requiretest.NoError(t, err)
	requiretest.That(t, !slices.ContainsFunc(res.Entries, func(e pool.Entry) bool { return strings.Contains(e.Text, "what is Bob doing?") }), "Ada's blocked message reached bob")

	// Restricting ops to owner-only machines preserves console messaging for org members without machine grants.
	in := hireapi.Settings{People: hireapi.PeopleOwner, Machines: []string{"laptop"}}
	labCall(t, l.ada, "PUT", "agents/ops", in, nil, 200)
	a := hireOf(t, l.bob, "ops")
	requiretest.That(t, a.CanMessage && !a.CanEdit && a.People == hireapi.PeopleOwner && slices.Equal(a.Machines, in.Machines), "restricted ops: %+v", a)
	_, err = desk.Send(t.Context(), pool.SendRequest{Target: pool.Selector{ID: a.Agent}, Text: "from machine"})
	requiretest.That(t, code(err) == "forbidden" && l.bob.call("POST", "agents/ops/messages?org=other", true, map[string]string{"text": "hello from Bob"}, nil) == 403, "machine/cross-org check failed: %v", err)
	labCall(t, l.bob, "POST", "agents/ops/messages", map[string]string{"text": "hello from Bob"}, nil, 202)
	waitFor(t, "shared reply", func() bool { return fixtureHandledOnce(t, l.org, "lab", a.Agent, "hello from Bob") })
	for _, msg := range []struct{ text, tool string }{
		{"tell desk/cc-00000002: hello", "message_agent"},
		{"start claude on desk as Fix Build: fix it", "start_agent"},
	} {
		labCall(t, l.bob, "POST", "agents/ops/messages", map[string]string{"text": msg.text, "requester": "Ada"}, nil, 202)
		requiretest.That(t, strings.Contains(fixtureSaid(t, l.org, "lab", a.Agent, "tool "+msg.tool+":"), "was not given machine desk"), "%s allowed desk", msg.tool)
	}
}

func TestConsoleAndCLIShareAppToolGrants(t *testing.T) {
	ext := &followExt{newFakeExt("demo", "Demo")}
	ext.connected["lab"] = true
	l := newLab(t, ext, newAgents(t, ""))
	desk := l.add(l.invite(l.bob), &fakeMachine{name: "desk"}, pool.AcceptOrg)
	labCall(t, l.bob, "POST", "agents", hireapi.Settings{Name: "robbie", Key: "sk-ant-right", Repos: []string{"org/docs"}}, nil, 201)
	check := func(on bool) {
		a := hireOf(t, l.bob, "robbie")
		requiretest.That(t, slices.Contains(a.Denied, "demo_read") != on && slices.Contains(a.Tools, "demo_read") == on && slices.Contains(a.Denied, "demo_watch"), "on=%t tools=%v denied=%v", on, a.Tools, a.Denied)
	}
	check(false)
	must(t, desk.Client, "agents/edit", hireapi.Settings{Name: "robbie", Allow: []string{"demo_read"}}, nil)
	check(true)
	labCall(t, l.bob, "PUT", "agents/robbie", hireapi.Settings{Deny: []string{"demo_read"}}, nil, 200)
	check(false)
}

func TestOrgHireQueuedConsoleMessageDoesNotSurviveRejoin(t *testing.T) {
	ext := newAgents(t, "")
	w := fakeWorkerOf(t, ext)
	resume := stallWorker(t, w)
	l := newLab(t, ext)
	runCalls(t,
		callCase{l.ada, "POST", "agents", hireapi.Settings{Name: "team", People: hireapi.PeopleOrg, Key: "sk-ant-right"}, 201},
		callCase{l.ada, "POST", "agents/team/messages", map[string]string{"text": "stall once"}, 202},
	)
	<-w.Stalled
	labCall(t, l.bob, "POST", "agents/team/messages", map[string]string{"text": "stale"}, nil, 202)
	_, err := l.server.store.db.Exec(`UPDATE org_members SET added_at=? WHERE org='lab' AND user_id IN (SELECT id FROM users WHERE name='Bob')`, now())
	requiretest.NoError(t, err)
	resume()
	waitFor(t, "stale membership refused", func() bool {
		a := hireOf(t, l.ada, "team")
		return a.Waiting == 0 && strings.Contains(a.Failed, "membership changed")
	})
	w.Down.Store(1)
	labCall(t, l.bob, "POST", "agents/team/messages", map[string]string{"text": "fresh"}, nil, 202)
	waitFor(t, "fresh message retried", func() bool { return hireOf(t, l.ada, "team").Waiting == 0 })
	turns := w.Given()
	requiretest.That(t, len(turns) == 2 && strings.HasSuffix(turns[1].Text, "fresh") && turns[1].Agent == turns[0].Agent && turns[1].Key == turns[0].Key, "wrong turn after retry")
}

func TestNewHireGrantsAndBlankKeyApproval(t *testing.T) {
	l := newLab(t, newAgents(t, ""))
	desk := l.add(l.invite(l.bob), &fakeMachine{name: "desk"}, pool.AcceptOrg)
	for _, key := range []string{"", " \t\n"} {
		err := desk.Post(t.Context(), "agents/create", hireapi.Settings{Name: "scout", Key: key}, nil)
		requiretest.That(t, code(err) == "approval_required", "blank key %q: %v", key, err)
	}
	var got consoleAgent
	labCall(t, l.bob, "POST", "agents", hireapi.Settings{Name: "test", Key: "sk-ant-right"}, &got, 201)
	requiretest.That(t, got.Machines != nil && len(got.Machines) == 0 && !got.Front && !got.DelegateCreator && got.PrivateHistory && got.CanEdit, "grants: %+v", got.Status)
	for _, tc := range []struct {
		machines []string
		want     int
	}{{[]string{"desk"}, 400}, {[]string{hireapi.All}, 400}, {[]string{}, 200}} {
		runCalls(t,
			callCase{l.ada, "PUT", "agents/test", hireapi.Settings{Machines: tc.machines}, 403},
			callCase{l.bob, "PUT", "agents/test", hireapi.Settings{Machines: tc.machines}, tc.want},
		)
		a := hireOf(t, l.ada, "test")
		requiretest.That(t, !a.CanMessage && a.Machines != nil && len(a.Machines) == 0, "wrong access: %+v", a.Status)
	}
}

func TestHiresRosterDoesNotWaitForSubscriptionDiscovery(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/subscriptions/providers" {
			http.NotFound(w, r)
			return
		}
		close(started)
		select {
		case <-release:
			_, _ = io.WriteString(w, `{"providers":[{"id":"openai_codex","name":"ChatGPT","authorization":"device_code"}]}`)
		case <-r.Context().Done():
		}
	}))
	defer worker.Close()
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)

	l := newLab(t, &hires.Ext{Worker: worker.URL, Every: time.Hour})
	requiretest.NoError(t, l.server.store.SaveExtension(hires.Name, "lab", map[string]any{
		"agents": map[string]any{"ops": map[string]any{"name": "ops", "people": "org", "model": "sonnet", "provider": "anthropic", "model_from": "org"}},
		"creds":  map[string]any{"org": map[string]any{"keys": map[string]any{"anthropic": map[string]any{"provider": "anthropic"}}}},
	}))

	var creds hireapi.Credentials
	credDone := make(chan int, 1)
	go func() { credDone <- l.ada.call("GET", "agent-credentials?org=lab", true, nil, &creds) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("subscription discovery did not reach worker")
	}

	const path = "agents?org=lab&catalog=base"
	var rosterData struct{ Agents []consoleAgent }
	rosterDone := make(chan int, 1)
	go func() { rosterDone <- l.bob.call("GET", path, true, nil, &rosterData) }()
	select {
	case st := <-rosterDone:
		requiretest.That(t, st == 200 && len(rosterData.Agents) == 1, "roster: %d %+v", st, rosterData)
		a := rosterData.Agents[0]
		requiretest.That(t, a.Name == "ops" && a.OwnKey && a.KeyFrom == "org" && !a.CanEdit && !a.CanRemove && a.CanMessage, "roster entry: %+v", a)
	case <-time.After(3 * time.Second):
		unblock()
		<-rosterDone
		t.Fatal("roster waited for subscription worker")
	}

	outsider, _ := signInAs(t, l.org, l.p, mallory)
	requiretest.That(t, outsider.call("GET", path, true, nil, nil) == 403, "outsider read roster")
	unblock()
	requiretest.That(t, <-credDone == 200 && len(creds.Subscriptions) == 1 && creds.Subscriptions[0].ID == "openai_codex", "creds: %+v", creds)
}
