package slack_test

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/extensions/slack"
	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
)

func madeAt(t *testing.T, b *browser, name string) string {
	t.Helper()
	a, ok := consoleAgents(t, b)[name]
	if !ok || a.At.IsZero() {
		t.Fatalf("%s: %+v, want an agent with the time it was made", name, a)
	}
	return a.At.UTC().Format(time.RFC3339Nano)
}

func slackWithBots(t *testing.T, l lab, agents ...string) string {
	t.Helper()
	if code := l.Ada.Call("POST", "connections/slack/setup?org=lab", true, map[string]any{"values": map[string]string{"name": "Lab Agents", "refresh_token": "xoxe-refresh-1"}}, nil); code != http.StatusOK {
		t.Fatalf("setting Slack up: %d", code)
	}
	for _, name := range agents {
		who := l.Ada
		if name == "bob" {
			who = l.Bob
		}
		if code := who.Call("POST", "agents/"+name+"/apps/slack?org=lab", true, nil, nil); code != http.StatusOK {
			t.Fatalf("making %s a bot: %d", name, code)
		}
		u, _ := url.Parse(consoleAgents(t, l.Ada)[name].Sources[0].Apps[0].InstallURL)
		if code, page := get(t, l.Srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
			t.Fatalf("installing %s's bot: %d %s", name, code, page)
		}
	}
	for _, i := range l.State(l.Ada).Integrations {
		if i.Name == slack.Name {
			return i.IconApp
		}
	}
	t.Fatal("the org has no app of its own")
	return ""
}

func TestAnOwnerSetsSlackUpFromTheConsole(t *testing.T) {
	fs := &fakeSlack{}
	api := newFakeSlackServer(t, fs)
	o, p := newAccounts(t, &slack.Ext{API: api})
	laptop := o.Join(&fakeMachine{Name: "laptop"})
	link, err := laptop.WebLogin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	a, _ := signInAs(t, o, p, ada)
	if code := a.Call("POST", "join/"+path.Base(link), true, nil, nil); code != http.StatusOK {
		t.Fatalf("Ada joining acme: %d", code)
	}
	i := integration(t, a, "acme", "slack")
	if i.Connected || i.Connect || len(i.Form) != 2 || i.Form[0].Value != "Drop" || !i.Form[1].Secret || i.FormLink == "" || i.Setup != "cdrop slack setup" {
		t.Fatalf("Slack before: %+v, want a form to fill in, and the command", i)
	}
	if i.Link != "" || i.AppsURL != "" || i.LinkNote != "" {
		t.Fatal("unexpected app links before setup")
	}
	setUp := func(values map[string]string) int {
		return a.Call("POST", "connections/slack/setup?org=acme", true, map[string]any{"values": values}, nil)
	}
	if code := setUp(map[string]string{"name": "Lab Agents", "refresh_token": "xoxe.xoxp-access"}); code != http.StatusBadRequest || len(fs.called("apps.manifest.create")) != 0 {
		t.Fatalf("an access token for the refresh token: %d, want it refused", code)
	}
	if code := setUp(map[string]string{"name": "Lab Agents", "refresh_token": "xoxe-refresh-1"}); code != http.StatusOK {
		t.Fatalf("setting Slack up: %d", code)
	}
	if i = integration(t, a, "acme", "slack"); i.Connected || !i.Connect || i.Detail != "“Lab Agents” not installed yet" || len(i.Form) != 0 {
		t.Fatalf("Slack once set up: %+v, want the org's app to install with a click", i)
	}
	code, at := clickConnect(t, a, "acme", "slack")
	if code != http.StatusOK || at.Host != "slack.com" || at.Query().Get("client_id") != "own-cid" {
		t.Fatalf("Connect: %d %s, want Slack's install page for the org's own app", code, at)
	}
}

