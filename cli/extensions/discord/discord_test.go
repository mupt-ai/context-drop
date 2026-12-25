package discord

import (
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/extensions/slack"
	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/orgserver/orgtest"
)

func TestDriverAndManifest(t *testing.T) {
	env := map[string]string{}
	cfg := extensionapi.BuildContext{Getenv: func(k string) string { return env[k] }}
	if ext, err := Build(t.Context(), cfg); err != nil || ext != nil {
		t.Fatal("Discord must be opt-in")
	}
	env["CONTEXT_DROP_DISCORD_CLIENT_ID"] = "11"
	if _, err := Build(t.Context(), cfg); err == nil {
		t.Fatal("partial config")
	}
	env["CONTEXT_DROP_DISCORD_CLIENT_SECRET"] = "fake-secret"
	env["CONTEXT_DROP_DISCORD_BOT_TOKEN"] = "fake-token"
	if _, err := Build(t.Context(), cfg); err == nil {
		t.Fatal("missing token key")
	}
	cfg.HasTokenKey = true
	e, err := Build(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	env["CONTEXT_DROP_DISCORD_BOTS"] = `[{"org":"acme","agent":"agent-test/pi-12345678","app":"12","token":"fake"}]`
	if x, err := Build(t.Context(), cfg); err != nil || x.(*Ext).bot("acme", "agent-test/pi-12345678") == nil {
		t.Fatal("invalid dedicated configuration", err)
	}
	for _, raw := range []string{"null", "fake", `[{"org":"acme","agent":"agent-test","app":"12","token":"fake"}]`, `[{"org":"acme","agent":"agent-test/pi-12345678","app":"11","token":"fake"}]`} {
		env["CONTEXT_DROP_DISCORD_BOTS"] = raw
		if _, err := Build(t.Context(), cfg); err == nil || strings.Contains(err.Error(), "fake") {
			t.Fatal("invalid configuration accepted or exposed")
		}
	}
	m := extensionapi.ManifestOf(e)
	if !slices.Contains(m.Needs, extensionapi.NeedAddress) {
		t.Fatal("missing host address capability")
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, feature := range []extensionapi.Feature{extensionapi.FeatureSend, extensionapi.FeatureTools, extensionapi.FeatureCommands, extensionapi.FeatureCapabilities, extensionapi.FeatureBackground, extensionapi.FeatureConnect, extensionapi.FeatureItemConnect, extensionapi.FeatureSource, extensionapi.FeatureSummary, extensionapi.FeatureForm, extensionapi.FeatureDisconnect} {
		if !m.HasFeature(feature) {
			t.Errorf("missing feature %q", feature)
		}
	}
	reg := extensionapi.NewRegistry()
	if err := reg.Register("", extensionapi.NewLocalBinding(e, nil)); err != nil {
		t.Fatal(err)
	}
	if _, ok := reg.FindTool("acme", postTool, extensionapi.AudienceHires); !ok || len(reg.PublicWebhooks()) != 0 {
		t.Fatal("unexpected hire tool or public routes")
	}
	if len(m.Tools) != 1 || !m.Tools[0].DefaultDenied || m.Tools[0].Safe || !m.Tools[0].Sends || m.Tools[0].HasAudience(extensionapi.AudienceAgents) {
		t.Fatal("posting must be opt-in, counted as a message and not retryable")
	}
	for _, target := range []string{"#team", "@maya", "slack:C123/456", prefix + channelID} {
		if e.Owns(target) != m.MatchesTarget(target) || e.Owns(target) == slack.IsTarget(target) {
			t.Errorf("wrong ownership of %q", target)
		}
	}
}

func TestIgnoreLoopsAndUnaddressedMessages(t *testing.T) {
	e := &Ext{app: "11"}
	if !e.addressed(incoming("1", "")) {
		t.Fatal("ignored mention")
	}
	for _, change := range []func(*message){
		func(m *message) { m.Author.Bot = true }, func(m *message) { m.Author.System = true },
		func(m *message) { m.Webhook = "22" }, func(m *message) { m.Author.ID = e.app },
		func(m *message) { m.Guild = "" }, func(m *message) { m.Mentions = nil },
		func(m *message) { m.Mentions = []user{{ID: "12"}} }, func(m *message) { m.Content = "" }, func(m *message) { m.Type = 6 },
	} {
		m := incoming("2", "")
		change(&m)
		if e.addressed(m) {
			t.Errorf("unexpected dispatch: %+v", m)
		}
	}
}

func TestSendGuardsAndRouteExpiry(t *testing.T) {
	e, posts := mockDiscord(t)
	o := orgtest.NewOrg(t, e)
	enable(t, e)
	ctx := t.Context()
	c := extensionapi.NewCaller("acme", "desk", "", nil)
	for _, to := range []string{"discord:", "discord:1/", "discord:1/2/3", "discord:#studio", "discord:1/../other", "discord:01", "discord:46", "discord:123456789012345678901", "slack:C123"} {
		if _, err := e.Send(ctx, c, to, "hi", "desk", ""); err == nil {
			t.Errorf("sent to %s", to)
		}
	}
	if _, err := e.Send(ctx, c, prefix+channelID, strings.Repeat("😀", 1000), "desk", ""); err == nil {
		t.Fatal("oversize post")
	}
	if _, err := e.CallTool(ctx, c, postTool, []byte(`{"reply_to":"agent-ops/abc"}`)); err == nil {
		t.Fatal("spoofed hire")
	}
	mod := extensionapi.NewCaller("acme", "", "alerts", nil)
	if _, err := e.Send(ctx, mod, prefix+channelID, "hi", "alerts", ""); err == nil {
		t.Fatal("missing mod capability")
	}
	if len(posts) != 0 {
		t.Fatal("rejected send reached Discord")
	}
	mod = extensionapi.NewCaller("acme", "", "alerts", map[string]bool{Name: true})
	if _, err := e.Send(ctx, mod, prefix+channelID, "hi", "alerts", "desk/cc-00000001"); err != nil {
		t.Fatal(err)
	}
	if st, _ := e.get("acme"); len(st.Guilds[0].Routes) != 0 {
		t.Fatal("mod registered a reply address")
	}
	desk := machine()
	o.Join(desk)
	var st state
	if err := e.host.Update(ctx, Name, "acme", &st, func() error {
		st.Guilds[0].Routes = []route{{channelID, "901", "desk/cc-00000001", e.app, time.Now().Add(-2 * routeTTL)}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.deliver(ctx, incoming("999", "901"))
	if desk.SentCount() != 0 {
		t.Fatal("expired reply delivered")
	}
}

func TestHirePermissions(t *testing.T) {
	e, posts := mockDiscord(t)
	agents := orgtest.NewAgents(t, postTool, "")
	o := orgtest.NewOrg(t, e, agents)
	enable(t, e)
	c := o.Join(machine())
	ctx := t.Context()
	var st hires.Status
	if err := c.Post(ctx, "agents/create", hires.Settings{Name: "ops", Key: "sk-ant-right", Front: new(true)}, &st); err != nil {
		t.Fatal(err)
	}
	caller := extensionapi.NewCaller("acme", "agent-ops", "", nil)
	caller.ReplyTo = st.Agent
	checkDenied := func() {
		t.Helper()
		if _, err := e.Send(ctx, caller, prefix+channelID, "private", "ops", st.Agent); err == nil {
			t.Fatal("hire could post")
		}
		mod := extensionapi.NewCaller("acme", "", "alerts", map[string]bool{Name: true})
		mod.OriginMachine = caller.Machine
		if _, err := e.Send(ctx, mod, prefix+channelID, "private", "alerts", ""); err == nil {
			t.Fatal("bypassed hire policy through mod")
		}
	}
	checkDenied()
	e.deliver(ctx, incoming("800", ""))
	if err := c.Post(ctx, "agents/edit", hires.Settings{Name: "ops", Allow: []string{postTool}, People: hires.PeopleOwner, Channels: []string{hires.None}}, nil); err != nil {
		t.Fatal(err)
	}
	e.deliver(ctx, incoming("801", ""))
	checkDenied() // Neither a disabled tool nor an unlinked person may grant Reached.
	if len(posts) != 0 {
		t.Fatal("unexpected post")
	}
}
