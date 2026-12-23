package discord

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/orgserver/orgtest"
)

func installGuild(t *testing.T, l orgtest.Lab, code string) {
	t.Helper()
	status, at := orgtest.ClickConnect(t, l.Ada, l.Name, Name)
	if status != 200 {
		t.Fatalf("connect: %d", status)
	}
	end := orgtest.ProviderReturns(t, l.Ada, l.Srv.URL+callback, url.Values{"state": {at.Query().Get("state")}, "code": {code}})
	if end.Fragment != "connections/discord=connected" {
		t.Fatal(end)
	}
}

func policy(t *testing.T, l orgtest.Lab, guild, bot, channels, users, action string, want int) {
	t.Helper()
	req := map[string]any{"values": map[string]string{"guild": guild, "bot": bot, "channels": channels, "users": users, "action": action}}
	if got := l.Ada.Call("POST", "connections/discord/setup?org=lab", true, req, nil); got != want {
		t.Fatalf("policy %v got %d want %d", req, got, want)
	}
}

func agentBot(t *testing.T, l orgtest.Lab, e *Ext, name, app string, personal bool) *Ext {
	t.Helper()
	owner, spec := l.Ada, hires.Settings{Name: name, Key: "sk-ant-right", Allow: []string{postTool}}
	if !personal {
		spec.People, spec.Front = hires.PeopleOrg, new(true)
	} else {
		owner = l.Bob
		l.Add(l.Invite(l.Bob), machine(), "org")
	}
	var st hires.Status
	if code := owner.Call("POST", "agents?org=lab", true, spec, &st); code != 201 {
		t.Fatalf("create: %d", code)
	}
	bot := &Ext{app: app, token: name, org: l.Name, agent: st.Agent, api: e.api, host: e.host}
	// Simulate operator provisioning once the full session ID is known.
	e.bots = append(e.bots, bot)
	path := "agents/" + name + "/apps/discord?org=lab"
	if personal && l.Ada.Call("POST", path, true, nil, nil) != 403 {
		t.Fatal("org admin bound a member's personal bot")
	}
	if personal {
		if got := owner.Call("POST", path, true, nil, nil); got != 400 {
			t.Fatalf("missing owner machine: %d", got)
		}
		if s, err := e.get(l.Name); err != nil || s.bound(st.Agent) != nil {
			t.Fatalf("invalid binding persisted: %v", err)
		}
		bot.ownerMachine = "desk"
	}
	if code := owner.Call("POST", path, true, nil, nil); code != 200 {
		t.Fatalf("add bot: %d", code)
	}
	waitForAgent(t, l, st.Agent)
	return bot
}

func mention(bot, guild, ch, event string) message {
	m := incoming(event, "")
	m.Content = "<@" + bot + "> preview"
	m.Mentions = []user{{ID: bot, Bot: true}}
	m.Guild, m.Channel = guild, ch
	return m
}

