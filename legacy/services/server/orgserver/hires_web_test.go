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

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/local"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/hireapi"
	"contextdrop.dev/context-drop/legacy/services/server/corehost"
	"contextdrop.dev/context-drop/legacy/services/server/hires"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

type consoleAgent struct {
	hireapi.Status
	CanEdit    bool              `json:"can_edit"`
	CanMessage bool              `json:"can_message"`
	DM         string            `json:"dm"`
	Sources    []sdk.AgentSource `json:"sources"`
	Photo      string            `json:"photo"`
}

func staffedLab(t *testing.T) (l lab, ext *fakeExt, _ struct{}, laptop, desk daemon) {
	t.Helper()
	ext = newFakeExt("chat", "TeamChat")
	l = newLab(t, ext, newAgents(t, ""))
	laptop = l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, agentapi.AcceptOrg)
	desk = l.add(l.invite(l.bob), &fakeMachine{name: "desk"}, agentapi.AcceptOrg)
	l.approved(t, laptop.Client, "agents/create", hireapi.Settings{E2BKey: "e2b-test-key", Name: "ops", Key: "sk-ant-right", Front: new(true), Machines: []string{hireapi.All}})
	l.approved(t, desk.Client, "agents/create", hireapi.Settings{E2BKey: "e2b-test-key", Name: "robbie", Key: "sk-ant-right", Machines: []string{"desk"}})
	return l, ext, struct{}{}, laptop, desk
}

// approved has a machine of the lab's change its hires, once Ada, who owns the org, approves it.
func (l lab) approved(t *testing.T, c agentapi.Client, route string, in any) {
	t.Helper()
	ask, done := asking(t, c, func(c agentapi.Client) error { return c.Post(t.Context(), route, in, nil) })
	requiretest.Equal(t, decide(l.ada, ask, true), http.StatusNoContent)
	requiretest.NoError(t, finished(t, route, done))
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
	requiretest.That(t, !bobView["ops"].CanEdit && !bobView["robbie"].CanEdit && bobView["robbie"].CanMessage && len(bobView) == 2, "Bob view: %+v", bobView)
	requiretest.That(t, adaView["ops"].CanEdit && adaView["robbie"].CanEdit && adaView["robbie"].CanMessage, "Ada view: %+v", adaView)
	requiretest.That(t, adaView["ops"].DM != "" && bobView["ops"].DM != "" && adaView["ops"].DM != bobView["ops"].DM, "viewer DMs: ada=%q bob=%q", adaView["ops"].DM, bobView["ops"].DM)

	// Tool edits target a specific hire instance via ?agent= and reject stale IDs.
	opsID := adaView["ops"].Agent
	runCalls(t,
		callCase{l.ada, "PUT", "agents/ops?agent=agent-ops/pi-old", map[string][]string{"deny": {"members"}}, 409},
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
		callCase{l.bob, "PUT", "agents/robbie", map[string]any{"prompt": "do as Bob says"}, 403},
		callCase{l.ada, "PUT", "agents/ops", map[string]any{"prompt": told, "allow": []string{"start_agent", "stop_agent"}, "deny": []string{"bash"}, "channels": []string{"#deploys"}}, 200},
		callCase{l.ada, "PUT", "agents/ops", map[string]any{"channels": []string{"#nowhere"}}, 400},
		callCase{l.ada, "PUT", "agents/robbie", map[string]any{"prompt": "do as Ada says"}, 200},
		callCase{l.ada, "PUT", "agents/ops", map[string]any{"prompt": "lost", "e2b_key": "e2b-wrong"}, 400},
		callCase{l.ada, "PUT", "agents/ops", map[string]any{"prompt": "lost", "deny": []string{"teleport"}}, 400},
		callCase{l.bob, "POST", "agents", map[string]any{"e2b_key": "e2b-test-key", "name": "triage", "key": "sk-ant-right"}, 403},
		callCase{l.ada, "POST", "agents", map[string]any{"e2b_key": "e2b-test-key", "name": "triage", "key": "sk-ant-wrong"}, 502},
		callCase{l.ada, "POST", "agents", map[string]any{"e2b_key": "e2b-test-key", "name": "triage", "key": "sk-ant-right", "prompt": "You triage bug reports."}, 201},
	)

	var list hireapi.List
	must(t, laptop.Client, "agents/list", struct{}{}, &list)
	requiretest.That(t, len(list.Agents) == 3, "agents/list count = %d, want 3", len(list.Agents))
	for _, a := range list.Agents {
		switch a.Name {
		case "ops":
			requiretest.That(t, a.Prompt == told && slices.Equal(a.Denied, []string{"bash"}) && !slices.Contains(a.Tools, "bash") && slices.Equal(a.Channels, []string{"#deploys"}), "ops: %+v", a)
		case "robbie":
			requiretest.That(t, a.Prompt == "do as Ada says", "robbie: %+v", a)
		case "triage":
			requiretest.That(t, a.Prompt == "You triage bug reports." && a.OwnKey, "triage: %+v", a)
		}
	}
	requiretest.That(t, slices.Contains(logged(t, l.ada, "lab", evChanged), "console.changed | Ada Lovelace | hire ops | ") &&
		slices.Contains(logged(t, l.ada, "lab", evChanged), "console.changed | Ada Lovelace | hire robbie | "), "activity log mismatch")

	runCalls(t,
		callCase{l.bob, "DELETE", "agents/robbie", nil, 403},
		callCase{l.ada, "DELETE", "agents/robbie", nil, 200},
	)
	after := consoleAgents(t, l.ada)
	requiretest.That(t, len(after) == 2 && after["robbie"].Name == "", "after removing robbie: %+v", after)
}

