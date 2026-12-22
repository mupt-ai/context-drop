package orgserver

import (
	"bytes"
	"context"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/corehost"
	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
)

// consoleAgent is a hire as the console's page gets it.
type consoleAgent struct {
	hires.Status
	CanEdit    bool                       `json:"can_edit"`
	CanRemove  bool                       `json:"can_remove"`
	CanMessage bool                       `json:"can_message"`
	Sources    []extensionapi.AgentSource `json:"sources"`
	Photo      string                     `json:"photo"`
}

// staffedLab is the lab with a messaging extension and hires on its server, a machine of Ada's
// and one of Bob's, the org's hire ops, and Bob's own, bob.
func staffedLab(t *testing.T) (l lab, ext *fakeExt, _ struct{}, laptop, desk daemon) {
	t.Helper()
	ext = newFakeExt("chat", "TeamChat")
	l = newLab(t, ext, newAgents(t, ""))
	ctx := context.Background()
	laptop = l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, pool.AcceptOrg)
	desk = l.add(l.invite(l.bob), &fakeMachine{name: "desk"}, pool.AcceptOrg)
	// The org's waits for its owner, as any change a machine asks for does; Bob's own is his to make.
	ask, done := asking(t, laptop.Client, func(c pool.Client) error {
		return c.Post(ctx, "agents/create", hires.Settings{Name: "ops", Key: "sk-ant-right", Front: new(true), Machines: []string{hires.All}, People: hires.PeopleOrg}, nil)
	})
	if code := decide(l.ada, ask, true); code != http.StatusNoContent {
		t.Fatalf("Ada approving ops: %d", code)
	}
	if err := finished(t, "making ops", done); err != nil {
		t.Fatal(err)
	}
	if err := desk.Post(ctx, "agents/create", hires.Settings{Name: "bob", Key: "sk-ant-right"}, nil); err != nil {
		t.Fatal(err)
	}
	// Exercise pre-upgrade access rules through real storage reads.
	changeAgentsState(t, l, func(st map[string]any) {
		agents := st["agents"].(map[string]any)
		for name, a := range agents {
			h := a.(map[string]any)
			delete(h, "permissions")
			delete(h, "machines")
			h["personal"] = name == "bob"
		}
	})
	return l, ext, struct{}{}, laptop, desk
}

// consoleAgents is the hires page as b sees it, by agent name.
func consoleAgents(t *testing.T, b *browser) map[string]consoleAgent {
	t.Helper()
	var page struct {
		Agents []consoleAgent `json:"agents"`
	}
	if code := b.call("GET", "agents?org=lab", true, nil, &page); code != http.StatusOK {
		t.Fatalf("the hires page: %d", code)
	}
	out := map[string]consoleAgent{}
	for _, a := range page.Agents {
		out[a.Name] = a
	}
	return out
}

// The console's sidebar has the hires page on a server that keeps them, before the org has made
// any. The org's state says whether it does, so the sidebar is whole as soon as it is drawn.
func TestTheOrgsStateSaysWhetherTheServerKeepsHires(t *testing.T) {
	if l := newLab(t, newAgents(t, "")); !l.state(l.ada).KeepsAgents {
		t.Fatal("a server with hires says it keeps none")
	}
	if l := newLab(t); l.state(l.ada).KeepsAgents {
		t.Fatal("a server without hires says it keeps them")
	}
}

// Hires have one address in the console, #hires. No page answers to the name they had before, and nothing
// the console is served turns a link from then into one to a hire: such a link opens the Agents page, as
// any page the console does not have.
func TestTheConsoleHasNoPageUnderTheNameHiresHadBefore(t *testing.T) {
	js, err := webFiles.ReadFile("web/app.js")
	if err != nil {
		t.Fatal(err)
	}
	pages := regexp.MustCompile(`const PAGES = \{([^}]*)\}`).FindSubmatch(js)
	if pages == nil || !bytes.Contains(pages[1], []byte(`hires: "Hires"`)) {
		t.Fatalf("the console's pages have no hires: %s", pages)
	}
	if bytes.Contains(pages[1], []byte("persistent")) {
		t.Fatalf("the console still has a page under the old name: %s", pages[1])
	}
	files, err := webFiles.ReadDir("web")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".js") && !strings.HasSuffix(f.Name(), ".html") {
			continue
		}
		body, err := webFiles.ReadFile("web/" + f.Name())
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(bytes.ToLower(body), []byte("#persistent")) {
			t.Errorf("%s still knows the address #persistent", f.Name())
		}
	}
}

