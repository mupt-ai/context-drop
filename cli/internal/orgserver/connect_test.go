package orgserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/extensions/linear"
	"contextdrop.dev/context-drop/internal/extensions/slack"
	"contextdrop.dev/context-drop/internal/orgserver/logintest"
)

// linearApp is the server's Linear OAuth app, at a fake Linear.
func linearApp(t *testing.T) (*linear.Ext, *fakeLinear) {
	t.Helper()
	fl := &fakeLinear{}
	api := httptest.NewServer(fl)
	t.Cleanup(api.Close)
	return &linear.Ext{ClientID: "lin-cid", ClientSecret: "lin-cs", WebhookSecret: "app-hook", API: api.URL, TokenURL: api.URL + "/oauth/token"}, fl
}

// integration is how the console shows a connection to someone in org.
func integration(t *testing.T, b *browser, org, name string) extensions.Summary {
	t.Helper()
	var st webState
	if code := b.call("GET", "state?org="+org, true, nil, &st); code != http.StatusOK {
		t.Fatalf("state of %s: %d", org, code)
	}
	for _, i := range st.Integrations {
		if i.Name == name {
			return i
		}
	}
	t.Fatalf("%s has no %s connection: %+v", org, name, st.Integrations)
	return extensions.Summary{}
}

// clickConnect is an owner clicking Connect: it returns where the console sends the browser.
func clickConnect(t *testing.T, b *browser, org, name string) (int, *url.URL) {
	t.Helper()
	var out struct{ URL string }
	code := b.call("POST", "connections/"+name+"/connect?org="+org, true, nil, &out)
	u, _ := url.Parse(out.URL)
	return code, u
}

// providerReturns is the provider sending the browser back to the server's callback with query, and
// returns where the browser ends up.
func providerReturns(t *testing.T, b *browser, callback string, query url.Values) *url.URL {
	t.Helper()
	resp, err := b.c.Get(callback + "?" + query.Encode())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.Request.URL
}

