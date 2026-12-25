package discord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/extensions/slack"
	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/orgserver"
	"contextdrop.dev/context-drop/internal/orgserver/orgtest"
	"contextdrop.dev/context-drop/internal/pool"
)

const channelID = "123456789012345678"

type post struct {
	App       string `json:"-"`
	Content   string
	Reference struct {
		Channel string `json:"channel_id"`
		Message string `json:"message_id"`
		Strict  bool   `json:"fail_if_not_exists"`
	} `json:"message_reference"`
	Mentions struct {
		Parse   []string
		Replied *bool `json:"replied_user"`
	} `json:"allowed_mentions"`
}

func mockDiscord(t *testing.T) (*Ext, <-chan post) {
	t.Helper()
	posts := make(chan post, 16)
	var seq atomic.Int64
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth2/token" {
			if r.Method != "POST" || !slices.Contains([]string{"test-code", "second", "identity"}, r.FormValue("code")) || r.FormValue("client_id") != "11" || r.FormValue("client_secret") != "fake-secret" || !strings.HasSuffix(r.FormValue("redirect_uri"), callback) || r.Header.Get("Authorization") != "" {
				t.Error("incorrect Discord code exchange")
			}
			if r.FormValue("code") == "second" {
				fmt.Fprint(w, `{"guild":{"id":"77","name":"Developers"}}`)
				return
			}
			if r.FormValue("code") == "identity" {
				fmt.Fprint(w, `{"access_token":"personal-proof"}`)
				return
			}
			fmt.Fprint(w, `{"guild":{"id":"22","name":"Studio"},"access_token":"discard-me"}`)
			return
		}
		app := "11"
		switch r.Header.Get("Authorization") {
		case "Bot fake-token":
		case "Bot studio":
			app = "12"
		case "Bot bob":
			app = "13"
		case "Bearer personal-proof":
			if r.URL.Path != "/users/@me" {
				t.Error("unexpected identity request")
			}
			fmt.Fprint(w, `{"id":"33"}`)
			return
		default:
			t.Error("missing bot authentication")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /users/@me":
			fmt.Fprintf(w, `{"id":"%s","bot":true}`, app)
		case "GET /guilds/77/channels":
			fmt.Fprint(w, `[{"id":"78","type":0}]`)
		case "GET /channels/91":
			fmt.Fprint(w, `{"id":"91","type":1,"recipients":[{"id":"33"}]}`)
		case "GET /channels/92":
			fmt.Fprint(w, `{"id":"92","type":3,"recipients":[{"id":"33"}]}`)
		case "GET /guilds/22/threads/active":
			fmt.Fprint(w, `{"threads":[{"id":"88","name":"Intro v7","type":11,"parent_id":"40"},{"id":"89","type":12,"parent_id":"40"}]}`)
		case "GET /guilds/22/channels":
			fmt.Fprint(w, `[{"id":"`+channelID+`","type":0},{"id":"45","type":2},{"id":"46","type":0}]`)
		case "POST /channels/" + channelID + "/messages", "POST /channels/78/messages", "POST /channels/91/messages":
			var p post
			if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
				t.Error(err)
			}
			if p.Mentions.Parse == nil || len(p.Mentions.Parse) != 0 || p.Mentions.Replied == nil || *p.Mentions.Replied {
				t.Error("Discord pings not suppressed")
			}
			p.App = app
			posts <- p
			fmt.Fprintf(w, `{"id":"%d"}`, 100+seq.Add(1))
		default:
			t.Errorf("unexpected Discord call %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	return &Ext{app: "11", secret: "fake-secret", token: "fake-token", api: api.URL}, posts
}

func enable(t *testing.T, e *Ext) {
	t.Helper()
	if err := e.FinishConnect(httptest.NewRequest("GET", callback, nil), "acme", "owner", "test-code"); err != nil {
		t.Fatal(err)
	}
	if err := e.SetupForm(t.Context(), "acme", "owner", map[string]string{"guild": "22", "channels": channelID, "users": "33"}); err != nil {
		t.Fatal(err)
	}
}