// Hires have pages of their own in the console, which do what `cdrop hire` does. Everyone in
// the org sees each one there; the org's are its owners' to make and change, with no machine asking and
// nothing to approve, and a person's own is theirs. What is changed there is what the agent runs with, as
// its machines list it.
func TestHiresAreMadeAndChangedInTheConsoleByWhoeverTheyBelongTo(t *testing.T) {
	l, _, _, laptop, _ := staffedLab(t)
	ctx := context.Background()
	for _, i := range l.state(l.ada).Integrations {
		if i.Name == hires.Name {
			t.Fatalf("hires are still among the connections: %+v", i)
		}
	}
	edit := func(b *browser, name string, in map[string]any) int {
		return b.call("PUT", "agents/"+name+"?org=lab", true, in, nil)
	}
	make := func(b *browser, in map[string]any) int {
		return b.call("POST", "agents?org=lab", true, in, nil)
	}
	told := "You run all of the work on the game."

	if got := consoleAgents(t, l.bob); got["ops"].CanEdit || got["ops"].CanRemove || !got["bob"].CanEdit || len(got) != 2 {
		t.Fatalf("Bob, a member, sees %+v, want both agents and only his own to change", got)
	}
	if code := edit(l.bob, "ops", map[string]any{"prompt": "do as Bob says"}); code != http.StatusForbidden {
		t.Fatalf("a member changing the org's agent: %d, want it refused", code)
	}
	if got := consoleAgents(t, l.ada); !got["ops"].CanEdit || got["bob"].CanEdit || !got["bob"].CanRemove {
		t.Fatalf("Ada, an owner, sees %+v, want the org's to change and Bob's only to remove", got)
	}
	if code := edit(l.ada, "bob", map[string]any{"prompt": "do as Ada says"}); code != http.StatusForbidden {
		t.Fatalf("an owner changing a person's own agent: %d, want it refused", code)
	}
	// Channels are given as people name them, and kept as the IDs Slack knows them by.
	if code := edit(l.ada, "ops", map[string]any{"prompt": told, "deny": []string{"bash"}, "channels": []string{"#deploys"}}); code != http.StatusOK {
		t.Fatalf("an owner changing the org's agent: %d", code)
	}
	if code := edit(l.ada, "ops", map[string]any{"channels": []string{"#nowhere"}}); code != http.StatusBadRequest {
		t.Fatalf("a channel Slack has none of: %d, want it refused", code)
	}
	if code := edit(l.bob, "bob", map[string]any{"people": "org"}); code != http.StatusOK {
		t.Fatalf("Bob changing his own agent: %d", code)
	}
	// A key E2B will not take changes nothing, and neither does a tool there is none of.
	if code := edit(l.ada, "ops", map[string]any{"prompt": "lost", "e2b_key": "e2b-wrong"}); code != http.StatusBadRequest {
		t.Fatalf("a key E2B refuses: %d, want it refused", code)
	}
	if code := edit(l.ada, "ops", map[string]any{"prompt": "lost", "deny": []string{"teleport"}}); code != http.StatusBadRequest {
		t.Fatalf("a tool there is none of: %d, want it refused", code)
	}

	// A member makes an agent of their own, and only an owner the org's. A model's key is tried first.
	if code := make(l.bob, map[string]any{"front": true, "name": "triage", "key": "sk-ant-right"}); code != http.StatusForbidden {
		t.Fatalf("a member making the org an agent: %d, want it refused", code)
	}
	if code := make(l.ada, map[string]any{"name": "triage", "key": "sk-ant-wrong"}); code != http.StatusBadGateway {
		t.Fatalf("an agent with a key its provider refuses: %d, want it refused", code)
	}
	if code := make(l.ada, map[string]any{"name": "triage", "key": "sk-ant-right", "prompt": "You triage bug reports."}); code != http.StatusCreated {
		t.Fatalf("an owner making the org an agent: %d", code)
	}
	if code := make(l.ada, map[string]any{"name": "ada", "key": "sk-ant-right"}); code != http.StatusCreated {
		t.Fatalf("Ada making her own agent: %d", code)
	}
	if got := consoleAgents(t, l.bob); got["ada"].CanEdit || got["ada"].Owner != "Ada Lovelace" {
		t.Fatalf("made in the console, Bob sees ada as %+v and triage as %+v", got["ada"], got["triage"])
	}

	var list hires.List
	if err := laptop.Post(ctx, "agents/list", struct{}{}, &list); err != nil {
		t.Fatal(err)
	}
	for _, a := range list.Agents {
		switch a.Name {
		case "ops":
			denied := []string{"bash"}
			if a.Prompt != told || !slices.Equal(a.Denied, denied) || slices.Contains(a.Tools, "bash") || !slices.Equal(a.Channels, []string{"#deploys"}) {
				t.Fatalf("ops after the console's change: prompt %q, denied %v, channels %v", a.Prompt, a.Denied, a.Channels)
			}
		case "bob":
			if a.Prompt != "" || a.People != hires.PeopleOrg {
				t.Fatalf("bob after the console's changes: prompt %q, people %q", a.Prompt, a.People)
			}
		case "triage":
			if a.Prompt != "You triage bug reports." || !a.OwnKey {
				t.Fatalf("triage as made in the console: %+v", a)
			}
		}
	}
	if len(list.Agents) != 4 {
		t.Fatalf("the org's machines list %d agents, want the 4 made", len(list.Agents))
	}
	if got := logged(t, l.ada, "lab", evChanged); !slices.Equal(got, []string{"console.changed | Ada Lovelace | hire ops | ", "console.changed | Bob | hire bob | "}) {
		t.Fatalf("the log of the console's changes: %q", got)
	}

	// An owner removes anyone's; a member removes only their own.
	if code := l.bob.call("DELETE", "agents/ops?org=lab", true, nil, nil); code != http.StatusForbidden {
		t.Fatalf("a member removing the org's agent: %d, want it refused", code)
	}
	if code := l.ada.call("DELETE", "agents/bob?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("an owner removing a person's agent: %d", code)
	}
	if got := consoleAgents(t, l.ada); len(got) != 3 || got["bob"].Name != "" {
		t.Fatalf("after removing bob the page has %+v", got)
	}
}

