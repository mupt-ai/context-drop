package orgserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extension"
	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/extensions/github"
	"contextdrop.dev/context-drop/internal/extensions/slack"
	"contextdrop.dev/context-drop/internal/persistent"
	"contextdrop.dev/context-drop/internal/pool"
)

// consoleAgent is a persistent agent as the console's page gets it.
type consoleAgent struct {
	persistent.Status
	CanEdit    bool                    `json:"can_edit"`
	CanRemove  bool                    `json:"can_remove"`
	CanMessage bool                    `json:"can_message"`
	Sources    []extension.AgentSource `json:"sources"`
	Photo      string                  `json:"photo"`
}

// staffedLab is the lab with Slack and persistent agents on its server, a machine of Ada's and one of
// Bob's, the org's persistent agent ops, and Bob's own, bob.
func staffedLab(t *testing.T) (l lab, ext *slack.Ext, fs *fakeSlack, laptop, desk daemon) {
	t.Helper()
	fs = &fakeSlack{}
	api := httptest.NewServer(fs)
	t.Cleanup(api.Close)
	ext = &slack.Ext{API: api.URL}
	l = newLab(t, ext, newAgents(t, ""))
	ctx := context.Background()
	laptop = l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, pool.AcceptOrg)
	desk = l.add(l.invite(l.bob), &fakeMachine{name: "desk"}, pool.AcceptOrg)
	// The org's waits for its owner, as any change a machine asks for does; Bob's own is his to make.
	ask, done := asking(t, laptop.Client, func(c pool.Client) error {
		return c.Post(ctx, "agents/create", persistent.Settings{Name: "ops", Key: "sk-ant-right"}, nil)
	})
	if code := decide(l.ada, ask, true); code != http.StatusNoContent {
		t.Fatalf("Ada approving ops: %d", code)
	}
	if err := finished(t, "making ops", done); err != nil {
		t.Fatal(err)
	}
	if err := desk.Post(ctx, "agents/create", persistent.Settings{Name: "bob", Personal: true, Key: "sk-ant-right"}, nil); err != nil {
		t.Fatal(err)
	}
	return l, ext, fs, laptop, desk
}

// consoleAgents is the persistent agents page as b sees it, by agent name.
func consoleAgents(t *testing.T, b *browser) map[string]consoleAgent {
	t.Helper()
	var page struct {
		Agents []consoleAgent `json:"agents"`
	}
	if code := b.call("GET", "agents?org=lab", true, nil, &page); code != http.StatusOK {
		t.Fatalf("the persistent agents page: %d", code)
	}
	out := map[string]consoleAgent{}
	for _, a := range page.Agents {
		out[a.Name] = a
	}
	return out
}

