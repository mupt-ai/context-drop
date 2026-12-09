package orgserver

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/extensions/slack"
)

// No org installs the server's shared app new; one that has it keeps it until it runs setup.
// The server's shared app is for the orgs that have it. They keep it, are told to move to their own, and
// may install it again; an org without it gets nothing from it, and makes its own with `slack setup`.
func TestOnlyOrgsAlreadyOnTheSharedAppCanInstallIt(t *testing.T) {
	_, _, _, c, ext := slackOrgExt(t) // acme has the shared app
	ctx := context.Background()
	var link map[string]string
	if err := c.Post(ctx, "slack/install", struct{}{}, &link); err != nil || !strings.Contains(link["url"], "client_id=cid") {
		t.Fatalf("reinstalling the shared app: %v %v", link, err)
	}
	if sum := ext.Summary(ctx, "acme"); !sum.Connected || !strings.Contains(sum.SetupNote, "retired") || !strings.Contains(sum.Setup, "slack setup") {
		t.Fatalf("summary %+v, want the org told to move to its own app", sum)
	}
	// A bot of an agent's own takes the org's own app, and says so.
	err := c.Post(ctx, "slack/bots", slack.BotsRequest{Op: "create", Name: "Ops", Persistent: "ops"}, nil)
	if err == nil || !strings.Contains(err.Error(), "cdrop slack setup") {
		t.Fatalf("a bot without the org's own app: %v, want a pointer to slack setup", err)
	}
	if err := c.Post(ctx, "slack/uninstall", struct{}{}, nil); err != nil {
		t.Fatal(err)
	}
	// An org without it is offered nothing of it: not by a command, not in the console.
	if err := c.Post(ctx, "slack/install", struct{}{}, nil); err == nil || !strings.Contains(err.Error(), "slack setup") {
		t.Fatalf("installing the shared app new: %v, want a pointer to slack setup", err)
	}
	if _, ok := ext.ConnectURL("acme", "s"); ok {
		t.Fatal("the console offers the shared app to an org without it")
	}
	if sum := ext.Summary(ctx, "acme"); sum.Connected || sum.Connect || !strings.Contains(sum.Setup, "slack setup") {
		t.Fatalf("summary %+v, want setup and no button", sum)
	}
	var st slack.Status
	if err := c.Post(ctx, "slack/status", struct{}{}, &st); err != nil || st.Configured {
		t.Fatalf("status %+v %v, want not configured", st, err)
	}
}

func TestAnOrgBringsItsOwnAppThroughTheSameSetup(t *testing.T) {
	o, fs, _, c := slackOrg(t)
	ctx := context.Background()
	var made slack.SetupResult
	req := slack.SetupRequest{Refresh: "xoxe-refresh-1", App: "A0BROUGHT", ClientID: "their-cid", ClientSecret: "their-csecret", SigningSecret: "their-signing"}
	if err := c.Post(ctx, "slack/setup", req, &made); err != nil {
		t.Fatal(err)
	}
	if len(fs.called("apps.manifest.create")) != 0 {
		t.Fatal("made an app when one was brought")
	}
	upd := fs.called("apps.manifest.update")
	if len(upd) != 1 || upd[0]["app_id"] != "A0BROUGHT" {
		t.Fatalf("update %v", upd)
	}
	m := upd[0]["manifest"].(string)
	for _, want := range []string{`"name":"Their App"`, "files:read", "chat:write", "reaction_added", "message.im", o.srv.URL + "/v1/slack/events/acme"} {
		if !strings.Contains(m, want) {
			t.Errorf("manifest lacks %s: %s", want, m)
		}
	}
	if strings.Contains(m, "old.example") {
		t.Errorf("events still go to the old URL: %s", m)
	}
	if made.AppID != "A0BROUGHT" || made.Name != "Their App" || !strings.Contains(made.InstallURL, "client_id=their-cid") {
		t.Fatalf("setup returned %+v", made)
	}
	u, _ := url.Parse(made.InstallURL)
	if code, page := get(t, o.srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
		t.Fatalf("install callback %d: %s", code, page)
	}
	if got := fs.auths("oauth.v2.access"); len(got) != 1 || got[0] != "Basic "+base64.StdEncoding.EncodeToString([]byte("their-cid:their-csecret")) {
		t.Fatalf("oauth.v2.access auth %v, want the brought app", got)
	}
	if code := o.slackEventTo(t, "/v1/slack/events/acme", "their-signing", "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "hi",
		"channel": "D0000ALX", "channel_type": "im", "ts": "1700000020.000000"}); code != http.StatusOK {
		t.Fatalf("event signed with the brought app's secret: %d", code)
	}

	// Setup again only hands over a fresh token: the org keeps its app.
	var again slack.SetupResult
	if err := c.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-2"}, &again); err != nil || !again.Kept || again.AppID != "A0BROUGHT" {
		t.Fatalf("setup again %+v %v", again, err)
	}
	if len(fs.called("apps.manifest.update")) != 1 || len(fs.called("tooling.tokens.rotate")) != 2 {
		t.Fatal("setup again changed the app, or kept no fresh token")
	}
}