// Who starts agents on a machine is that machine's to say, from its own terminal, so the console only
// shows it: every machine in the org, whether the agent was given it, whether it lets the agent in, and
// the folders it starts agents in there, which the machine says when asked. A machine that lets its
// owner's machines lets its owner's own agent, and nobody else's; hires' own are not listed.
func TestTheConsoleShowsWhereAHireStartsAgents(t *testing.T) {
	l, _, _, laptop, _ := staffedLab(t)
	ctx, cancel := context.WithCancel(context.Background())
	var list hires.List
	if err := laptop.Post(ctx, "agents/list", struct{}{}, &list); err != nil {
		t.Fatal(err)
	}
	opsID := list.Agents[slices.IndexFunc(list.Agents, func(a hires.Status) bool { return a.Name == "ops" })].Agent
	t.Cleanup(cancel)
	lets := func(b *browser, name string, shared []string, named map[string][]string, who ...string) {
		t.Helper()
		m, err := pool.Join(ctx, nil, l.srv.URL, l.invite(b), name)
		if err != nil {
			t.Fatal(err)
		}
		local := pool.Shared{Local: &fakeMachine{name: name}, All: true, Machine: name, AllowStart: who,
			Folders: func() []string { return shared }, StartIn: func(who string) []string { return named[who] }}
		go pool.Daemon{Membership: m, Local: local, AllowStart: who, ScanEvery: 20 * time.Millisecond}.Run(ctx)
	}
	lets(l.ada, "devbox", []string{"/home/ada"}, map[string][]string{opsID: {"/src/app"}}, opsID)
	lets(l.bob, "mini", []string{"/Users/bob/code"}, nil, pool.StartMine)
	machines := func(name string) map[string]corehost.AgentMachine {
		t.Helper()
		var list []corehost.AgentMachine
		if code := l.ada.call("GET", "agents/"+name+"/machines?org=lab", true, nil, &list); code != http.StatusOK {
			t.Fatalf("the machines of %s: %d", name, code)
		}
		out := map[string]corehost.AgentMachine{}
		for _, m := range list {
			out[m.Name] = m
		}
		return out
	}
	waitFor(t, "the machines to say where agents start on them", func() bool {
		return machines("ops")["devbox"].Folders != nil && machines("bob")["mini"].Folders != nil
	})
	ops, bob := machines("ops"), machines("bob")
	if m := ops["devbox"]; !m.Given || !m.Lets || !m.Named || !slices.Equal(m.Folders, []string{"/src/app"}) {
		t.Fatalf("ops on devbox, which named it a folder: %+v", m)
	}
	if m := ops["mini"]; !m.Given || m.Lets || m.Folders != nil {
		t.Fatalf("ops on Bob's mini, which lets only Bob's: %+v", m)
	}
	if m := bob["mini"]; !m.Lets || m.Named || !slices.Equal(m.Folders, []string{"/Users/bob/code"}) {
		t.Fatalf("bob on his mini, which shares a folder and named none: %+v", m)
	}
	if m := bob["devbox"]; m.Lets {
		t.Fatalf("bob on Ada's devbox, which lets only ops: %+v", m)
	}
	for name := range ops {
		if strings.HasPrefix(name, pool.AgentPrefix) {
			t.Fatalf("a hire's own machine is listed: %v", ops)
		}
	}
	// Kept to another machine, ops is not given devbox, which still lets it.
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, map[string]any{"machines": []string{"laptop"}}, nil); code != http.StatusOK {
		t.Fatalf("keeping ops to the laptop: %d", code)
	}
	if m := machines("ops")["devbox"]; m.Given || !m.Lets {
		t.Fatalf("kept to the laptop, ops on devbox: %+v", m)
	}
}