// Persistent agents have pages of their own in the console, which do what `cdrop agent` does. Everyone in
// the org sees each one there; the org's are its owners' to make and change, with no machine asking and
// nothing to approve, and a person's own is theirs. What is changed there is what the agent runs with, as
// its machines list it.
func TestPersistentAgentsAreMadeAndChangedInTheConsoleByWhoeverTheyBelongTo(t *testing.T) {
	l, ext, _, laptop, _ := staffedLab(t)
	ctx := context.Background()
	if err := ext.Connect(slack.Workspace{Org: "lab", TeamID: "T1", TeamName: "Acme", BotUserID: "U0000BOT"}, "xoxb-secret"); err != nil {
		t.Fatal(err)
	}
	for _, i := range l.state(l.ada).Integrations {
		if i.Name == persistent.Name {
			t.Fatalf("persistent agents are still among the connections: %+v", i)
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
	if code := make(l.bob, map[string]any{"name": "triage", "key": "sk-ant-right"}); code != http.StatusForbidden {
		t.Fatalf("a member making the org an agent: %d, want it refused", code)
	}
	if code := make(l.ada, map[string]any{"name": "triage", "key": "sk-ant-wrong"}); code != http.StatusBadGateway {
		t.Fatalf("an agent with a key its provider refuses: %d, want it refused", code)
	}
	if code := make(l.ada, map[string]any{"name": "triage", "key": "sk-ant-right", "prompt": "You triage bug reports."}); code != http.StatusCreated {
		t.Fatalf("an owner making the org an agent: %d", code)
	}
	if code := make(l.ada, map[string]any{"name": "ada", "personal": true, "key": "sk-ant-right"}); code != http.StatusCreated {
		t.Fatalf("Ada making her own agent: %d", code)
	}
	if got := consoleAgents(t, l.bob); got["ada"].CanEdit || got["ada"].Owner != "Ada Lovelace" || !got["ada"].Personal || got["triage"].Personal {
		t.Fatalf("made in the console, Bob sees ada as %+v and triage as %+v", got["ada"], got["triage"])
	}

	var list persistent.List
	if err := laptop.Post(ctx, "agents/list", struct{}{}, &list); err != nil {
		t.Fatal(err)
	}
	for _, a := range list.Agents {
		switch a.Name {
		case "ops":
			denied := []string{"bash"}
			for _, write := range github.Writes {
				denied = append(denied, "github_"+write)
			}
			slices.Sort(denied)
			if a.Prompt != told || !slices.Equal(a.Denied, denied) || slices.Contains(a.Tools, "bash") || !slices.Equal(a.Channels, []string{"#deploys"}) {
				t.Fatalf("ops after the console's change: prompt %q, denied %v, channels %v", a.Prompt, a.Denied, a.Channels)
			}
		case "bob":
			if a.Prompt != "" || a.People != persistent.PeopleOrg {
				t.Fatalf("bob after the console's changes: prompt %q, people %q", a.Prompt, a.People)
			}
		case "triage":
			if a.Prompt != "You triage bug reports." || a.Personal || !a.OwnKey {
				t.Fatalf("triage as made in the console: %+v", a)
			}
		}
	}
	if len(list.Agents) != 4 {
		t.Fatalf("the org's machines list %d agents, want the 4 made", len(list.Agents))
	}
	if got := logged(t, l.ada, "lab", evChanged); !slices.Equal(got, []string{"console.changed | Ada Lovelace | persistent agent ops | ", "console.changed | Bob | persistent agent bob | "}) {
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

// An agent's Slack bot is made and removed on its page, once the org has a Slack app of its own to make
// bots with, and goes when the agent does.
func TestAPersistentAgentsSlackBotIsMadeAndRemovedInTheConsole(t *testing.T) {
	l, _, fs, laptop, _ := staffedLab(t)
	slackOf := func(a consoleAgent) extension.AgentSource {
		t.Helper()
		if len(a.Sources) != 1 || a.Sources[0].Kind != slack.Name {
			t.Fatalf("%s's sources: %+v, want Slack", a.Name, a.Sources)
		}
		return a.Sources[0]
	}
	if s := slackOf(consoleAgents(t, l.ada)["ops"]); s.Ready || s.Setup != "cdrop slack setup" || len(s.Apps) != 0 {
		t.Fatalf("before the org has an app of its own: %+v, want the command that gives it one", s)
	}
	if code := l.ada.call("POST", "agents/ops/apps/slack?org=lab", true, nil, nil); code != http.StatusBadRequest {
		t.Fatalf("a bot with no app to make it with: %d, want it refused", code)
	}
	if code := l.ada.call("POST", "connections/slack/setup?org=lab", true, map[string]any{"values": map[string]string{"name": "Lab Agents", "refresh_token": "xoxe-refresh-1"}}, nil); code != http.StatusOK {
		t.Fatalf("setting Slack up: %d", code)
	}
	if code := l.bob.call("POST", "agents/ops/apps/slack?org=lab", true, nil, nil); code != http.StatusForbidden {
		t.Fatalf("a member making the org's agent a bot: %d, want it refused", code)
	}
	made := len(fs.called("apps.manifest.create"))
	if code := l.ada.call("POST", "agents/ops/apps/slack?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("making ops a bot: %d", code)
	}
	s := slackOf(consoleAgents(t, l.ada)["ops"])
	if !s.Ready || len(s.Apps) != 1 || s.Apps[0].Name != "ops" || s.Apps[0].Installed || approvalOf(t, s.Apps[0].InstallURL).Query().Get("client_id") != "own-cid" {
		t.Fatalf("ops's bot: %+v, want one named for it, waiting to be approved in Slack", s)
	}
	if got := len(fs.called("apps.manifest.create")); got != made+1 {
		t.Fatalf("Slack made %d apps for it, want 1", got-made)
	}
	if s := slackOf(consoleAgents(t, l.ada)["bob"]); len(s.Apps) != 0 {
		t.Fatalf("bob has ops's bot: %+v", s)
	}
	// A bot is removed by its name: another the agent was given at a terminal stays, and so does one
	// that is another agent's.
	ctx := context.Background()
	for name, agent := range map[string]string{"Deployer": "ops", "Scout": "bob"} {
		if err := laptop.Post(ctx, "slack/bots", slack.BotsRequest{Op: "create", Name: name, Persistent: agent}, nil); err != nil {
			t.Fatalf("making %s the bot %s at a terminal: %v", agent, name, err)
		}
	}
	if code := l.ada.call("DELETE", "agents/ops/apps/slack/Scout?org=lab", true, nil, nil); code != http.StatusNotFound {
		t.Fatalf("removing bob's bot from ops's page: %d, want it refused", code)
	}
	if code := l.ada.call("DELETE", "agents/ops/apps/slack/ops?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("removing the bot ops: %d", code)
	}
	if s := slackOf(consoleAgents(t, l.ada)["ops"]); len(s.Apps) != 1 || s.Apps[0].Name != "Deployer" {
		t.Fatalf("after removing the bot ops, the agent has %+v, want Deployer left", s.Apps)
	}
	if gone := fs.called("apps.manifest.delete"); len(gone) != 1 {
		t.Fatalf("Slack was asked to delete %d apps, want the one bot", len(gone))
	}
	// The name is the bot's name and nothing else: a bot called what Slack calls another bot's app is
	// the one removed, and that other bot stays.
	var bots slack.BotsResult
	if err := laptop.Post(ctx, "slack/bots", slack.BotsRequest{Op: "list"}, &bots); err != nil {
		t.Fatal(err)
	}
	deployer := bots.Bots[slices.IndexFunc(bots.Bots, func(b slack.BotView) bool { return b.Name == "Deployer" })].AppID
	if err := laptop.Post(ctx, "slack/bots", slack.BotsRequest{Op: "create", Name: deployer, Persistent: "ops"}, nil); err != nil {
		t.Fatalf("making ops a bot named %s: %v", deployer, err)
	}
	if code := l.ada.call("DELETE", "agents/ops/apps/slack/"+deployer+"?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("removing the bot named %s: %d", deployer, code)
	}
	if s := slackOf(consoleAgents(t, l.ada)["ops"]); len(s.Apps) != 1 || s.Apps[0].Name != "Deployer" {
		t.Fatalf("after removing the bot named %s, the agent has %+v, want Deployer left", deployer, s.Apps)
	}
	// Removing the agent deletes the bots it has left from Slack, and no other agent's.
	if code := l.ada.call("DELETE", "agents/ops?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("removing ops: %d", code)
	}
	if gone := fs.called("apps.manifest.delete"); len(gone) != 3 {
		t.Fatalf("Slack was asked to delete %d apps, want the three bots ops had", len(gone))
	}
	if s := slackOf(consoleAgents(t, l.ada)["bob"]); len(s.Apps) != 1 || s.Apps[0].Name != "Scout" {
		t.Fatalf("after ops is removed, bob has %+v, want his bot Scout", s.Apps)
	}
}

// An agent's Slack tab says whether people reach it there at all, and whether it hears what people say in
// its channels without tagging anyone, with what is missing first: the org connected to Slack, then auto
// mode, which a machine turns on, then a model on the server to tell what is the agent's business.
func TestAPersistentAgentsSlackTabSaysWhetherItHearsWhatNobodyTagged(t *testing.T) {
	l, ext, _, laptop, _ := staffedLab(t)
	slackOf := func() extension.AgentSource {
		t.Helper()
		a := consoleAgents(t, l.bob)["ops"]
		if len(a.Sources) != 1 || a.Sources[0].Kind != slack.Name {
			t.Fatalf("ops's sources: %+v, want Slack", a.Sources)
		}
		return a.Sources[0]
	}
	if s := slackOf(); s.Connected || s.Overhears || s.OverhearOff != "Slack Not Connected" || s.OverhearSetup != "" {
		t.Fatalf("before Slack is connected: %+v, want it said that nobody reaches the agent there", s)
	}
	if err := ext.Connect(slack.Workspace{Org: "lab", TeamID: "T1", TeamName: "Acme", BotUserID: "U0000BOT"}, "xoxb-secret"); err != nil {
		t.Fatal(err)
	}
	if s := slackOf(); !s.Connected || s.Overhears || s.OverhearOff != "Auto Mode Off" || s.OverhearSetup != "cdrop slack mode auto" {
		t.Fatalf("connected, with messages queued: %+v, want the command that turns auto mode on", s)
	}
	slackMode(t, laptop.Client, slack.ModeAuto)
	if s := slackOf(); s.Overhears || s.OverhearOff != "Relevance Model Unavailable" || s.OverhearSetup != "" {
		t.Fatalf("in auto mode with no model: %+v, want it said the server can't tell, and no command", s)
	}
	ext.Relevant = func(context.Context, extension.Listener, string) (bool, string, error) { return true, "", nil }
	if s := slackOf(); !s.Overhears || s.OverhearOff != "" || s.OverhearSetup != "" {
		t.Fatalf("in auto mode with a model: %+v, want it heard", s)
	}
}

// An agent with an installed bot of its own hears what nobody tagged wherever the bot was invited, so its
// Slack tab says so with the org's app not installed and not in auto mode: only a model is needed.
func TestAnAgentWithItsOwnBotHearsWhatNobodyTaggedWithoutTheOrgsApp(t *testing.T) {
	l, ext, _, _, _ := staffedLab(t)
	if code := l.ada.call("POST", "connections/slack/setup?org=lab", true, map[string]any{"values": map[string]string{"name": "Lab Agents", "refresh_token": "xoxe-refresh-1"}}, nil); code != http.StatusOK {
		t.Fatalf("setting Slack up: %d", code)
	}
	if code := l.ada.call("POST", "agents/ops/apps/slack?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("making ops a bot: %d", code)
	}
	slackOf := func() extension.AgentSource {
		t.Helper()
		return consoleAgents(t, l.ada)["ops"].Sources[0]
	}
	s := slackOf()
	if s.Connected || s.Overhears || s.OverhearOff != "Slack Not Connected" {
		t.Fatalf("with its bot not installed yet: %+v, want it heard by nothing", s)
	}
	u, _ := url.Parse(s.Apps[0].InstallURL)
	if code, page := get(t, l.srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
		t.Fatalf("install %d: %s", code, page)
	}
	if s := slackOf(); s.Connected || s.Overhears || s.OverhearOff != "Relevance Model Unavailable" || s.OverhearSetup != "" {
		t.Fatalf("its bot installed, with no model: %+v, want only the model said to be missing", s)
	}
	ext.Relevant = func(context.Context, extension.Listener, string) (bool, string, error) { return true, "", nil }
	if s := slackOf(); s.Connected || !s.Overhears || s.OverhearOff != "" {
		t.Fatalf("its bot installed, with a model: %+v, want it heard without the org's app or auto mode", s)
	}
}

// Who starts agents on a machine is that machine's to say, from its own terminal, so the console only
// shows it: every machine in the org, whether the agent was given it, whether it lets the agent in, and
// the folders it starts agents in there, which the machine says when asked. A machine that lets its
// owner's machines lets its owner's own agent, and nobody else's; persistent agents' own are not listed.
func TestTheConsoleShowsWhereAPersistentAgentStartsAgents(t *testing.T) {
	l, _, _, laptop, _ := staffedLab(t)
	ctx, cancel := context.WithCancel(context.Background())
	var list persistent.List
	if err := laptop.Post(ctx, "agents/list", struct{}{}, &list); err != nil {
		t.Fatal(err)
	}
	opsID := list.Agents[slices.IndexFunc(list.Agents, func(a persistent.Status) bool { return a.Name == "ops" })].Agent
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
	machines := func(name string) map[string]extensions.AgentMachine {
		t.Helper()
		var list []extensions.AgentMachine
		if code := l.ada.call("GET", "agents/"+name+"/machines?org=lab", true, nil, &list); code != http.StatusOK {
			t.Fatalf("the machines of %s: %d", name, code)
		}
		out := map[string]extensions.AgentMachine{}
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
			t.Fatalf("a persistent agent's own machine is listed: %v", ops)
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

// A person messages a persistent agent from its page in the console, as they would on Slack, and its answer
// is in its conversation. One that hears only from its person takes no message from anyone else there.
func TestAPersistentAgentIsMessagedFromTheConsoleByWhoeverItHearsFrom(t *testing.T) {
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
	waitFor(t, "ops to answer Bob", func() bool { return handledOnce(laptop.Client, persistent.Machine("ops"), "what is deploying?") })
	waitFor(t, "bob to answer Bob", func() bool { return handledOnce(desk.Client, persistent.Machine("bob"), "summarize my day") })
	res, err := desk.Read(context.Background(), persistent.Machine("bob"), pool.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range res.Entries {
		if strings.Contains(e.Text, "what is Bob doing?") {
			t.Fatalf("Bob's own agent was given Ada's message: %q", e.Text)
		}
	}
}

// A persistent agent made in the console, where the org can make bots, gets one of its own named for it,
// as `agent create` gives one: people give it a channel by inviting the bot there. Slack refusing to make
// the bot leaves the agent made all the same, with none.
func TestAnAgentMadeInTheConsoleGetsItsOwnBot(t *testing.T) {
	l, _, fs, _, _ := staffedLab(t)
	if code := l.ada.call("POST", "connections/slack/setup?org=lab", true, map[string]any{"values": map[string]string{"name": "Lab Agents", "refresh_token": "xoxe-refresh-1"}}, nil); code != http.StatusOK {
		t.Fatalf("setting Slack up: %d", code)
	}
	apps := func(name string) []extension.App {
		t.Helper()
		a := consoleAgents(t, l.ada)[name]
		if len(a.Sources) != 1 || a.Sources[0].Kind != slack.Name {
			t.Fatalf("%s's sources: %+v, want Slack", name, a.Sources)
		}
		return a.Sources[0].Apps
	}
	if code := l.ada.call("POST", "agents?org=lab", true, persistent.Settings{Name: "triage", Key: "sk-ant-right"}, nil); code != http.StatusCreated {
		t.Fatalf("making triage: %d", code)
	}
	if got := apps("triage"); len(got) != 1 || got[0].Name != "triage" || got[0].Installed || approvalOf(t, got[0].InstallURL).Query().Get("client_id") != "own-cid" {
		t.Fatalf("triage's bots: %+v, want one named for it, waiting to be approved in Slack", got)
	}

	fs.mu.Lock()
	fs.revoked, fs.spent = "xoxe.xoxp-rotated", true
	fs.mu.Unlock()
	if code := l.ada.call("POST", "agents?org=lab", true, persistent.Settings{Name: "scout", Key: "sk-ant-right"}, nil); code != http.StatusCreated {
		t.Fatalf("making scout with Slack refusing apps: %d, want it made", code)
	}
	if got := apps("scout"); len(got) != 0 {
		t.Fatalf("scout's bots: %+v, want none: Slack made it none", got)
	}
}