func TestAnOwnerConnectsLinearFromTheConsoleInOneClick(t *testing.T) {
	ext, fl := linearApp(t)
	o, p := newAccounts(t, ext)
	// As in production, the console has a host of its own, and Linear calls back to the base URL.
	base := o.srv.URL
	console := strings.Replace(base, "127.0.0.1", "localhost", 1)
	o.server.ConsoleURL = console
	callback := base + "/v1/linear/oauth"
	signIn := func(who string) *browser {
		b := newBrowser(t, console)
		p.Seat(map[string]logintest.Person{"ada": ada, "bob": bob}[who])
		if at := b.signIn("github", "/"); at.Fragment != "" || b.me().User == nil {
			t.Fatalf("%s signing in: %s", who, at)
		}
		return b
	}
	a, b := signIn("ada"), signIn("bob")
	if code := a.call("POST", "orgs", true, map[string]string{"name": "lab"}, nil); code != http.StatusCreated {
		t.Fatalf("create lab: %d", code)
	}
	var inv struct{ URL string }
	a.call("POST", "people/invite?org=lab", true, nil, &inv)
	if code := b.call("POST", "join/"+path.Base(inv.URL), true, nil, nil); code != http.StatusOK {
		t.Fatalf("Bob joining lab: %d", code)
	}

	if i := integration(t, a, "lab", "linear"); i.Connected || !i.Connect {
		t.Fatalf("Linear before: %+v, want one click away", i)
	}
	// A member sees the command, which asks an owner; the button is the owner's.
	if code, _ := clickConnect(t, b, "lab", "linear"); code != http.StatusForbidden {
		t.Fatalf("a member clicking Connect: %d", code)
	}
	code, at := clickConnect(t, a, "lab", "linear")
	q := at.Query()
	if code != http.StatusOK || at.Host != "linear.app" || q.Get("actor") != "app" || q.Get("redirect_uri") != callback || !strings.HasPrefix(q.Get("state"), connectState) {
		t.Fatalf("Connect: %d %s, want Linear's consent screen acting as the app", code, at)
	}
	state := q.Get("state")
	// The state comes back as it went, even from a provider that doesn't escape it.
	if strings.ContainsAny(state, "+/= ") {
		t.Fatalf("state %q has characters a query string changes", state)
	}
	approved := url.Values{"code": {"c1"}, "state": {state}}

	// The approval comes back to the browser that started it, and only there: a link someone forwards
	// connects nothing.
	if end := providerReturns(t, b, callback, approved); end.Fragment != "connections/linear=expired" {
		t.Fatalf("Bob opening Ada's approval: ended at %s", end)
	}
	if end := providerReturns(t, newBrowser(t, console), callback, approved); end.Fragment != "connections/linear=expired" {
		t.Fatalf("a stranger opening Ada's approval: ended at %s", end)
	}
	if len(fl.grants) != 0 {
		t.Fatalf("a code was traded for a browser that did not start it: %v", fl.grants)
	}
	end := providerReturns(t, a, callback, approved)
	if end.String() != console+"/?org=lab#connections/linear=connected" {
		t.Fatalf("Ada back from Linear at %s, want lab's Connections page on the console", end)
	}
	i := integration(t, a, "lab", "linear")
	if !i.Connected || i.Detail != "Acme · as Ops Bot" || i.Connect {
		t.Fatalf("Linear after: %+v", i)
	}
	// The dashboard lists these, and says who connected it and when.
	if want := []extensions.Fact{{Label: "Workspace", Value: "Acme"}, {Label: "Comments As", Value: "Ops Bot"}}; !slices.Equal(i.Facts, want) || i.By != "Ada Lovelace" || i.Since.IsZero() {
		t.Fatalf("Linear's facts: %+v by %q since %v, want %+v by Ada", i.Facts, i.By, i.Since, want)
	}
	// The log says which person connected it, not a machine.
	if got := logged(t, a, "lab", evConnected); len(got) != 1 || got[0] != "connection.added | Ada Lovelace | Linear | Acme" {
		t.Fatalf("activity: %q", got)
	}
	// Once used, it is spent.
	if end := providerReturns(t, a, callback, approved); end.Fragment != "connections/linear=expired" || len(fl.grants) != 1 {
		t.Fatalf("the approval used again: %s, grants %v", end, fl.grants)
	}

	// Saying no at Linear comes back as that.
	_, at = clickConnect(t, a, "lab", "linear")
	if end := providerReturns(t, a, callback, url.Values{"error": {"access_denied"}, "state": {at.Query().Get("state")}}); end.Fragment != "connections/linear=cancelled" {
		t.Fatalf("a cancelled approval: %s", end)
	}
}

func TestWithoutALinearAppTheConsoleShowsTheCommand(t *testing.T) {
	o, p := newAccounts(t, &linear.Ext{}) // a self-hosted server with no Linear app
	a, _ := signInAs(t, o, p, ada)
	a.call("POST", "orgs", true, map[string]string{"name": "lab"}, nil)
	if i := integration(t, a, "lab", "linear"); i.Connect || i.Setup != "cdrop linear install" {
		t.Fatalf("Linear: %+v, want the command that asks for an API key", i)
	}
	if code, _ := clickConnect(t, a, "lab", "linear"); code != http.StatusBadRequest {
		t.Fatalf("Connect with no Linear app: %d", code)
	}
}

func TestOnATailnetTheApprovalComesBackOnlyToTheDeviceThatStartedIt(t *testing.T) {
	ext, _ := linearApp(t)
	f := newTailnet(t, ext)
	f.start(adaLaptop, "lab", "laptop")
	a := f.console(adaLaptop)
	code, at := clickConnect(t, a, "lab", "linear")
	if code != http.StatusOK || at.Host != "linear.app" {
		t.Fatalf("Connect on a tailnet: %d %s", code, at)
	}
	approved := url.Values{"code": {"c1"}, "state": {at.Query().Get("state")}}
	callback := f.srv.URL + "/v1/linear/oauth"
	for _, other := range []*browser{f.console(bobLaptop), f.console(adaDevbox)} {
		if end := providerReturns(t, other, callback, approved); end.Fragment != "connections/linear=expired" {
			t.Fatalf("another device finishing Ada's approval: %s", end)
		}
	}
	if end := providerReturns(t, a, callback, approved); end.Fragment != "connections/linear=connected" {
		t.Fatalf("Ada's laptop finishing it: %s", end)
	}
	if !f.logged(a, "lab", evConnected, "Ada Lovelace", "Linear") {
		t.Fatal("the log does not say Ada connected Linear")
	}
}