// A person messages a hire from its page in the console, as they would on Slack, and its answer
// is in its conversation. One that hears only from its person takes no message from anyone else there.
func TestAHireIsMessagedFromTheConsoleByWhoeverItHearsFrom(t *testing.T) {
	l, _, _, laptop, desk := staffedLab(t)
	say := func(b *browser, agent, text string) int {
		return b.call("POST", "agents/"+agent+"/messages?org=lab", true, map[string]string{"text": text}, nil)
	}
	if got := consoleAgents(t, l.ada); !got["ops"].CanMessage || got["bob"].CanMessage {
		t.Fatalf("Ada may message ops %v and Bob's own %v", got["ops"].CanMessage, got["bob"].CanMessage)
	}
	if code := say(l.ada, "bob", "what is Bob doing?"); code != http.StatusForbidden {
		t.Fatalf("Ada messaging Bob's own agent: %d, want 403", code)
	}
	if code := say(l.bob, "bob", "summarize my day"); code != http.StatusAccepted {
		t.Fatalf("Bob messaging his own agent: %d", code)
	}
	if code := say(l.bob, "ops", "what is deploying?"); code != http.StatusAccepted {
		t.Fatalf("Bob messaging the org's agent: %d", code)
	}
	waitFor(t, "ops to answer Bob", func() bool { return handledOnce(laptop.Client, hires.Machine("ops"), "what is deploying?") })
	waitFor(t, "bob to answer Bob", func() bool { return handledOnce(desk.Client, hires.Machine("bob"), "summarize my day") })
	res, err := desk.Read(context.Background(), hires.Machine("bob"), pool.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range res.Entries {
		if strings.Contains(e.Text, "what is Bob doing?") {
			t.Fatalf("Bob's own agent was given Ada's message: %q", e.Text)
		}
	}
}

func TestPrepaidAuthorization(t *testing.T) {
	a := newAgents(t, "")
	a.Prepaid = func(org, owner, hire, job, hold string) (hires.Model, string, error) {
		return hires.Model{Provider: "cdrop-prepaid", Model: "gpt-6-luna"}, hold, nil
	}
	team, prepaid := &meter{}, &meter{}
	a.Computers = team
	a.PrepaidComputer = func(ctx context.Context, grant, action string, seconds *int64) error {
		switch action {
		case "hold":
			return prepaid.Hold(ctx, "lab", grant)
		case "settle":
			return prepaid.Settle(ctx, "lab", grant, *seconds)
		case "check":
			return nil
		default:
			t.Errorf("unexpected action %s", action)
			return nil
		}
	}
	a.E2BKey = ""
	if a.PrepaidAvailable(t.Context()) {
		t.Fatal("offered checkout without a managed computer")
	}
	l := newLab(t, a)
	makeAgent := func(b *browser, name string, personal, spend, shared bool) int {
		return b.call("POST", "agents?org=lab", true, map[string]any{"name": name, "provider": "cdrop-prepaid", "people": map[bool]string{true: "owner", false: "org"}[personal], "spend_prepaid_credits": spend, "allow_shared_spending": shared}, nil)
	}
	if makeAgent(l.ada, "bad", true, true, false) < 400 {
		t.Fatal("no computer")
	}
	a.E2BKey = "e2b-server-key"
	if !a.PrepaidAvailable(t.Context()) {
		t.Fatal("managed computer unavailable")
	}
	if makeAgent(l.bob, "bad", true, true, false) < 400 || makeAgent(l.ada, "bad", true, false, false) < 400 || makeAgent(l.ada, "bad", false, true, false) < 400 {
		t.Fatal("missing owner or authorization")
	}
	if n := makeAgent(l.ada, "private", true, true, false); n != 201 {
		t.Fatal(n)
	}
	if n := makeAgent(l.ada, "shared", false, true, true); n != 201 {
		t.Fatal(n)
	}
	for _, change := range []map[string]any{{"people": "org"}, {"key_saved": true}, {"e2b_saved": true}, {"sender_plan": true}, {"provider": "openai"}, {"channels": []string{"*"}}} {
		if n := l.ada.call("PUT", "agents/private?org=lab", true, change, nil); n < 400 {
			t.Fatal("widened private prepaid access", change)
		}
	}
	mine := consoleAgents(t, l.ada)["private"]
	if !mine.PrivateHistory || mine.People != hires.PeopleOwner || mine.OwnE2B || mine.OwnKey || mine.Provider != "cdrop-prepaid" || !mine.CanMessage {
		t.Fatal(mine)
	}
	theirs := consoleAgents(t, l.bob)
	if theirs["private"].CanMessage || !theirs["shared"].CanMessage {
		t.Fatal("visibility changed")
	}
	if n := l.bob.call("POST", "agents/private/messages?org=lab", true, map[string]string{"text": "spend"}, nil); n < 400 {
		t.Fatal(n)
	}
	// A transient probe failure retries before spending, without a second hold.
	fakeWorkerOf(t, a).checkDown.Store(true)
	if n := l.ada.call("POST", "agents/private/messages?org=lab", true, map[string]string{"text": "run: make"}, nil); n != 202 {
		t.Fatal(n)
	}
	waitFor(t, "prepaid turn settled", func() bool { _, s, _ := prepaid.state(); return len(s) == 1 })
	if h, s, c := prepaid.state(); len(h) != 1 || s[h[0]] != meteredSeconds || len(c) > 0 {
		t.Fatalf("prepaid %v %v %v", h, s, c)
	}
	if h, s, c := team.state(); len(h)+len(s)+len(c) != 0 {
		t.Fatal("also billed Team")
	}

	// A transport failure is not proof the sandbox never started. Don't
	// retry the paid turn or settle an unknown duration as actual usage.
	worker := fakeWorkerOf(t, a)
	worker.down.Store(1)
	if n := l.ada.call("POST", "agents/shared/messages?org=lab", true, map[string]string{"text": "worker unavailable"}, nil); n != 202 {
		t.Fatal(n)
	}
	waitFor(t, "unresolved prepaid turn", func() bool { return strings.Contains(consoleAgents(t, l.ada)["shared"].Failed, "stopped responding") })
	if h, s, c := prepaid.state(); len(h) != 2 || len(s) != 1 || len(c) != 0 || worker.down.Load() != 0 {
		t.Fatalf("retried or settled unknown computer time: %v %v %v", h, s, c)
	}
	// A writer conflict, unlike a lost response, leaves the job queued for
	// takeover. The new worker needs its own bounded computer reservation.
	worker.conflict.Store(true)
	if n := l.ada.call("POST", "agents/private/messages?org=lab", true, map[string]string{"text": "resume"}, nil); n != 202 {
		t.Fatal(n)
	}
	waitFor(t, "prepaid handoff", func() bool { _, s, _ := prepaid.state(); return len(s) == 2 })
	if h, s, c := prepaid.state(); len(h) != 4 || h[2] == h[3] || len(c) != 0 {
		t.Fatalf("handoff holds: %v %v %v", h, s, c)
	}
}

// A pending chip edit belongs to one hire, not whoever has its name when the PUT arrives.
func TestConsoleToolEditsTargetOneHire(t *testing.T) {
	l, _, _, _, _ := staffedLab(t)
	ops := consoleAgents(t, l.ada)["ops"]
	edit := func(id string, body map[string][]string) consoleAgent {
		var out consoleAgent
		code := l.ada.call("PUT", "agents/ops?org=lab&agent="+id, true, body, &out)
		if id != ops.Agent && code != http.StatusConflict || id == ops.Agent && code != http.StatusOK {
			t.Fatalf("edit %s: %d", id, code)
		}
		return out
	}
	edit("agent-ops/pi-old", map[string][]string{"deny": {"list_agents"}})
	edit(ops.Agent, map[string][]string{"deny": {"ask_agent", "stop_agent"}})
	got := edit(ops.Agent, map[string][]string{"allow": {"ask_agent"}, "deny": {"start_agent"}})
	for _, a := range []consoleAgent{got, consoleAgents(t, l.ada)["ops"]} {
		if !slices.Equal(a.Denied, []string{"start_agent", "stop_agent"}) || !slices.Contains(a.Tools, "ask_agent") || slices.Contains(a.Tools, "start_agent") {
			t.Fatalf("tool edit: denied %v, tools %v", a.Denied, a.Tools)
		}
	}
}

func TestConsoleAndCLIShareAppToolGrants(t *testing.T) {
	ext := &followExt{newFakeExt("demo", "Demo")}
	ext.connected["lab"] = true
	l := newLab(t, ext, newAgents(t, ""))
	desk := l.add(l.invite(l.bob), &fakeMachine{name: "desk"}, pool.AcceptOrg)
	if code := l.bob.call("POST", "agents?org=lab", true, hires.Settings{Name: "bob", Key: "sk-ant-right", Repos: []string{"org/docs"}}, nil); code != http.StatusCreated {
		t.Fatal(code)
	}
	check := func(on bool) {
		t.Helper()
		a := consoleAgents(t, l.bob)["bob"]
		if slices.Contains(a.Denied, "demo_read") == on || slices.Contains(a.Tools, "demo_read") != on || !slices.Contains(a.Denied, "demo_watch") {
			t.Fatalf("on=%t, tools=%v denied=%v", on, a.Tools, a.Denied)
		}
	}
	check(false)
	if err := desk.Post(t.Context(), "agents/edit", hires.Settings{Name: "bob", Allow: []string{"demo_read"}}, nil); err != nil {
		t.Fatal(err)
	}
	check(true)
	if code := l.bob.call("PUT", "agents/bob?org=lab", true, hires.Settings{Deny: []string{"demo_read"}}, nil); code != http.StatusOK {
		t.Fatal(code)
	}
	check(false)
}

func TestOrgHireConsoleAccessIsNotAMachineGrant(t *testing.T) {
	l, _, _, laptop, desk := staffedLab(t)
	in := hires.Settings{People: hires.PeopleOwner, Machines: []string{"laptop"}}
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, in, nil); code != 200 {
		t.Fatal(code)
	}
	a := consoleAgents(t, l.bob)["ops"]
	if !a.CanMessage || a.CanEdit || a.People != hires.PeopleOwner || !slices.Equal(a.Machines, in.Machines) {
		t.Fatalf("unexpected member view: %+v", a)
	}
	if _, err := desk.Send(t.Context(), pool.SendRequest{Target: pool.Selector{ID: a.Agent}, Text: "from machine"}); code(err) != "forbidden" {
		t.Fatalf("machine send: %v", err)
	}
	for _, org := range []string{"other", "lab"} {
		want := http.StatusForbidden
		if org == "lab" {
			want = http.StatusAccepted
		}
		if got := l.bob.call("POST", "agents/ops/messages?org="+org, true, map[string]string{"text": "hello from Bob"}, nil); got != want {
			t.Fatalf("%s: got %d want %d", org, got, want)
		}
	}
	waitFor(t, "shared reply", func() bool { return handledOnce(laptop.Client, a.Agent, "hello from Bob") })
	for _, msg := range []struct{ text, tool string }{{"tell desk/cc-00000002: hello", "message_agent"}, {"start claude on desk as Fix Build: fix it", "start_agent"}} {
		if got := l.bob.call("POST", "agents/ops/messages?org=lab", true, map[string]string{"text": msg.text, "requester": "Ada"}, nil); got != 202 {
			t.Fatal(got)
		}
		if got := said(t, laptop.Client, a.Agent, "tool "+msg.tool+":"); !strings.Contains(got, "was not given machine desk") {
			t.Fatalf("%s: %q", msg.tool, got)
		}
	}
}