func TestAnOwnerInstallsTheOrgsOwnSlackAppFromTheConsole(t *testing.T) {
	fs := &fakeSlack{}
	api := newFakeSlackServer(t, fs)
	o, p := newAccounts(t, &slack.Ext{API: api})
	ctx := context.Background()
	laptop := o.Join(&fakeMachine{Name: "laptop"})
	if err := laptop.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: "Lab Agents"}, nil); err != nil {
		t.Fatal(err)
	}
	link, err := laptop.WebLogin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := signInAs(t, o, p, ada)
	if code := a.Call("POST", "join/"+path.Base(link), true, nil, nil); code != http.StatusOK {
		t.Fatalf("Ada joining acme: %d", code)
	}
	if i := integration(t, a, "acme", "slack"); i.Connected || !i.Connect || i.Detail != "“Lab Agents” not installed yet" || i.SetupNote != "“Lab Agents” isn't installed in a workspace yet." || len(i.Facts) != 0 {
		t.Fatalf("Slack before: %+v", i)
	}
	code, at := clickConnect(t, a, "acme", "slack")
	if code != http.StatusOK || at.Host != "slack.com" || at.Query().Get("client_id") != "own-cid" {
		t.Fatalf("Connect: %d %s, want Slack's install page for the org's own app", code, at)
	}
	end := providerReturns(t, a, o.Srv.URL+"/v1/slack/oauth", url.Values{"code": {"c"}, "state": {at.Query().Get("state")}})
	if end.Fragment != "connections/slack=connected" {
		t.Fatalf("back from Slack at %s", end)
	}
	i := integration(t, a, "acme", "slack")
	if !i.Connected || i.Connect || !strings.HasPrefix(i.Detail, "Acme · “Lab Agents”") {
		t.Fatalf("Slack after: %+v", i)
	}
	if i.LinkText != "Edit App" || i.Link != "https://api.slack.com/apps/A0000001/general" || i.AppsURL != "https://api.slack.com/apps" {
		t.Fatalf("app links: %q %q %q", i.LinkText, i.Link, i.AppsURL)
	}
	if !strings.Contains(i.LinkNote, "Lab Agents") || !strings.Contains(i.LinkNote, "A0000001") || !strings.Contains(i.LinkNote, "collaborator") {
		t.Fatalf("missing app identity or access instructions: %q", i.LinkNote)
	}
	if want := []extensionapi.Fact{{Label: "Workspace", Value: "Acme"}, {Label: "App", Value: "Lab Agents"}, {Label: "Who Reaches Agents", Value: "Anyone in the Workspace"}, {Label: "Messages to Agents", Value: "Queued"}, {Label: "Channel Messages Nobody Tagged", Value: "Not Heard (Auto Mode Off)"}}; !slices.Equal(i.Facts, want) || i.By != "Ada Lovelace" || i.Since.IsZero() || i.Setup != "" {
		t.Fatalf("Slack's facts: %+v by %q since %v setup %q, want %+v by Ada and nothing left to do", i.Facts, i.By, i.Since, i.Setup, want)
	}
	if got := logged(t, a, "acme", evConnected); len(got) != 1 || got[0] != "connection.added | Ada Lovelace | Slack | Acme" {
		t.Fatalf("activity: %q", got)
	}
}