func TestConsoleInstallAndDisconnect(t *testing.T) {
	e, _ := mockDiscord(t)
	l := orgtest.NewLab(t, e)
	if code, _ := orgtest.ClickConnect(t, l.Bob, "lab", Name); code != 403 {
		t.Fatalf("member connect: %d", code)
	}
	code, at := orgtest.ClickConnect(t, l.Ada, "lab", Name)
	if code != 200 || at.Host != "discord.com" || at.Query().Get("scope") != "bot" || at.Query().Get("permissions") != "274877975552" || at.Query().Get("redirect_uri") != l.Srv.URL+callback {
		t.Fatalf("connect: %d %s", code, at)
	}
	end := orgtest.ProviderReturns(t, l.Ada, l.Srv.URL+callback, url.Values{"code": {"test-code"}, "state": {at.Query().Get("state")}, "guild_id": {"999"}})
	if end.Fragment != "connections/discord=connected" {
		t.Fatalf("callback: %s", end)
	}
	s := orgtest.Integration(t, l.Ada, "lab", Name)
	if !s.Connected || !s.FrontPicker || len(s.Form) != 5 || s.Form[1].Value != "server" || s.Form[4].Value != "save" || !strings.Contains(s.Detail, "Studio (22)") {
		t.Fatalf("install: %+v", s)
	}
	if err := e.FinishConnect(httptest.NewRequest("GET", callback, nil), "acme", "other", "test-code"); !errors.Is(err, extensionapi.ErrTaken) {
		t.Fatalf("second org claimed guild: %v", err)
	}
	c := extensionapi.NewCaller("lab", "desk", "", nil)
	if _, err := e.Send(t.Context(), c, prefix+channelID, "early", "agent", ""); err == nil {
		t.Fatal("sent before granting access")
	}
	setup := func(b *orgtest.Browser, channels, users string) int {
		return b.Call("POST", "connections/discord/setup?org=lab", true, map[string]any{"values": map[string]string{"guild": "22", "channels": channels, "users": users}}, nil)
	}
	if setup(l.Bob, channelID, "33") != 403 || setup(l.Ada, "999", "33") != 400 || setup(l.Ada, "45", "33") != 400 || setup(l.Ada, channelID, "*") != 400 || setup(l.Ada, channelID, "33, 34") != 200 {
		t.Fatal("unexpected access validation")
	}
	for _, pause := range []struct{ channels, users string }{{channelID, " "}, {"", "33"}} {
		if _, err := e.Send(t.Context(), c, prefix+channelID, "before pause", "agent", "desk/cc-00000001"); err != nil {
			t.Fatal(err)
		}
		if setup(l.Ada, pause.channels, pause.users) != 200 {
			t.Fatal("failed to clear access")
		}
		if _, err := e.Send(t.Context(), c, prefix+channelID, "paused", "agent", ""); err == nil {
			t.Fatal("sent while paused")
		}
		st, err := e.get("lab")
		if err != nil || st.Guilds[0].enabled() || len(st.Guilds[0].Routes) != 0 || !e.Summary(t.Context(), "lab").Connected {
			t.Fatalf("pausing should preserve the install and clear routes: %+v %v", st, err)
		}
		if setup(l.Ada, channelID, "33") != 200 {
			t.Fatal("failed to resume messaging")
		}
	}
	if !e.ownsGuild("lab", "22") || e.ownsGuild("lab", "999") {
		t.Fatal("used callback guild hint instead of the grant")
	}
	var raw json.RawMessage
	if _, err := l.Server.Store().GetExtension(Name, "lab", &raw); err != nil || strings.Contains(string(raw), "discard-me") || strings.Contains(string(raw), "fake-") {
		t.Fatalf("install stored secrets or failed to load: %v", err)
	}
	if l.Bob.Call("DELETE", "connections/discord?org=lab", true, nil, nil) != 403 || l.Ada.Call("DELETE", "connections/discord?org=lab", true, nil, nil) != 204 {
		t.Fatal("disconnect was not owner-only")
	}
	if e.Summary(t.Context(), "lab").Connected || e.ownsGuild("lab", "22") {
		t.Fatal("still connected")
	}
	enable(t, e) // another org can now connect
}

