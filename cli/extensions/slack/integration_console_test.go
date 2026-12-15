package slack_test

import (
	"bytes"
	"context"
	"encoding/json"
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
	"contextdrop.dev/context-drop/internal/persistent"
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

func TestAPersistentAgentIsNotToldTheOrgsStyle(t *testing.T) {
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
			t.Fatalf("the persistent agent was told the org's style: %q", e.Text)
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

func TestLinkedBotTracksAgentIdentity(t *testing.T) {
	l, ext, fs, laptop, _ := staffedLab(t)
	slackWithBots(t, l, "ops", "bob")
	bot := func(name string) extensionapi.App { return consoleAgents(t, l.Ada)[name].Sources[0].Apps[0] }
	id := bot("ops").ID
	made := len(fs.called("apps.icon.set"))
	for name, who := range map[string]*browser{"ops": l.Ada, "bob": l.Bob} {
		if code, body := who.Send("PUT", "agents/"+name+"/photo?org=lab&at="+url.QueryEscape(madeAt(t, who, name)), picture(t, "png", 300, 200, color.White)); code != 200 {
			t.Fatal(code, body)
		}
		calls := fs.called("apps.icon.set")
		last := calls[len(calls)-1]
		f, _ := last["file"].(fakeFile)
		img, _, err := image.DecodeConfig(bytes.NewReader(f.Data))
		if err != nil || img.Width != 512 || last["app_id"] != bot(name).ID {
			t.Fatal("wrong photo target or dimensions", err)
		}
	}
	rename := func(name string) int {
		return l.Ada.Call("POST", "agents/ops/rename?org=lab", true, map[string]string{"new_name": name}, nil)
	}
	if rename(strings.Repeat("a", 36)) != 400 || bot("ops").Name != "ops" {
		t.Fatal("accepted long name")
	}
	fs.mu.Lock()
	fs.stuck = true
	fs.mu.Unlock()
	if rename("dispatch") != 200 || !strings.Contains(bot("dispatch").IdentityWarning, "rejected the app manifest") {
		t.Fatal("manifest failure not reported")
	}
	fs.mu.Lock()
	fs.stuck = false
	fs.iconError = "ratelimited"
	fs.mu.Unlock()
	if code, body := l.Ada.Send("DELETE", "agents/dispatch/photo?org=lab&at="+url.QueryEscape(madeAt(t, l.Ada, "dispatch")), nil); code != 200 || bot("dispatch").IdentityWarning == "" {
		t.Fatal(code, body)
	}
	fs.mu.Lock()
	fs.iconError = ""
	fs.mu.Unlock()
	updates := fs.called("apps.manifest.update")
	last := updates[len(updates)-1]
	var manifest map[string]any
	if err := json.Unmarshal([]byte(last["manifest"].(string)), &manifest); err != nil {
		t.Fatal(err)
	}
	if last["app_id"] != id || manifest["display_information"].(map[string]any)["name"] != "dispatch" || manifest["features"].(map[string]any)["bot_user"].(map[string]any)["display_name"] != "dispatch" {
		t.Fatal(last)
	}
	for _, b := range bots(t, laptop.Client, slack.BotsRequest{Op: "list"}).Bots {
		if b.AppID == id {
			if err := ext.SyncIdentity(context.Background(), "lab", b.Agent); err != nil {
				t.Fatal(err)
			}
		}
	}
	calls := fs.called("apps.icon.set")[made:]
	if len(calls) != 4 || calls[3]["app_id"] != id || len(fs.called("apps.manifest.update")) != len(updates) || bot("dispatch").IdentityWarning != "" || bot("dispatch").ID != id {
		t.Fatal("retry did not converge", len(calls))
	}
	img, _, err := image.Decode(bytes.NewReader(calls[3]["file"].(fakeFile).Data))
	if err != nil || img.Bounds().Dx() != 512 || img.At(0, 0) == color.White {
		t.Fatal("expected initials after removal", err)
	}
}

func TestAPersistentAgentsSlackBotIsMadeAndRemovedInTheConsole(t *testing.T) {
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
	for _, in := range []slack.BotsRequest{{Op: "create", Name: "Scout", Persistent: "bob"}, {Op: "rename", Name: "ops", NewName: "Deployer"}} {
		if err := laptop.Post(ctx, "slack/bots", in, nil); err == nil {
			t.Fatal("accepted override", in)
		}
	}
	scout := bots(t, laptop.Client, slack.BotsRequest{Op: "create", Name: "Scout"}).Bots[0]
	if err := laptop.Post(ctx, "slack/bots", slack.BotsRequest{Op: "restart", Name: "Scout", Persistent: "ops"}, nil); err == nil || !strings.Contains(err.Error(), "already has a bot") {
		t.Fatalf("duplicate agent bot: %v", err)
	}
	bots(t, laptop.Client, slack.BotsRequest{Op: "restart", Name: "Scout", Persistent: "bob"})
	if app := slackOf(consoleAgents(t, l.Ada)["bob"]).Apps[0]; app.ID != scout.AppID || app.Name != "bob" || app.IdentityWarning != "" {
		t.Fatal(app)
	}
	if code := l.Ada.Call("DELETE", "agents/ops/apps/slack/"+scout.AppID+"?org=lab", true, nil, nil); code != 404 {
		t.Fatal(code)
	}
	if code := l.Ada.Call("DELETE", "agents/ops/apps/slack/"+s.Apps[0].ID+"?org=lab", true, nil, nil); code != 200 {
		t.Fatal(code)
	}
	if len(fs.called("apps.manifest.delete")) != 1 || len(slackOf(consoleAgents(t, l.Ada)["ops"]).Apps) != 0 {
		t.Fatal("wrong deletion")
	}

}

func TestAPersistentAgentsSlackTabSaysWhetherItHearsWhatNobodyTagged(t *testing.T) {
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
	if code := l.Ada.Call("POST", "agents?org=lab", true, persistent.Settings{Name: "triage", Key: "sk-ant-right"}, nil); code != http.StatusCreated {
		t.Fatalf("making triage: %d", code)
	}
	if got := apps("triage"); len(got) != 1 || got[0].Name != "triage" || got[0].Installed || approvalOf(t, got[0].InstallURL).Query().Get("client_id") != "own-cid" {
		t.Fatalf("triage's bots: %+v, want one named for it, waiting to be approved in Slack", got)
	}

	fs.mu.Lock()
	fs.revoked, fs.spent = "xoxe.xoxp-rotated", true
	fs.mu.Unlock()
	if code := l.Ada.Call("POST", "agents?org=lab", true, persistent.Settings{Name: "scout", Key: "sk-ant-right"}, nil); code != http.StatusCreated {
		t.Fatalf("making scout with Slack refusing apps: %d, want it made", code)
	}
	if got := apps("scout"); len(got) != 0 {
		t.Fatalf("scout's bots: %+v, want none: Slack made it none", got)
	}
}

func TestLinkedBotRejectsLongNamesBeforeChanges(t *testing.T) {
	o := staffedOrg(t)
	long := strings.Repeat("a", 36)
	id := o.create(t, o.c, persistent.Settings{Name: long})
	ctx := context.Background()
	if err := o.c.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1"}, nil); err != nil {
		t.Fatal(err)
	}
	old := bots(t, o.c, slack.BotsRequest{Op: "create", Name: "Scout"}).Bots[0]
	made := len(o.slack.called("apps.manifest.create"))
	for _, in := range []slack.BotsRequest{{Op: "create", Persistent: long}, {Op: "restart", Name: "Scout", Agent: id}} {
		if err := o.c.Post(ctx, "slack/bots", in, nil); err == nil || !strings.Contains(err.Error(), "35 characters") {
			t.Fatalf("%s: %v", in.Op, err)
		}
	}
	if err := o.c.Post(ctx, "agents/create", persistent.Settings{Name: long + "b"}, nil); err == nil || !strings.Contains(err.Error(), "35 characters") {
		t.Fatal(err)
	}
	all := bots(t, o.c, slack.BotsRequest{Op: "list"}).Bots
	if len(o.slack.called("apps.manifest.create")) != made || len(all) != 1 || all[0].Agent != old.Agent || all[0].Name != "Scout" {
		t.Fatal(all)
	}
}
