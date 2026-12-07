package orgserver

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/extensions/slack"
)

// No org installs the server's shared app new; one that has it keeps it until it runs setup.
// An org with no app of its own connects with the server's shared app: one click in the console, or one
// command. Its own app, which agents' bots need, is offered and never required.
func TestAnOrgWithNoAppOfItsOwnInstallsTheSharedOneWithAClick(t *testing.T) {
	_, _, _, c, ext := slackOrgExt(t) // acme has the shared app
	ctx := context.Background()
	if sum := ext.Summary(ctx, "acme"); !sum.Connected || !strings.HasPrefix(sum.SetupNote, "Optional") || !strings.Contains(sum.Setup, "slack setup") {
		t.Fatalf("summary %+v, want the org's own app offered as an option", sum)
	}
	if err := c.Post(ctx, "slack/uninstall", struct{}{}, nil); err != nil {
		t.Fatal(err)
	}
	// Not connected: the console has a button, and the terminal one command.
	sum := ext.Summary(ctx, "acme")
	if sum.Connected || !sum.Connect || sum.Setup != "cdrop slack install" {
		t.Fatalf("summary %+v, want one click or `slack install`", sum)
	}
	if link, ok := ext.ConnectURL("acme", "s"); !ok || !strings.Contains(link, "client_id=cid") {
		t.Fatalf("the console's link %q %v, want the shared app's", link, ok)
	}
	var link map[string]string
	if err := c.Post(ctx, "slack/install", struct{}{}, &link); err != nil || !strings.Contains(link["url"], "client_id=cid") {
		t.Fatalf("installing the shared app: %v %v", link, err)
	}
	var st slack.Status
	if err := c.Post(ctx, "slack/status", struct{}{}, &st); err != nil || !st.Configured || st.BotsReady {
		t.Fatalf("status %+v %v, want an app to install and no bots yet", st, err)
	}
	// A bot of an agent's own is the one thing that needs the org's own app, and says so.
	err := c.Post(ctx, "slack/bots", slack.BotsRequest{Op: "create", Name: "Ops", Persistent: "ops"}, nil)
	if err == nil || !strings.Contains(err.Error(), "cdrop slack setup") {
		t.Fatalf("a bot without the org's own app: %v, want a pointer to slack setup", err)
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
	if code := o.slackEventTo(t, "/v1/slack/events/acme", "their-signing", "E1", map[string]any{"type": "message", "user": "U0000AVY", "text": "hi",
		"channel": "D0000AVY", "channel_type": "im", "ts": "1700000020.000000"}); code != http.StatusOK {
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
	if made.AppID != "A0BROUGHT" || !strings.Contains(made.InstallURL, "client_id=their-cid") {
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