func machine() *orgtest.FakeMachine {
	return &orgtest.FakeMachine{Name: "desk", AgentList: []pool.Agent{orgtest.Agent("desk", "cc-00000001", "/work", "main", "", "2026-11-17T10:00:00Z")}}
}

func TestWithAnotherMessagingSource(t *testing.T) {
	e, _ := mockDiscord(t)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/conversations.list") {
			t.Errorf("unexpected Slack request: %s", r.URL.Path)
		}
		fmt.Fprint(w, `{"ok":true,"channels":[{"id":"C0000DEP","name":"design"}]}`)
	}))
	t.Cleanup(api.Close)
	other := &slack.Ext{API: api.URL}
	orgtest.NewOrg(t, e, other)
	ctx := t.Context()
	enable(t, e)
	if _, err := e.host.Places(ctx, "", "acme", []string{"#team"}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "slack") {
		t.Fatalf("default channel must resolve on Slack: %v", err)
	}
	if err := other.Connect(slack.Workspace{Org: "acme", TeamID: "T1", TeamName: "Acme", BotUserID: "U0000BOT"}, "fake-token"); err != nil {
		t.Fatal(err)
	}
	names := []string{"#design", prefix + channelID}
	want := []string{"C0000DEP", channelID}
	for range 2 {
		ids, err := e.host.Places(ctx, "", "acme", names)
		if err != nil || !slices.Equal(ids, want) {
			t.Errorf("mixed channels %v: got %v, %v; want %v", names, ids, err, want)
		}
		slices.Reverse(names)
		slices.Reverse(want)
	}
}

func TestStandaloneCodingSessionAndCatalog(t *testing.T) {
	e, posts := mockDiscord(t)
	o := orgtest.NewOrg(t, e)
	desk := machine()
	c := o.Join(desk)
	ctx := t.Context()
	visible := func() bool {
		var cat orgserver.ExtensionCatalog
		if err := c.Post(ctx, "extensions/catalog", struct{}{}, &cat); err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(cat.SendTargets, func(s extensionapi.SendTargetInfo) bool { return s.Name == Name })
	}
	if visible() {
		t.Fatal("advertised before install")
	}
	enable(t, e)
	if !visible() {
		t.Fatal("missing Discord send wording")
	}
	if ids, err := e.host.Places(ctx, Name, "acme", []string{prefix + channelID}); err != nil || len(ids) != 1 || ids[0] != channelID {
		t.Fatalf("explicit source: %v, %v", ids, err)
	}
	var status extensionapi.CommandResponse
	if err := c.Post(ctx, "extensions/discord/command", map[string]any{"command": []string{"status"}}, &status); err != nil || !status.Done || !strings.Contains(status.Steps[0].Text, prefix+channelID) {
		t.Fatalf("status: %+v %v", status, err)
	}
	res, err := c.Send(ctx, pool.SendRequest{Agent: "cc-00000001", To: prefix + channelID, Text: "@everyone preview?"})
	if err != nil || len(res.Results) != 1 || res.Results[0].ID != target(channelID, "101") {
		t.Fatalf("send: %+v %v", res, err)
	}
	if p := <-posts; p.Reference.Message != "" || !strings.Contains(p.Content, "preview?") {
		t.Fatalf("unexpected post: %+v", p)
	}
	// A repeated save of the same policy must preserve this post's route.
	if err := e.SetupForm(ctx, "acme", "owner", map[string]string{"guild": "22", "bot": "server", "channels": channelID, "users": "33", "action": "save"}); err != nil {
		t.Fatal(err)
	}
	// A different replica can route the reply from the shared store.
	other := &Ext{app: e.app, host: e.host}
	reply := incoming("301", "101")
	other.deliver(ctx, reply)
	e.deliver(ctx, reply)
	got := desk.Heard("cc-00000001", target(channelID, "301"))
	if len(got) != 1 || got[0].Origin == nil || got[0].Origin.Requester != "" || !strings.Contains(got[0].Text, "send") {
		t.Fatalf("reply: %+v", got)
	}
	for _, change := range []func(*message){
		func(m *message) { m.Guild = "77" }, func(m *message) { m.Channel = "46" }, func(m *message) { m.Author.ID = "55" },
		func(m *message) { m.Reference.Channel = "46" }, func(m *message) { m.Reference.Guild = "77" }, func(m *message) { m.Reference.Message = "999" },
	} {
		m := incoming("302", "101")
		change(&m)
		e.deliver(ctx, m)
	}
	if desk.SentCount() != 1 {
		t.Fatal("unauthorized reply delivered")
	}
	if _, err := e.Disconnect(ctx, "acme"); err != nil || visible() {
		t.Fatalf("disconnect: %v", err)
	}
	enable(t, e)
	e.deliver(ctx, incoming("303", "101"))
	if desk.SentCount() != 1 {
		t.Fatal("old reply address survived disconnect")
	}
}