func TestAPersonsMessageCarriesTheOrgsStyle(t *testing.T) {
	o, _, laptop, c := slackOrg(t)
	ctx := context.Background()
	var got pool.StyleResult
	if err := c.Post(ctx, "style", pool.StyleRequest{}, &got); err != nil || got.Text != "" {
		t.Fatalf("an org that hasn't said: %q, %v", got.Text, err)
	}
	long := strings.Repeat("x", pool.StyleMax+1)
	if err := c.Post(ctx, "style", pool.StyleRequest{Text: &long}, nil); err == nil {
		t.Fatal("a machine set a style that is too long")
	}
	out, err := c.Send(ctx, pool.SendRequest{To: "#deploys", Text: "May I ship v2?", Agent: "cc-00000001"})
	if err != nil {
		t.Fatal(err)
	}
	ts := strings.TrimPrefix(out.Results[0].ID, "slack:C0000DEP/")
	reply := func(id, text, at string) pool.LocalSend {
		t.Helper()
		before := laptop.SentCount()
		o.slackEvent(t, id, map[string]any{"type": "message", "user": "U0000ALX", "text": text, "channel": "C0000DEP", "channel_type": "channel", "ts": at, "thread_ts": ts})
		waitFor(t, "the reply to reach the agent", func() bool { return laptop.SentCount() == before+1 })
		laptop.Mu.Lock()
		defer laptop.Mu.Unlock()
		return laptop.Sent[before]
	}
	if got := reply("E1", "yes", "1700000011.000000"); strings.Contains(got.Text, "how to write") || !strings.HasSuffix(got.Text, `"..."`) {
		t.Fatalf("a message in an org that hasn't said: %q", got.Text)
	}

	style := "Two sentences. No headers."
	if err := c.Post(ctx, "style", pool.StyleRequest{Text: &style}, &got); err != nil || got.Text != style {
		t.Fatalf("a machine setting the style: %q, %v", got.Text, err)
	}
	if got := reply("E2", "wait", "1700000012.000000"); !strings.Contains(got.Text, "wait") || !strings.HasSuffix(got.Text, pool.StyleNote(style)) {
		t.Fatalf("a message in an org with a style: %q", got.Text)
	}
}