// An owner gives the org its own Slack app from the console: the form asks what `slack setup` asks at a
// terminal, a name and the configuration token's refresh token, and the click that installs the app is
// the one there always was.
func TestAnOwnerSetsSlackUpFromTheConsole(t *testing.T) {
	fs := &fakeSlack{}
	api := httptest.NewServer(fs)
	t.Cleanup(api.Close)
	o, p := newAccounts(t, &slack.Ext{API: api.URL})
	laptop := o.join(&fakeMachine{name: "laptop"})
	link, err := laptop.WebLogin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	a, _ := signInAs(t, o, p, ada)
	if code := a.call("POST", "join/"+path.Base(link), true, nil, nil); code != http.StatusOK {
		t.Fatalf("Ada joining acme: %d", code)
	}
	i := integration(t, a, "acme", "slack")
	if i.Connected || i.Connect || len(i.Form) != 2 || i.Form[0].Value != "Drop" || !i.Form[1].Secret || i.FormLink == "" || i.Setup != "cdrop slack setup" {
		t.Fatalf("Slack before: %+v, want a form to fill in, and the command", i)
	}
	setUp := func(values map[string]string) int {
		return a.call("POST", "connections/slack/setup?org=acme", true, map[string]any{"values": values}, nil)
	}
	// The access token, pasted for the refresh token under it, is refused before Slack is asked anything.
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
	api := httptest.NewServer(fs)
	t.Cleanup(api.Close)
	o, p := newAccounts(t, &slack.Ext{API: api.URL}) // no shared app
	ctx := context.Background()
	laptop := o.join(&fakeMachine{name: "laptop"})
	// With nobody in acme yet, its machine makes the org's app without asking anyone.
	if err := laptop.Post(ctx, "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: "Lab Agents"}, nil); err != nil {
		t.Fatal(err)
	}
	link, err := laptop.WebLogin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := signInAs(t, o, p, ada)
	if code := a.call("POST", "join/"+path.Base(link), true, nil, nil); code != http.StatusOK {
		t.Fatalf("Ada joining acme: %d", code)
	}
	if i := integration(t, a, "acme", "slack"); i.Connected || !i.Connect || i.Detail != "“Lab Agents” not installed yet" || i.SetupNote != "“Lab Agents” isn't installed in a workspace yet." || len(i.Facts) != 0 {
		t.Fatalf("Slack before: %+v", i)
	}
	code, at := clickConnect(t, a, "acme", "slack")
	if code != http.StatusOK || at.Host != "slack.com" || at.Query().Get("client_id") != "own-cid" {
		t.Fatalf("Connect: %d %s, want Slack's install page for the org's own app", code, at)
	}
	end := providerReturns(t, a, o.srv.URL+"/v1/slack/oauth", url.Values{"code": {"c"}, "state": {at.Query().Get("state")}})
	if end.Fragment != "connections/slack=connected" {
		t.Fatalf("back from Slack at %s", end)
	}
	i := integration(t, a, "acme", "slack")
	if !i.Connected || i.Connect || !strings.HasPrefix(i.Detail, "Acme · “Lab Agents”") {
		t.Fatalf("Slack after: %+v", i)
	}
	if want := []extensions.Fact{{Label: "Workspace", Value: "Acme"}, {Label: "App", Value: "Lab Agents"}, {Label: "Who Reaches Agents", Value: "Anyone in the Workspace"}, {Label: "Messages to Agents", Value: "Queued"}, {Label: "Channel Messages Nobody Tagged", Value: "Not Heard (Auto Mode Off)"}}; !slices.Equal(i.Facts, want) || i.By != "Ada Lovelace" || i.Since.IsZero() || i.Setup != "" {
		t.Fatalf("Slack's facts: %+v by %q since %v setup %q, want %+v by Ada and nothing left to do", i.Facts, i.By, i.Since, i.Setup, want)
	}
	if got := logged(t, a, "acme", evConnected); len(got) != 1 || got[0] != "connection.added | Ada Lovelace | Slack | Acme" {
		t.Fatalf("activity: %q", got)
	}
}