func incoming(event, parent string) message {
	m := message{ID: event, Content: "<@11> show the preview", Guild: "22", Channel: channelID, Author: user{ID: "33"}, Mentions: []user{{ID: "11"}}}
	if parent != "" {
		m.Type = 19
		m.Reference = &reference{Guild: m.Guild, Channel: m.Channel, Message: parent}
	}
	return m
}

func TestFirstPostToExplicitChannel(t *testing.T) {
	for _, ch := range []string{prefix + channelID, channelID} {
		t.Run(ch, func(t *testing.T) {
			e, _ := mockDiscord(t)
			agents := orgtest.NewAgents(t, postTool, "")
			o := orgtest.NewOrg(t, e, agents)
			enable(t, e)
			c := o.Join(machine())
			ctx := t.Context()
			var st hires.Status
			if err := c.Post(ctx, "agents/create", hires.Settings{Name: "studio", Key: "sk-ant-right", Front: new(true), Channels: []string{ch}, Allow: []string{postTool}}, &st); err != nil {
				t.Fatal(err)
			}
			orgtest.WaitFor(t, "agent", func() bool { return e.host.AsApp("acme", st.Agent) })
			if err := e.SetupForm(ctx, "acme", "owner", map[string]string{"guild": "22", "bot": "front", "channels": channelID, "users": "33"}); err != nil {
				t.Fatal(err)
			}
			caller := extensionapi.NewCaller("acme", "agent-studio", "", nil)
			caller.ReplyTo = st.Agent
			if _, err := e.Send(ctx, caller, prefix+channelID, "hello", "studio", st.Agent); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestNumericChannelReachesOrgFrontAndAnswersInContext(t *testing.T) {
	e, posts := mockDiscord(t)
	agents := orgtest.NewAgents(t, postTool, "")
	o := orgtest.NewOrg(t, e, agents)
	enable(t, e)
	c := o.Join(machine())
	ctx := t.Context()
	var st hires.Status
	if err := c.Post(ctx, "agents/create", hires.Settings{Name: "studio", Key: "sk-ant-right", Front: new(true), Allow: []string{postTool}}, &st); err != nil {
		t.Fatal(err)
	}
	orgtest.WaitFor(t, "front agent", func() bool {
		return slices.ContainsFunc(o.Server.Agents("acme"), func(a pool.Agent) bool { return a.ID == st.Agent && a.Status != pool.StatusOffline })
	})
	if got, ok := agents.Front("acme", extensionapi.Sender{Channel: channelID}); !ok || got != st.Agent {
		t.Fatalf("front: %q %v", got, ok)
	}
	if err := e.SetupForm(ctx, "acme", "owner", map[string]string{"guild": "22", "bot": "front", "channels": channelID, "users": "33"}); err != nil {
		t.Fatal(err)
	}
	e.deliver(ctx, incoming("401", ""))
	select {
	case p := <-posts:
		if p.Reference.Message != "401" || p.Reference.Channel != channelID || !p.Reference.Strict || !strings.Contains(p.Content, "show the preview") {
			t.Fatalf("native reply: %+v", p)
		}
	case <-time.After(6 * time.Second):
		t.Fatalf("no front response, turns: %+v", orgtest.FakeWorkerOf(t, agents).Given())
	}
	orgtest.WaitFor(t, "hire reply address", func() bool {
		s, _ := e.get("acme")
		return len(s.Guilds[0].Routes) == 1 && s.Guilds[0].Routes[0].Agent == st.Agent
	})
	e.deliver(ctx, incoming("402", "999"))
	e.deliver(ctx, incoming("403", "101"))
	select {
	case p := <-posts:
		if p.Reference.Message != "403" {
			t.Fatalf("reply: %+v", p)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("no followup reply")
	}
}

func waitForAgent(t *testing.T, l orgtest.Lab, id string) {
	t.Helper()
	orgtest.WaitFor(t, "active agent "+id, func() bool {
		return slices.ContainsFunc(l.Server.Agents(l.Name), func(a pool.Agent) bool {
			return a.ID == id && a.Status != pool.StatusOffline
		})
	})
}

// The test worker interprets "tell" and "post in" as tool calls. Both
// messages travel through the host, including the editing session's reply.
func TestTeamAgentCoordinatesASharedSession(t *testing.T) {
	ctx := t.Context()
	e, posts := mockDiscord(t)
	agents := orgtest.NewAgents(t, postTool, "")
	l := orgtest.NewLab(t, e, agents)
	desk := machine()
	c := l.Add(l.Invite(l.Ada), desk, "org")
	installGuild(t, l, "test-code")
	policy(t, l, "22", "server", channelID, "33", "save", 200)
	var a hires.Status
	spec := hires.Settings{
		Name: "editor", Key: "sk-ant-right", People: hires.PeopleOrg, Machines: []string{"desk"},
		Allow: []string{postTool, "list_machines", "list_agents", "message_agent"},
	}
	if code := l.Ada.Call("POST", "agents?org=lab", true, spec, &a); code != 201 {
		t.Fatal(code)
	}
	waitForAgent(t, l, a.Agent)
	policy(t, l, "22", "agent:"+a.Agent, channelID, "33", "save", 200)

	m := incoming("611", "")
	m.Content = "<@11> tell desk/cc-00000001: Is the cut ready?"
	e.deliver(ctx, m)
	orgtest.WaitFor(t, "a question at the editing desk", func() bool { return desk.SentCount() > 0 })
	heard := desk.Heard("cc-00000001", "Is the cut ready?")
	if len(heard) != 1 || heard[0].ReplyTo != a.Agent {
		t.Fatalf("unexpected handoff %+v", heard)
	}
	const result = "Cut-07.mp4 is ready"
	text := "post in " + target(channelID, m.ID) + ": " + result
	if _, err := c.Send(ctx, pool.SendRequest{
		Agent: "cc-00000001", Target: pool.Selector{ID: heard[0].ReplyTo}, Text: text,
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-posts:
		if p.Reference.Channel != m.Channel || p.Reference.Message != m.ID || !p.Reference.Strict || !strings.Contains(p.Content, result) {
			t.Fatalf("unexpected reply %+v", p)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("the reply did not return to the Discord request")
	}
}

type countedHost struct {
	extensionapi.Host
	messages []string
}

func (h *countedHost) Deliver(ctx context.Context, org, agent, text, from string) *extensionapi.Error {
	h.messages = append(h.messages, extensionapi.MessageOf(ctx))
	return h.Host.Deliver(ctx, org, agent, text, from)
}

// One message can mention several bots, and is counted once however many hear it.
func TestEveryBotNamesTheMessageAlike(t *testing.T) {
	e, _ := mockDiscord(t)
	l := orgtest.NewLab(t, e, orgtest.NewAgents(t, postTool, ""))
	installGuild(t, l, "test-code")
	policy(t, l, "22", "", channelID, "33", "", 200)
	var bots []*Ext
	for name, app := range map[string]string{"studio": "12", "bob": "13"} {
		bot := agentBot(t, l, e, name, app, false)
		policy(t, l, "22", app, channelID, "33", "", 200)
		bots = append(bots, bot)
	}
	counted := &countedHost{Host: e.host}
	for _, bot := range bots {
		bot.host = counted
		bot.deliver(t.Context(), mention(bot.app, "22", channelID, "700"))
	}
	if want := target(channelID, "700"); !slices.Equal(counted.messages, []string{want, want}) {
		t.Fatalf("heard as %v, want %s twice", counted.messages, want)
	}
}

type failingRelease struct {
	extensionapi.Host
}

func (f failingRelease) Release(string, string, string) error {
	return errors.New("release unavailable")
}

func TestRetryInterruptedDisconnect(t *testing.T) {
	e, _ := mockDiscord(t)
	orgtest.NewOrg(t, e)
	enable(t, e)
	h := e.host
	e.host = failingRelease{h}
	if _, err := e.Disconnect(t.Context(), "acme"); err == nil {
		t.Fatal("release failure ignored")
	}
	e.host = h
	if !e.ownsGuild("acme", "22") || e.Summary(t.Context(), "acme").Connected {
		t.Fatal("failed disconnect left active routes")
	}
	if _, err := e.Disconnect(t.Context(), "acme"); err != nil || e.ownsGuild("acme", "22") {
		t.Fatal("retry did not finish release", err)
	}
}

func TestOwnerOnlyFrontDoesNotAcceptGuildWithWildcard(t *testing.T) {
	e, _ := mockDiscord(t)
	agents := orgtest.NewAgents(t, postTool, "")
	o := orgtest.NewOrg(t, e, agents)
	enable(t, e)
	c := o.Join(machine())
	ctx := t.Context()
	var st hires.Status
	if err := c.Post(ctx, "agents/create", hires.Settings{Name: "studio", Key: "sk-ant-right", Front: new(true), Channels: []string{"*"}, Allow: []string{postTool}}, &st); err != nil {
		t.Fatal(err)
	}
	if err := c.Post(ctx, "agents/edit", hires.Settings{Name: "studio", People: hires.PeopleOwner}, nil); err != nil {
		t.Fatal(err)
	}
	orgtest.WaitFor(t, "front agent", func() bool { return e.host.AsApp("acme", st.Agent) })
	form := map[string]string{"guild": "22", "channels": channelID, "users": "33"}
	for _, bot := range []string{"front", "agent:" + st.Agent} {
		form["bot"] = bot
		if err := e.SetupForm(ctx, "acme", "owner", form); err == nil || !strings.Contains(err.Error(), "explicit channels") {
			t.Fatalf("invalid assignment to %s: %v", bot, err)
		}
	}
	// An already approved front might have changed its channel scope.
	// Delivery must recheck it even when a saved grant exists.
	var saved state
	if err := e.host.Update(ctx, Name, "acme", &saved, func() error {
		saved.guild("22").Grants = []grant{{App: e.app, Agent: st.Agent, Channels: []string{channelID}, Users: []string{"33"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.deliver(ctx, incoming("808", ""))
	if !e.host.Once(Name, "11/808") {
		t.Fatal("unlinked author admitted via wildcard")
	}
}