func TestAHireIsNotToldTheOrgsStyle(t *testing.T) {
	o := staffedOrg(t)
	ops := o.ops(t)
	ctx := context.Background()
	style := "Two sentences. No headers."
	if err := o.c.Post(ctx, "style", pool.StyleRequest{Text: &style}, nil); err != nil {
		t.Fatal(err)
	}
	own := o.ownBot(t, "ops")
	deployer := bots(t, o.c, slack.BotsRequest{Op: "create", Name: "Deployer", Agent: "cc-00000001"}).Bots[0]
	u, _ := url.Parse(deployer.InstallURL)
	if code, page := get(t, o.Srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
		t.Fatalf("install %d: %s", code, page)
	}
	answered := func(text string) {
		t.Helper()
		waitFor(t, "the answer to "+text, func() bool {
			return slices.ContainsFunc(o.posts(), func(p map[string]any) bool { return p["text"] == "you said: "+text })
		})
	}

	o.dm(t, "E1", "through the app", "1700000080.000000")
	answered("through the app")
	o.botEvent(t, own, "own-signing", "E2", map[string]any{"type": "message", "user": "U0000ALX", "text": "through its bot", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000081.000000"})
	answered("through its bot")
	res, err := o.c.Read(ctx, ops, pool.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range res.Entries {
		if strings.Contains(e.Text, pool.StyleNote(style)) {
			t.Fatalf("the hire was told the org's style: %q", e.Text)
		}
	}

	o.botEvent(t, deployer.AppID, "own-signing", "E3", map[string]any{"type": "message", "user": "U0000ALX", "text": "to the deployer", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000082.000000"})
	waitFor(t, "the DM to the agent's bot", func() bool { return o.laptop.SentCount() == 1 })
	o.laptop.Mu.Lock()
	defer o.laptop.Mu.Unlock()
	if got := o.laptop.Sent[0].Text; !strings.Contains(got, "to the deployer") || !strings.HasSuffix(got, pool.StyleNote(style)) {
		t.Fatalf("the agent on the laptop got %q, want the org's style under it", got)
	}
}

func TestAnOwnerGivesAnAgentsPictureToItsOwnSlackBot(t *testing.T) {
	l, _, fs, laptop, _ := staffedLab(t)
	orgApp := slackWithBots(t, l, "ops", "bob")
	made := len(fs.called("apps.icon.set"))
	at := func(b *browser, name string) string { return "?org=lab&at=" + url.QueryEscape(madeAt(t, b, name)) }
	botOf := func(name string) string { return consoleAgents(t, l.Ada)[name].Sources[0].Apps[0].ID }
	opsBot, bobBot := botOf("ops"), botOf("bob")
	give := func(b *browser, agent, app string) (int, string) {
		t.Helper()
		return b.Send("POST", "agents/"+agent+"/photo/slack/"+app+at(b, agent), nil)
	}

	if code, body := give(l.Ada, "ops", opsBot); code != http.StatusNotFound || !strings.Contains(body, "no picture") {
		t.Fatalf("ops's bot before ops has a picture: %d %s", code, body)
	}
	if code, body := l.Ada.Send("PUT", "agents/ops/photo"+at(l.Ada, "ops"), picture(t, "png", 300, 200, color.RGBA{G: 200, A: 255})); code != http.StatusOK {
		t.Fatalf("ops's picture: %d %s", code, body)
	}
	if code, body := l.Bob.Send("PUT", "agents/bob/photo"+at(l.Bob, "bob"), picture(t, "png", 600, 600, color.White)); code != http.StatusOK {
		t.Fatalf("bob's picture: %d %s", code, body)
	}

	for _, c := range []struct {
		what       string
		who        *browser
		agent, app string
		code       int
	}{
		{"a member, his own agent's bot", l.Bob, "bob", bobBot, http.StatusForbidden},
		{"another agent's bot", l.Ada, "ops", bobBot, http.StatusNotFound},
		{"the org's own app", l.Ada, "ops", orgApp, http.StatusNotFound},
		{"an app the org does not have", l.Ada, "ops", "A9999999", http.StatusNotFound},
	} {
		if code, body := give(c.who, c.agent, c.app); code != c.code {
			t.Errorf("%s: %d %s, want %d", c.what, code, body, c.code)
		}
	}
	if code, body := l.Ada.Send("POST", "agents/ops/photo/slack/"+opsBot+"?org=lab&at=2001-01-01T00:00:00Z", nil); code != http.StatusConflict {
		t.Fatalf("a page drawn before ops was made again: %d %s", code, body)
	}
	if n := len(fs.called("apps.icon.set")) - made; n != 0 {
		t.Fatalf("Slack was asked %d times, want nothing refused here to reach it", n)
	}

	fs.mu.Lock()
	fs.iconError = "ratelimited"
	fs.mu.Unlock()
	if code, body := give(l.Ada, "ops", opsBot); code != http.StatusServiceUnavailable || !strings.Contains(body, "try again") {
		t.Fatalf("Slack busy: %d %s, want it said to try again", code, body)
	}
	fs.mu.Lock()
	fs.iconError = ""
	fs.mu.Unlock()
	if code, body := give(l.Ada, "ops", opsBot); code != http.StatusOK {
		t.Fatalf("asking again: %d %s", code, body)
	}
	calls := fs.called("apps.icon.set")[made:]
	if len(calls) != 2 {
		t.Fatalf("Slack was asked %d times, want twice", len(calls))
	}
	f, _ := calls[1]["file"].(fakeFile)
	img, format, err := image.DecodeConfig(bytes.NewReader(f.Data))
	if calls[1]["app_id"] != opsBot || err != nil || format != "png" || img.Width != 512 || img.Height != 512 || f.Type != "image/png" {
		t.Fatalf("Slack was sent %v, a %s %dx%d (%v), want ops's bot given a 512 square PNG", calls[1]["app_id"], format, img.Width, img.Height, err)
	}

	if err := laptop.Post(context.Background(), "slack/bots", slack.BotsRequest{Op: "restart", Name: "ops", Agent: "agent-bob"}, nil); err != nil {
		t.Fatal(err)
	}
	if code, body := give(l.Ada, "ops", opsBot); code != http.StatusNotFound {
		t.Fatalf("a bot given to another agent: %d %s, want it refused", code, body)
	}
	if n := len(fs.called("apps.icon.set")) - made; n != 2 {
		t.Fatalf("Slack was asked %d times, want the bot now Bob's agent's left alone", n)
	}
}

// In an org with an owner, a machine making the org's hire a bot waits for an owner, as any change to the hire
// does, while the link that approves the bot it already has is given for the asking. Someone else's own hire is
// not that machine's to give a bot.
func TestMakingAHiresBotAtATerminalWaitsForAnOwner(t *testing.T) {
	l, _, _, laptop, _ := staffedLab(t)
	ctx := context.Background()
	if code := l.Ada.Call("POST", "connections/slack/setup?org=lab", true, map[string]any{"values": map[string]string{"name": "Lab Agents", "refresh_token": "xoxe-refresh-1"}}, nil); code != http.StatusOK {
		t.Fatalf("setting Slack up: %d", code)
	}
	app := func(c pool.Client, name string) ([]hires.HireApp, error) {
		var out struct{ Apps []hires.HireApp }
		return out.Apps, c.Post(ctx, "agents/app", map[string]string{"name": name}, &out)
	}
	ask, done := asking(t, laptop.Client, func(c pool.Client) error { _, err := app(c, "ops"); return err })
	if code := decide(l.Ada, ask, true); code != http.StatusNoContent {
		t.Fatalf("Ada approving ops's bot: %d", code)
	}
	if err := finished(t, "making ops a bot", done); err != nil {
		t.Fatal(err)
	}
	if s := consoleAgents(t, l.Ada)["ops"].Sources; len(s) != 1 || len(s[0].Apps) != 1 || s[0].Apps[0].Name != "ops" {
		t.Fatalf("ops's bot once approved: %+v", s)
	}
	if got, err := app(laptop.Client, "ops"); err != nil || len(got) != 1 || got[0].Made || got[0].InstallURL == "" {
		t.Fatalf("the link for the bot it has: %+v %v, want it with no owner asked", got, err)
	}
	if _, err := app(laptop.Client, "bob"); poolCode(err) != "forbidden" {
		t.Fatalf("Ada's machine making Bob's own hire a bot: %v, want it refused", err)
	}
}

func TestAHiresSlackBotIsMadeAndRemovedInTheConsole(t *testing.T) {
	l, _, fs, laptop, _ := staffedLab(t)
	slackOf := func(a consoleAgent) extensionapi.AgentSource {
		t.Helper()
		if len(a.Sources) != 1 || a.Sources[0].Kind != slack.Name {
			t.Fatalf("%s's sources: %+v, want Slack", a.Name, a.Sources)
		}
		return a.Sources[0]
	}
	if s := slackOf(consoleAgents(t, l.Ada)["ops"]); s.Ready || s.Setup != "cdrop slack setup" || len(s.Apps) != 0 {
		t.Fatalf("before the org has an app of its own: %+v, want the command that gives it one", s)
	}
	if code := l.Ada.Call("POST", "agents/ops/apps/slack?org=lab", true, nil, nil); code != http.StatusBadRequest {
		t.Fatalf("a bot with no app to make it with: %d, want it refused", code)
	}
	if code := l.Ada.Call("POST", "connections/slack/setup?org=lab", true, map[string]any{"values": map[string]string{"name": "Lab Agents", "refresh_token": "xoxe-refresh-1"}}, nil); code != http.StatusOK {
		t.Fatalf("setting Slack up: %d", code)
	}
	if code := l.Bob.Call("POST", "agents/ops/apps/slack?org=lab", true, nil, nil); code != http.StatusForbidden {
		t.Fatalf("a member making the org's agent a bot: %d, want it refused", code)
	}
	made := len(fs.called("apps.manifest.create"))
	if code := l.Ada.Call("POST", "agents/ops/apps/slack?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("making ops a bot: %d", code)
	}
	s := slackOf(consoleAgents(t, l.Ada)["ops"])
	if !s.Ready || len(s.Apps) != 1 || s.Apps[0].Name != "ops" || s.Apps[0].Installed || approvalOf(t, s.Apps[0].InstallURL).Query().Get("client_id") != "own-cid" {
		t.Fatalf("ops's bot: %+v, want one named for it, waiting to be approved in Slack", s)
	}
	if got := len(fs.called("apps.manifest.create")); got != made+1 {
		t.Fatalf("Slack made %d apps for it, want 1", got-made)
	}
	if s := slackOf(consoleAgents(t, l.Ada)["bob"]); len(s.Apps) != 0 {
		t.Fatalf("bob has ops's bot: %+v", s)
	}
	ctx := context.Background()
	for name, agent := range map[string]string{"Deployer": "ops", "Scout": "bob"} {
		if err := laptop.Post(ctx, "slack/bots", slack.BotsRequest{Op: "create", Name: name, Agent: "agent-" + agent}, nil); err != nil {
			t.Fatalf("making %s the bot %s at a terminal: %v", agent, name, err)
		}
	}
	if code := l.Ada.Call("DELETE", "agents/ops/apps/slack/Scout?org=lab", true, nil, nil); code != http.StatusNotFound {
		t.Fatalf("removing bob's bot from ops's page: %d, want it refused", code)
	}
	if code := l.Ada.Call("DELETE", "agents/ops/apps/slack/ops?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("removing the bot ops: %d", code)
	}
	if s := slackOf(consoleAgents(t, l.Ada)["ops"]); len(s.Apps) != 1 || s.Apps[0].Name != "Deployer" {
		t.Fatalf("after removing the bot ops, the agent has %+v, want Deployer left", s.Apps)
	}
	if gone := fs.called("apps.manifest.delete"); len(gone) != 1 {
		t.Fatalf("Slack was asked to delete %d apps, want the one bot", len(gone))
	}
	var botsRes slack.BotsResult
	if err := laptop.Post(ctx, "slack/bots", slack.BotsRequest{Op: "list"}, &botsRes); err != nil {
		t.Fatal(err)
	}
	deployer := botsRes.Bots[slices.IndexFunc(botsRes.Bots, func(b slack.BotView) bool { return b.Name == "Deployer" })].AppID
	if err := laptop.Post(ctx, "slack/bots", slack.BotsRequest{Op: "create", Name: deployer, Agent: "agent-ops"}, nil); err != nil {
		t.Fatalf("making ops a bot named %s: %v", deployer, err)
	}
	if code := l.Ada.Call("DELETE", "agents/ops/apps/slack/"+deployer+"?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("removing the bot named %s: %d", deployer, code)
	}
	if s := slackOf(consoleAgents(t, l.Ada)["ops"]); len(s.Apps) != 1 || s.Apps[0].Name != "Deployer" {
		t.Fatalf("after removing the bot named %s, the agent has %+v, want Deployer left", deployer, s.Apps)
	}
	if code := l.Ada.Call("DELETE", "agents/ops?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("removing ops: %d", code)
	}
	if gone := fs.called("apps.manifest.delete"); len(gone) != 3 {
		t.Fatalf("Slack was asked to delete %d apps, want the three bots ops had", len(gone))
	}
	if s := slackOf(consoleAgents(t, l.Ada)["bob"]); len(s.Apps) != 1 || s.Apps[0].Name != "Scout" {
		t.Fatalf("after ops is removed, bob has %+v, want his bot Scout", s.Apps)
	}
}

func TestAHiresSlackTabSaysWhetherItHearsWhatNobodyTagged(t *testing.T) {
	l, ext, _, laptop, _ := staffedLab(t)
	slackOf := func() extensionapi.AgentSource {
		t.Helper()
		a := consoleAgents(t, l.Bob)["ops"]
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
	ext.Relevant = func(context.Context, extensionapi.Listener, string) (bool, string, error) { return true, "", nil }
	if s := slackOf(); !s.Overhears || s.OverhearOff != "" || s.OverhearSetup != "" {
		t.Fatalf("in auto mode with a model: %+v, want it heard", s)
	}
}

func TestAnAgentWithItsOwnBotHearsWhatNobodyTaggedWithoutTheOrgsApp(t *testing.T) {
	l, ext, _, _, _ := staffedLab(t)
	if code := l.Ada.Call("POST", "connections/slack/setup?org=lab", true, map[string]any{"values": map[string]string{"name": "Lab Agents", "refresh_token": "xoxe-refresh-1"}}, nil); code != http.StatusOK {
		t.Fatalf("setting Slack up: %d", code)
	}
	if code := l.Ada.Call("POST", "agents/ops/apps/slack?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("making ops a bot: %d", code)
	}
	slackOf := func() extensionapi.AgentSource {
		t.Helper()
		return consoleAgents(t, l.Ada)["ops"].Sources[0]
	}
	s := slackOf()
	if s.Connected || s.Overhears || s.OverhearOff != "Slack Not Connected" {
		t.Fatalf("with its bot not installed yet: %+v, want it heard by nothing", s)
	}
	u, _ := url.Parse(s.Apps[0].InstallURL)
	if code, page := get(t, l.Srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
		t.Fatalf("install %d: %s", code, page)
	}
	if s := slackOf(); s.Connected || s.Overhears || s.OverhearOff != "Relevance Model Unavailable" || s.OverhearSetup != "" {
		t.Fatalf("its bot installed, with no model: %+v, want only the model said to be missing", s)
	}
	ext.Relevant = func(context.Context, extensionapi.Listener, string) (bool, string, error) { return true, "", nil }
	if s := slackOf(); s.Connected || !s.Overhears || s.OverhearOff != "" {
		t.Fatalf("its bot installed, with a model: %+v, want it heard without the org's app or auto mode", s)
	}
}

func TestAnAgentMadeInTheConsoleGetsItsOwnBot(t *testing.T) {
	l, _, fs, _, _ := staffedLab(t)
	if code := l.Ada.Call("POST", "connections/slack/setup?org=lab", true, map[string]any{"values": map[string]string{"name": "Lab Agents", "refresh_token": "xoxe-refresh-1"}}, nil); code != http.StatusOK {
		t.Fatalf("setting Slack up: %d", code)
	}
	apps := func(name string) []extensionapi.App {
		t.Helper()
		a := consoleAgents(t, l.Ada)[name]
		if len(a.Sources) != 1 || a.Sources[0].Kind != slack.Name {
			t.Fatalf("%s's sources: %+v, want Slack", name, a.Sources)
		}
		return a.Sources[0].Apps
	}
	if code := l.Ada.Call("POST", "agents?org=lab", true, hires.Settings{Name: "triage", Key: "sk-ant-right"}, nil); code != http.StatusCreated {
		t.Fatalf("making triage: %d", code)
	}
	if got := apps("triage"); len(got) != 1 || got[0].Name != "triage" || got[0].Installed || approvalOf(t, got[0].InstallURL).Query().Get("client_id") != "own-cid" {
		t.Fatalf("triage's bots: %+v, want one named for it, waiting to be approved in Slack", got)
	}

	fs.mu.Lock()
	fs.revoked, fs.spent = "xoxe.xoxp-rotated", true
	fs.mu.Unlock()
	if code := l.Ada.Call("POST", "agents?org=lab", true, hires.Settings{Name: "scout", Key: "sk-ant-right"}, nil); code != http.StatusCreated {
		t.Fatalf("making scout with Slack refusing apps: %d, want it made", code)
	}
	if got := apps("scout"); len(got) != 0 {
		t.Fatalf("scout's bots: %+v, want none: Slack made it none", got)
	}
}