func TestOrgHireQueuedConsoleMessageDoesNotSurviveRejoin(t *testing.T) {
	ext := newAgents(t, "")
	w := fakeWorkerOf(t, ext)
	w.stall, w.stalled, w.resume = true, make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-w.resume:
		default:
			close(w.resume)
		}
	}()
	l := newLab(t, ext)
	if got := l.ada.call("POST", "agents?org=lab", true, hires.Settings{Name: "team", People: hires.PeopleOrg, Key: "sk-ant-right"}, nil); got != 201 {
		t.Fatal(got)
	}
	send := func(b *browser, text string) {
		t.Helper()
		if got := b.call("POST", "agents/team/messages?org=lab", true, map[string]string{"text": text}, nil); got != 202 {
			t.Fatal(got)
		}
	}
	send(l.ada, "stall once")
	<-w.stalled
	send(l.bob, "stale")
	if _, err := l.server.store.db.Exec(`UPDATE org_members SET added_at=? WHERE org='lab' AND user_id IN (SELECT id FROM users WHERE name='Bob')`, now()); err != nil {
		t.Fatal(err)
	}
	close(w.resume)
	waitFor(t, "stale membership refused", func() bool {
		a := consoleAgents(t, l.ada)["team"]
		return a.Waiting == 0 && strings.Contains(a.Failed, "membership changed")
	})
	w.down.Store(1)
	send(l.bob, "fresh")
	waitFor(t, "fresh message retried", func() bool { return consoleAgents(t, l.ada)["team"].Waiting == 0 })
	if turns := w.given(); len(turns) != 2 || !strings.HasSuffix(turns[1].Text, "fresh") || turns[1].Agent != turns[0].Agent || turns[1].Key != turns[0].Key {
		t.Fatal("wrong message, conversation or payer")
	}
}