func checkPost(t *testing.T, posts <-chan post, app, event, ch string) {
	t.Helper()
	select {
	case p := <-posts:
		if p.App != app || p.Reference.Message != event || p.Reference.Channel != ch {
			t.Fatalf("misrouted: %+v", p)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("no answer for " + event)
	}
}

func TestRecheckDedicatedBotBeforeGrant(t *testing.T) {
	e, _ := mockDiscord(t)
	l := orgtest.NewLab(t, e, orgtest.NewAgents(t, postTool, ""))
	installGuild(t, l, "test-code")
	policy(t, l, "22", "server", channelID, "33", "", 200)
	agentBot(t, l, e, "studio", "12", false)

	update := hires.Settings{Deny: []string{postTool}}
	if code := l.Ada.Call("PUT", "agents/studio?org=lab", true, update, nil); code != 200 {
		t.Fatalf("turn off Discord posting: %d", code)
	}
	policy(t, l, "22", "12", channelID, "33", "", 403)
	s, err := e.get(l.Name)
	if err != nil || len(s.guild("22").Grants) != 0 {
		t.Fatal("granted a bot after Discord posting was disabled", err)
	}
}

func TestTwoServersOneDedicatedSession(t *testing.T) {
	e, posts := mockDiscord(t)
	agents := orgtest.NewAgents(t, postTool, "")
	l := orgtest.NewLab(t, e, agents)
	ctx := t.Context()
	installGuild(t, l, "test-code")
	installGuild(t, l, "second")
	if err := e.FinishConnect(httptest.NewRequest("GET", callback, nil), "other", "other", "second"); !errors.Is(err, extensionapi.ErrTaken) {
		t.Fatalf("guild stolen: %v", err)
	}
	policy(t, l, "22", "", channelID+",46", "33,44", "", 200)
	policy(t, l, "77", "", "78", "33", "", 200)
	bot := agentBot(t, l, e, "studio", "12", false)
	policy(t, l, "22", "12", "78", "33", "", 400)
	policy(t, l, "22", "12", channelID, "55", "", 400)
	policy(t, l, "22", "12", channelID, "33", "", 200)
	policy(t, l, "22", "front", channelID, "33", "", 400)
	bot.deliver(ctx, mention("12", "77", "78", "600"))
	bot.deliver(ctx, mention("12", "22", "46", "601"))
	nope := mention("12", "22", channelID, "602")
	nope.Author.ID = "44"
	bot.deliver(ctx, nope)
	e.deliver(ctx, mention("11", "22", channelID, "603"))
	bot.deliver(ctx, mention("12", "22", channelID, "604"))
	checkPost(t, posts, "12", "604", channelID)
	policy(t, l, "77", "12", "78", "33", "", 200)
	bot.deliver(ctx, mention("12", "77", "78", "605"))
	checkPost(t, posts, "12", "605", "78")
	turns := orgtest.FakeWorkerOf(t, agents).Given()
	if len(turns) != 2 || turns[0].Agent != turns[1].Agent || !strings.Contains(turns[0].Text, "server 22") || !strings.Contains(turns[1].Text, "server 77") {
		t.Fatalf("unexpected agent turns: %d", len(turns))
	}
	orgtest.WaitFor(t, "reply address", func() bool {
		s, _ := e.get(l.Name)
		return len(s.guild("77").Routes) == 1 && len(s.guild("22").Routes) == 1
	})
	policy(t, l, "22", "12", channelID, "33", "", 200) // re-saving the grant preserves pending replies
	e.deliver(ctx, incoming("606", "101"))             // org bot must not take a dedicated reply
	reply := mention("12", "22", channelID, "607")
	reply.Type = 19
	reply.Reference = &reference{Guild: "22", Channel: channelID, Message: "101"}
	bot.deliver(ctx, reply)
	checkPost(t, posts, "12", "607", channelID)
	policy(t, l, "22", "12", "", "", "revoke", 200)
	caller := extensionapi.NewCaller(l.Name, "agent-studio", "", nil)
	caller.ReplyTo = bot.agent
	if _, err := e.Send(ctx, caller, prefix+channelID, "hello", "studio", bot.agent); err == nil {
		t.Fatal("fell back to org bot")
	}
	mod := extensionapi.NewCaller(l.Name, "", "job", map[string]bool{Name: true})
	mod.OriginMachine = "agent-studio"
	if _, err := e.Send(ctx, mod, prefix+channelID, "hello", "job", ""); err == nil {
		t.Fatal("mod bypassed revoked grant")
	}
	policy(t, l, "22", "", "", "", "revoke", 200)
	if e.ownsGuild("lab", "22") || !e.ownsGuild("lab", "77") {
		t.Fatal("wrong guild released")
	}
	enable(t, e) // the first guild is now another org's
	bot.deliver(ctx, mention("12", "22", channelID, "608"))
	bot.deliver(ctx, mention("12", "77", "78", "609"))
	checkPost(t, posts, "12", "609", "78")
	policy(t, l, "77", "", "78", "44", "", 200)
	policy(t, l, "77", "", "78", "33", "", 200)
	if _, err := e.Send(ctx, caller, prefix+"78", "hello", "studio", bot.agent); err == nil {
		t.Fatal("restored removed grant")
	}
}

type failedDMWrite struct {
	extensionapi.Host
	attempted bool
}

func (h *failedDMWrite) Update(context.Context, string, string, any, func() error) error {
	h.attempted = true
	return errors.New("temporary write error")
}

func TestPersonalOwnerLinkAndPrivateReplies(t *testing.T) {
	e, posts := mockDiscord(t)
	agents := orgtest.NewAgents(t, postTool, "")
	l := orgtest.NewLab(t, e, agents)
	ctx := t.Context()
	installGuild(t, l, "test-code")
	policy(t, l, "22", "", channelID, "33,44", "", 200)
	bot := agentBot(t, l, e, "bob", "13", true)
	studio := agentBot(t, l, e, "studio", "12", false)
	policy(t, l, "22", "12", channelID, "44", "", 200)
	link, err := url.Parse(e.Apps(ctx, l.Name, bot.agent).Apps[0].InstallURL)
	if err != nil {
		t.Fatal(err)
	}
	item := link.Query().Get("item")
	if item == "" {
		t.Fatal("missing link action")
	}
	policy(t, l, "22", "13", channelID, "33,44", "", 409)
	path := "connections/discord/items/" + item + "/connect?org=lab"
	if l.Ada.Call("POST", path, true, nil, nil) != 403 {
		t.Fatal("admin could link Bob's personal account")
	}
	var out struct{ URL string }
	if l.Bob.Call("POST", path, true, nil, &out) != 200 {
		t.Fatal("owner cannot start link")
	}
	u, _ := url.Parse(out.URL)
	if u.Query().Get("scope") != "identify" {
		t.Fatal(u)
	}
	end := orgtest.ProviderReturns(t, l.Bob, l.Srv.URL+callback, url.Values{"state": {u.Query().Get("state")}, "code": {"identity"}})
	if end.Fragment != "hires/bob/messaging/discord=connected" {
		t.Fatal(end)
	}
	if l.Bob.Call("POST", path, true, nil, nil) != 403 {
		t.Fatal("stale link reused")
	}
	dm := mention("13", "", "91", "800")
	dm.Mentions = nil
	bot.deliver(ctx, dm) // no grant yet
	policy(t, l, "22", "13", channelID, "33,44", "", 200)
	wrong := dm
	wrong.Author.ID = "44"
	bot.deliver(ctx, wrong)
	wrong.Guild, wrong.Channel, wrong.Mentions = "22", channelID, []user{{ID: "13"}}
	bot.deliver(ctx, wrong)
	group := dm
	group.Channel = "92"
	bot.deliver(ctx, group)
	// A failed address write must leave this event available for replay.
	failure := &failedDMWrite{Host: bot.host}
	replica := &Ext{app: bot.app, org: bot.org, agent: bot.agent, ownerMachine: bot.ownerMachine, host: failure, api: bot.api, token: bot.token}
	replica.deliver(ctx, dm)
	if !failure.attempted {
		t.Fatal("failed to exercise DM address write")
	}
	dispatchOwnerDM(t, e, bot, dm, posts)
	if st, err := e.get(l.Name); err != nil || len(st.byApp(bot.app).DMs) != 1 {
		t.Fatalf("expected exactly one saved DM after replay: %v", err)
	}
	overlap := mention("13", "22", channelID, "801")
	overlap.Mentions = append(overlap.Mentions, user{ID: "12", Bot: true})
	studio.deliver(ctx, overlap) // this user's grant is only for the personal app
	bot.deliver(ctx, overlap)
	checkPost(t, posts, "13", "801", channelID)
	if turns := orgtest.FakeWorkerOf(t, agents).Given(); len(turns) != 2 {
		t.Fatalf("turns: %d", len(turns))
	}
	caller := extensionapi.NewCaller("lab", "agent-bob", "", nil)
	caller.ReplyTo = bot.agent
	for _, to := range []string{"discord:91", "discord:91/999", "discord:92/800"} {
		if _, err := e.Send(ctx, caller, to, "secret", "bob", bot.agent); err == nil {
			t.Fatal("unexpected DM target " + to)
		}
	}
	var raw json.RawMessage
	if _, err := l.Server.Store().GetExtension(Name, l.Name, &raw); err != nil || strings.Contains(string(raw), "personal-proof") {
		t.Fatal("identity token saved")
	}
	policy(t, l, "22", "13", "", "", "revoke", 200)
	if _, err := e.Send(ctx, caller, "discord:91/800", "secret", "bob", bot.agent); err == nil {
		t.Fatal("DM reply survived grant revocation")
	}
	if s, _ := e.get(l.Name); s.byApp("13").User != "" || len(s.byApp("13").DMs) > 0 {
		t.Fatal("link survived revocation")
	}
	if l.Bob.Call("DELETE", "agents/bob/apps/discord/bob?org=lab", true, nil, nil) != 200 {
		t.Fatal("remove bot failed")
	}
	if s, _ := e.get(l.Name); s.bound(bot.agent) != nil {
		t.Fatal("still bound")
	}
}

func TestRenamedAgentKeepsItsBot(t *testing.T) {
	e, _ := mockDiscord(t)
	l := orgtest.NewLab(t, e, orgtest.NewAgents(t, postTool, ""))
	ctx := t.Context()
	installGuild(t, l, "test-code")
	policy(t, l, "22", "", channelID, "33", "", 200)
	bot := agentBot(t, l, e, "bob", "13", true)
	studio := agentBot(t, l, e, "studio", "12", false)
	bound := func(agent string) string {
		t.Helper()
		st, err := e.get(l.Name)
		if err != nil || st.bound(agent) == nil {
			t.Fatalf("lost the bot of %s: %v", agent, err)
		}
		return st.bound(agent).Name
	}
	// Bob is approving the account link at Discord while the agent is renamed.
	link, _ := url.Parse(e.Apps(ctx, l.Name, bot.agent).Apps[0].InstallURL)
	var out struct{ URL string }
	if code := l.Bob.Call("POST", "connections/discord/items/"+link.Query().Get("item")+"/connect?org=lab", true, nil, &out); code != 200 {
		t.Fatalf("start link: %d", code)
	}
	var renamed map[string]string
	if code := l.Bob.Call("POST", "agents/bob/rename?org=lab", true, map[string]string{"new_name": "helper"}, &renamed); code != 200 || renamed["apps"] != "" {
		t.Fatalf("rename: %d %v", code, renamed)
	}
	if got, other := bound(bot.agent), bound(studio.agent); got != "helper" || other != "studio" {
		t.Fatalf("bots are named %q and %q", got, other)
	}
	u, _ := url.Parse(out.URL)
	end := orgtest.ProviderReturns(t, l.Bob, l.Srv.URL+callback, url.Values{"state": {u.Query().Get("state")}, "code": {"identity"}})
	if end.Fragment != "hires/bob/messaging/discord=connected" { // The console follows an old name to its agent.
		t.Fatal(end)
	}
	policy(t, l, "22", "13", channelID, "33", "", 200)
	// A label that is not one of the agent's names is left alone.
	if err := e.RenameApps(ctx, l.Name, bot.agent, []string{"bob"}, "other"); err != nil || bound(bot.agent) != "helper" {
		t.Fatalf("renamed a bot called %q: %v", bound(bot.agent), err)
	}
	if code := l.Bob.Call("DELETE", "agents/helper/apps/discord/helper?org=lab", true, nil, nil); code != 200 {
		t.Fatalf("remove by the new name: %d", code)
	}
}