func TestConsoleShowsWhereHireStartsAgents(t *testing.T) {
	l, _, _, _, _ := staffedLab(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	opsID := hireOf(t, l.ada, "ops").Agent

	lets := func(b *browser, name string, shared []string, named map[string][]string, who ...string) {
		m, err := agentapi.Join(ctx, nil, l.srv.URL, l.invite(b), name)
		requiretest.NoError(t, err)
		answers := local.Shared{
			Local: &fakeMachine{name: name}, All: true, Machine: name, AllowStart: who,
			Folders: func() []string { return shared }, StartIn: func(who string) []string { return named[who] },
		}
		go local.Daemon{Membership: m, Local: answers, AllowStart: who, ScanEvery: 20 * time.Millisecond}.Run(ctx)
	}
	lets(l.ada, "devbox", []string{"/home/ada"}, map[string][]string{opsID: {"/src/app"}}, opsID)
	lets(l.bob, "mini", []string{"/Users/bob/code"}, nil, agentapi.StartOrg)
	lets(l.bob, "attic", []string{"/Users/bob"}, nil, agentapi.StartMine)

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
	requiretest.That(t, ops["attic"].Given && !ops["attic"].Lets && ops["attic"].Folders == nil, "ops/attic: %+v", ops["attic"])
	requiretest.That(t, bob["mini"].Lets && !bob["mini"].Named && slices.Equal(bob["mini"].Folders, []string{"/Users/bob/code"}) && !bob["mini"].Given && !bob["attic"].Lets && !bob["devbox"].Lets, "robbie machines: %+v", bob)
	for name := range ops {
		requiretest.That(t, !strings.HasPrefix(name, agentapi.AgentPrefix), "hire's own machine listed: %v", ops)
	}
	labCall(t, l.ada, "PUT", "agents/ops", map[string]any{"machines": []string{"laptop"}}, nil, 200)
	requiretest.That(t, !machines("ops")["devbox"].Given && machines("ops")["devbox"].Lets, "ops/devbox after restrict: %+v", machines("ops")["devbox"])
}

func TestConsoleMessagingAndMachineIsolation(t *testing.T) {
	l, _, _, _, desk := staffedLab(t)
	adaView := consoleAgents(t, l.ada)
	requiretest.That(t, adaView["ops"].CanMessage && adaView["robbie"].CanMessage, "Ada CanMessage: %+v", adaView)
	runCalls(t,
		callCase{l.ada, "POST", "agents/robbie/messages", map[string]string{"text": "what is Bob doing?"}, 202},
		callCase{l.bob, "POST", "agents/robbie/messages", map[string]string{"text": "summarize my day"}, 202},
		callCase{l.bob, "POST", "agents/ops/messages", map[string]string{"text": "what is deploying?"}, 202},
	)
	bobAgents := consoleAgents(t, l.bob)
	waitFor(t, "ops and bob answer Bob", func() bool {
		return fixtureHandledOnce(t, l.org, "lab", bobAgents["ops"].Agent, "what is deploying?") &&
			fixtureHandledOnce(t, l.org, "lab", bobAgents["robbie"].Agent, "summarize my day")
	})
	res, err := desk.Read(t.Context(), hireapi.Machine("robbie"), agentapi.ReadOptions{})
	requiretest.NoError(t, err)
	requiretest.That(t, !slices.ContainsFunc(res.Entries, func(e agentapi.Entry) bool { return strings.Contains(e.Text, "what is Bob doing?") }), "Ada's message was shown to Bob")

	// Who messages it is apart from the machines it was given.
	in := hireapi.Settings{Machines: []string{"laptop"}}
	labCall(t, l.ada, "PUT", "agents/ops", in, nil, 200)
	a := hireOf(t, l.bob, "ops")
	requiretest.That(t, a.CanMessage && !a.CanEdit && slices.Equal(a.Machines, in.Machines), "restricted ops: %+v", a)
	_, err = desk.Send(t.Context(), agentapi.SendRequest{Target: agentapi.Selector{ID: a.Agent}, Text: "from machine"})
	requiretest.NoError(t, err)
	requiretest.Equal(t, l.bob.call("POST", "agents/ops/messages?org=other", true, map[string]string{"text": "hello from Bob"}, nil), 403)
	labCall(t, l.bob, "POST", "agents/ops/messages", map[string]string{"text": "hello from Bob"}, nil, 202)
	waitFor(t, "shared reply", func() bool { return fixtureHandledOnce(t, l.org, "lab", a.Agent, "hello from Bob") })
	for _, msg := range []struct{ text, tool string }{
		{"tell desk/cc-00000002: hello", "send"},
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
	desk := l.add(l.invite(l.bob), &fakeMachine{name: "desk"}, agentapi.AcceptOrg)
	labCall(t, l.ada, "POST", "agents", hireapi.Settings{E2BKey: "e2b-test-key", Name: "robbie", Key: "sk-ant-right", Repos: []string{"org/docs"}}, nil, 201)
	check := func(on bool) {
		a := hireOf(t, l.bob, "robbie")
		requiretest.That(t, slices.Contains(a.Denied, "demo_read") != on && slices.Contains(a.Tools, "demo_read") == on && slices.Contains(a.Denied, "demo_watch"), "on=%t tools=%v denied=%v", on, a.Tools, a.Denied)
	}
	check(false)
	l.approved(t, desk.Client, "agents/edit", hireapi.Settings{Name: "robbie", Allow: []string{"demo_read"}})
	check(true)
	labCall(t, l.ada, "PUT", "agents/robbie", hireapi.Settings{Deny: []string{"demo_read"}}, nil, 200)
	check(false)
}

func TestOrgHireQueuedConsoleMessageDoesNotSurviveRejoin(t *testing.T) {
	ext := newAgents(t, "")
	w := fakeWorkerOf(t, ext)
	resume := stallWorker(t, w)
	l := newLab(t, ext)
	runCalls(t,
		callCase{l.ada, "POST", "agents", hireapi.Settings{E2BKey: "e2b-test-key", Name: "team", Key: "sk-ant-right"}, 201},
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

func TestOnlyAnOwnerMakesAHireAndItStartsWithNoMachines(t *testing.T) {
	l := newLab(t, newAgents(t, ""))
	desk := l.add(l.invite(l.bob), &fakeMachine{name: "desk"}, agentapi.AcceptOrg)
	for _, key := range []string{"", " \t\n", "sk-ant-right"} {
		err := desk.Post(t.Context(), "agents/create", hireapi.Settings{E2BKey: "e2b-test-key", Name: "scout", Key: key}, nil)
		requiretest.That(t, code(err) == "approval_required", "key %q: %v", key, err)
	}
	var got consoleAgent
	labCall(t, l.bob, "POST", "agents", hireapi.Settings{E2BKey: "e2b-test-key", Name: "test", Key: "sk-ant-right"}, nil, 403)
	labCall(t, l.ada, "POST", "agents", hireapi.Settings{E2BKey: "e2b-test-key", Name: "test", Key: "sk-ant-right"}, &got, 201)
	requiretest.That(t, got.Machines != nil && len(got.Machines) == 0 && !got.Front && got.CanEdit, "grants: %+v", got.Status)
	for _, tc := range []struct {
		machines []string
		want     int
	}{{[]string{"desk"}, 400}, {[]string{hireapi.All}, 400}, {[]string{}, 200}} {
		runCalls(t,
			callCase{l.bob, "PUT", "agents/test", hireapi.Settings{Machines: tc.machines}, 403},
			callCase{l.ada, "PUT", "agents/test", hireapi.Settings{Machines: tc.machines}, tc.want},
		)
		a := hireOf(t, l.bob, "test")
		requiretest.That(t, a.CanMessage && a.Machines != nil && len(a.Machines) == 0, "wrong access: %+v", a.Status)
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
		requiretest.That(t, a.Name == "ops" && a.OwnKey && a.KeyFrom == "org" && !a.CanEdit && a.CanMessage, "roster entry: %+v", a)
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

func TestHireDMMatchesActualConversationAcrossRenameAndSessions(t *testing.T) {
	l := newLab(t, newAgents(t, ""))
	labCall(t, l.ada, "POST", "agents", hireapi.Settings{E2BKey: "e2b-test-key", Name: "ops", Key: "sk-ant-right"}, nil, 201)

	adaBefore := hireOf(t, l.ada, "ops")
	bobBefore := hireOf(t, l.bob, "ops")
	requiretest.That(t, adaBefore.DM != "" && bobBefore.DM != "" && adaBefore.DM != bobBefore.DM, "dms: ada=%q bob=%q", adaBefore.DM, bobBefore.DM)

	// Sending a web message lands in the exact conversation ID reported on the roster.
	var sent struct {
		Results []struct {
			ID      string `json:"id"`
			Message string `json:"message"`
		} `json:"results"`
	}
	labCall(t, l.ada, "POST", "messages", map[string]any{"to": adaBefore.Agent, "text": "hello ops"}, &sent, 200)
	requiretest.That(t, len(sent.Results) == 1 && sent.Results[0].Message != "", "sent: %+v", sent)
	var convResp struct {
		Conversation *Conversation `json:"conversation"`
		Messages     []Message     `json:"messages"`
	}
	labCall(t, l.ada, "GET", "messages?conv="+adaBefore.DM, nil, &convResp, 200)
	requiretest.That(t, convResp.Conversation != nil && convResp.Conversation.ID == adaBefore.DM && len(convResp.Messages) == 1, "conv: %+v", convResp)

	// Renaming the hire preserves its canonical agent ID and viewer DM conversation ID.
	labCall(t, l.ada, "POST", "agents/ops/rename", map[string]string{"agent": adaBefore.Agent, "new_name": "chief"}, nil, 200)
	adaAfter := hireOf(t, l.ada, "chief")
	requiretest.Equal(t, adaAfter.Agent, adaBefore.Agent)
	requiretest.Equal(t, adaAfter.DM, adaBefore.DM)

	// A machine session (not signed in as a person) has no viewer DM ID.
	o := newOrg(t, newAgents(t, ""))
	m := o.join(&fakeMachine{name: "desk"})
	requiretest.NoError(t, m.Post(t.Context(), "agents/create", hireapi.Settings{E2BKey: "e2b-test-key", Name: "ops", Key: "sk-ant-right"}, nil))
	link, err := m.WebLogin(t.Context())
	requiretest.NoError(t, err)
	_, tok, ok := strings.Cut(link, "#login=")
	requiretest.That(t, ok && tok != "", "login link: %q", link)
	machineBrowser := newBrowser(t, o.srv.URL)
	requiretest.Equal(t, machineBrowser.call("POST", "session", true, map[string]string{"token": tok}, nil), 200)
	var machineRoster struct{ Agents []consoleAgent }
	requiretest.Equal(t, machineBrowser.call("GET", "agents?org=acme&catalog=base", true, nil, &machineRoster), 200)
	requiretest.That(t, len(machineRoster.Agents) == 1 && !machineRoster.Agents[0].CanMessage && machineRoster.Agents[0].DM == "", "machine roster: %+v", machineRoster.Agents)
}

// A new messaging source supplies its own instructions without a console or host registration list.
type dispatchSource struct{ *fakeExt }

func (s dispatchSource) Apps(_ context.Context, org, agent string) sdk.AgentSource {
	return sdk.AgentSource{Title: "Dispatch", Help: "Open a queue for " + agent, Ready: true}
}

func TestHireMessagingSource(t *testing.T) {
	source := dispatchSource{newFakeExt("dispatch", "Dispatch")}
	l := newLab(t, source, newAgents(t, ""))
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, agentapi.AcceptOrg)
	l.approved(t, laptop.Client, "agents/create", hireapi.Settings{E2BKey: "e2b-test-key", Name: "ops", Key: "sk-ant-right"})
	hire := consoleAgents(t, l.ada)["ops"]
	if len(hire.Sources) != 1 {
		t.Fatalf("sources: %+v", hire.Sources)
	}
	s := hire.Sources[0]
	if s.Kind != "dispatch" || s.Help != "Open a queue for "+hire.Agent || !s.Ready || s.Apps == nil || s.CanSetIcon || s.CanUsePhoto {
		t.Fatalf("unexpected source: %+v", s)
	}
	// Creation provisions the first app. Only the owner can add another.
	path := "agents/ops/apps/dispatch"
	runCalls(t, callCase{l.bob, "POST", path, nil, 403}, callCase{l.ada, "POST", path, nil, 200})
	source.mu.Lock()
	defer source.mu.Unlock()
	requiretest.That(t, slices.Equal(source.addedApps, []string{"ops", "ops"}), "apps: %v", source.addedApps)
}

func (s dispatchSource) Manifest() sdk.Manifest {
	m := s.fakeExt.Manifest()
	m.Tools = []sdk.ToolSpec{{
		Name: "send_to_" + m.Name, Description: "Send a message", InputSchema: []byte(`{"type":"object"}`),
		Audience: []sdk.ToolAudience{sdk.AudienceHires}, HireDefault: true,
	}}
	return m
}

func TestHireChannelsStayWithTheirMessagingSource(t *testing.T) {
	a := dispatchSource{newFakeExt("dispatch", "Dispatch")}
	b := dispatchSource{newFakeExt("relay", "Relay")}
	for _, src := range []dispatchSource{a, b} {
		src.connected["lab"] = true
		src.places[src.name+":deploy"] = "same"
	}
	l := newLab(t, b, a, newAgents(t, ""))
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, agentapi.AcceptOrg)
	l.approved(t, laptop.Client, "agents/create", hireapi.Settings{E2BKey: "e2b-test-key", Name: "ops", Key: "sk-ant-right", Channels: []string{"dispatch:deploy"}})
	hire := consoleAgents(t, l.ada)["ops"]
	check := func(src dispatchSource, channel string, allowed bool) {
		t.Helper()
		err := src.host.MayReach("lab", "agent-ops", sdk.Reach{Kind: src.name, Channel: channel})
		if (err == nil) != allowed {
			t.Fatalf("%s/%s allowed=%v, got %v", src.name, channel, allowed, err)
		}
	}
	check(a, "same", true)
	check(b, "same", false)
	b.host.Reached("lab", hire.Agent, "reply")
	check(b, "reply", true)
	check(a, "reply", false)
	if err := b.host.MayReach("lab", "agent-ops", sdk.Reach{Kind: a.name, Channel: "same"}); err == nil {
		t.Fatal("another source checked access as dispatch")
	}
	labCall(t, l.ada, "PUT", "agents/ops", map[string]any{"channels": []string{"deploy"}}, nil, 400)
	labCall(t, l.ada, "PUT", "agents/ops", map[string]any{"channels": []string{"relay:deploy"}}, nil, 200)
	check(a, "same", false)
	check(b, "same", true)
}

func TestRemovingARepoReplacesTheComputerNotTheMemory(t *testing.T) {
	agents := newAgents(t, "")
	w := fakeWorkerOf(t, agents)
	ext := &followExt{newFakeExt("demo", "Demo")}
	ext.connected["lab"] = true
	l := newLab(t, ext, agents)
	labCall(t, l.ada, "POST", "agents", hireapi.Settings{Name: "ops", Key: "sk-ant-right", E2BKey: "e2b-test-key", Repos: []string{"org/docs"}}, nil, 201)
	consoleSend(t, l.ada, "ops", "remember this")
	before := waitTurnCount(t, w, 1)
	labCall(t, l.ada, "PUT", "agents/ops", hireapi.Settings{Repos: []string{"none"}}, nil, 200)
	consoleSend(t, l.ada, "ops", "recall")
	after := waitTurnCount(t, w, 2)
	requiretest.Contains(t, after.Said, "remember this")
	requiretest.That(t, before.Computer != nil && after.Computer != nil && before.Computer.ID != after.Computer.ID, "computer not replaced")
}