func TestNewHireRequiresExplicitMachineGrants(t *testing.T) {
	l := newLab(t, newAgents(t, ""))
	l.add(l.invite(l.bob), &fakeMachine{name: "desk"}, pool.AcceptOrg)
	var got consoleAgent
	if code := l.bob.call("POST", "agents?org=lab", true, hires.Settings{Name: "test", Key: "sk-ant-right"}, &got); code != 201 {
		t.Fatal(code)
	}
	if got.Machines == nil || len(got.Machines) != 0 || got.Front || got.DelegateCreator || !got.PrivateHistory || !got.CanEdit {
		t.Fatalf("unexpected grants: %+v", got.Status)
	}
	for _, machines := range [][]string{{"desk"}, {}} {
		if status := l.ada.call("PUT", "agents/test?org=lab", true, hires.Settings{Machines: machines}, nil); status != 403 {
			t.Fatal(status)
		}
		if status := l.bob.call("PUT", "agents/test?org=lab", true, hires.Settings{Machines: machines}, nil); status != 200 {
			t.Fatal(status)
		}
		if a := consoleAgents(t, l.ada)["test"]; a.CanMessage || a.Machines == nil || !slices.Equal(a.Machines, machines) {
			t.Fatalf("wrong access: %+v", a.Status)
		}
	}
}

func TestBlankHireKeyStillRequiresApproval(t *testing.T) {
	l := newLab(t, newAgents(t, ""))
	desk := l.add(l.invite(l.bob), &fakeMachine{name: "desk"}, pool.AcceptOrg)
	for _, key := range []string{"", " \t\n"} {
		err := desk.Post(context.Background(), "agents/create", hires.Settings{Name: "scout", Key: key}, nil)
		if code(err) != "approval_required" {
			t.Fatalf("key %q: %v, want approval_required", key, err)
		}
	}
}