func TestABotCanUseAnAppTheOrgAlreadyHasAndLeavesItOnDelete(t *testing.T) {
	_, fs, _, c := slackOrg(t)
	ctx := context.Background()
	if err := c.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1"}, nil); err != nil {
		t.Fatal(err)
	}
	made := bots(t, c, slack.BotsRequest{Op: "create", Name: "Maya", Agent: "cc-00000001", App: "A0BROUGHT",
		ClientID: "their-cid", ClientSecret: "their-csecret", SigningSecret: "their-signing"}).Bots[0]
	if made.AppID != "A0BROUGHT" || approvalOf(t, made.InstallURL).Query().Get("client_id") != "their-cid" {
		t.Fatalf("made %+v", made)
	}
	if n := len(fs.called("apps.manifest.create")); n != 1 { // the org's app, not the bot's
		t.Fatalf("%d apps made", n)
	}
	upd := fs.called("apps.manifest.update")
	if m := upd[len(upd)-1]; m["app_id"] != "A0BROUGHT" || !strings.Contains(m["manifest"].(string), "/v1/slack/bots/events/A0BROUGHT") ||
		!strings.Contains(m["manifest"].(string), "files:read") {
		t.Fatalf("update %v", m)
	}
	// Renaming a brought app changes its names and nothing else of its own.
	bots(t, c, slack.BotsRequest{Op: "rename", Name: "Maya", NewName: "Ada"})
	upd = fs.called("apps.manifest.update")
	if m := upd[len(upd)-1]["manifest"].(string); !strings.Contains(m, `"name":"Ada"`) || !strings.Contains(m, "files:read") || !strings.Contains(m, "reaction_added") {
		t.Fatalf("rename sent %s", m)
	}
	bots(t, c, slack.BotsRequest{Op: "delete", Name: "Ada"})
	if len(fs.called("apps.manifest.delete")) != 0 {
		t.Fatal("deleted an app the org brought")
	}
	if l := bots(t, c, slack.BotsRequest{Op: "list"}); len(l.Bots) != 0 {
		t.Fatalf("bots %+v after delete", l.Bots)
	}
}

// An app deleted in Slack is dropped from the org, not kept behind a link that leads nowhere, and setup
// then makes another instead of keeping it.
func TestAnAppDeletedInSlackIsForgottenAndSetupMakesAnother(t *testing.T) {
	_, fs, _, c, ext := slackOrgExt(t)
	ctx := context.Background()
	slack.AppCheckEvery = 0
	t.Cleanup(func() { slack.AppCheckEvery = time.Minute })
	var first slack.SetupResult
	if err := c.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1"}, &first); err != nil {
		t.Fatal(err)
	}
	if sum := ext.Summary(ctx, "acme"); !strings.Contains(sum.Link, first.AppID) {
		t.Fatalf("summary link %q, want the app's settings", sum.Link)
	}
	fs.mu.Lock()
	fs.missing = first.AppID
	fs.mu.Unlock()
	var st slack.Status
	if err := c.Post(ctx, "slack/status", struct{}{}, &st); err != nil || st.AppID != "" {
		t.Fatalf("status %+v %v, want the gone app forgotten", st, err)
	}
	if sum := ext.Summary(ctx, "acme"); sum.Link != "" {
		t.Fatalf("summary %+v, want no link to the app", sum)
	}
	var second slack.SetupResult
	if err := c.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-2"}, &second); err != nil || second.Kept || second.AppID == first.AppID {
		t.Fatalf("setup after the app was deleted %+v %v, want a new app", second, err)
	}
}

// An app deleted in Slack takes its install with it, whose token Slack revoked, and setup acts on what Slack
// says now, not on a check from a moment before.
func TestAnInstalledAppDeletedInSlackIsUninstalledAndSetupSeesItAtOnce(t *testing.T) {
	o, fs, _, c, ext := slackOrgExt(t)
	ctx := context.Background()
	var first slack.SetupResult
	if err := c.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1"}, &first); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(first.InstallURL)
	if code, page := get(t, o.srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
		t.Fatalf("install callback %d: %s", code, page)
	}
	var st slack.Status
	if err := c.Post(ctx, "slack/status", struct{}{}, &st); err != nil || !st.Installed || st.InstalledAppID != first.AppID {
		t.Fatalf("status %+v %v, want the org's app installed", st, err)
	}
	if err := c.Post(ctx, "slack/restrict", map[string]bool{"restricted": true}, nil); err != nil {
		t.Fatal(err)
	}
	// Status found the app a moment ago, and it is cached; the app is deleted after that.
	fs.mu.Lock()
	fs.missing = first.AppID
	fs.mu.Unlock()
	var second slack.SetupResult
	if err := c.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-2"}, &second); err != nil || second.Kept || second.AppID == first.AppID {
		t.Fatalf("setup after the app was deleted %+v %v, want a new app", second, err)
	}
	if err := c.Post(ctx, "slack/status", struct{}{}, &st); err != nil || st.Installed || !st.Restricted {
		t.Fatalf("status %+v %v, want the deleted app's install gone and its rule kept", st, err)
	}
	// The rule can still be changed meanwhile, and what is set is what the next install takes.
	if err := c.Post(ctx, "slack/restrict", map[string]bool{"restricted": false}, nil); err != nil {
		t.Fatalf("changing the rule with no install: %v", err)
	}
	if err := c.Post(ctx, "slack/restrict", map[string]bool{"restricted": true}, nil); err != nil {
		t.Fatal(err)
	}
	if sum := ext.Summary(ctx, "acme"); sum.Connected {
		t.Fatalf("summary %+v, want not connected", sum)
	}
	// Installing the new app brings back who may reach agents, which the deleted app's install held.
	u, _ = url.Parse(second.InstallURL)
	if code, page := get(t, o.srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
		t.Fatalf("install callback %d: %s", code, page)
	}
	if err := c.Post(ctx, "slack/status", struct{}{}, &st); err != nil || !st.Installed || !st.Restricted {
		t.Fatalf("status %+v %v, want the new app installed and still limited to linked people", st, err)
	}
}
