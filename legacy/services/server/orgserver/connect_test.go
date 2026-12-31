package orgserver

import (
	"context"
	"net/http"
	"net/url"
	"path"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/services/server/orgserver/logintest"
)

// integration is how the console shows a connection to someone in org.
func integration(t *testing.T, b *browser, org, name string) sdk.Summary {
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
	return sdk.Summary{}
}

// clickConnect is an owner clicking Connect: it returns where the console sends the browser.
func clickConnect(t *testing.T, b *browser, org, name string) (int, *url.URL) {
	t.Helper()
	var out struct{ URL string }
	code := b.call("POST", "connections/"+name+"/connect?org="+org, true, nil, &out)
	u, _ := url.Parse(out.URL)
	return code, u
}

// providerReturns is the provider sending the browser back to the server's callback with query.
func providerReturns(t *testing.T, b *browser, callback string, query url.Values) *url.URL {
	t.Helper()
	resp, err := b.c.Get(callback + "?" + query.Encode())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.Request.URL
}

func TestAnOwnerConnectsAnExtensionFromTheConsoleInOneClick(t *testing.T) {
	ext := newFakeExt("tracker", "Tracker")
	o, p := newAccounts(t, ext)
	base := o.srv.URL
	console := strings.Replace(base, "127.0.0.1", "localhost", 1)
	o.server.ConsoleURL = console
	callback := base + "/v1/tracker/oauth"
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

	if i := integration(t, a, "lab", "tracker"); i.Connected || !i.Connect {
		t.Fatalf("before: %+v, want one click away", i)
	}
	if code, _ := clickConnect(t, b, "lab", "tracker"); code != http.StatusForbidden {
		t.Fatalf("a member clicking Connect: %d", code)
	}
	code, at := clickConnect(t, a, "lab", "tracker")
	state := at.Query().Get("state")
	if code != http.StatusOK || at.Host != "provider.example" || !strings.HasPrefix(state, connectState) {
		t.Fatalf("Connect: %d %s", code, at)
	}
	approved := url.Values{"code": {"c1"}, "state": {state}}

	// Forwarded callback links from another browser connect nothing.
	if end := providerReturns(t, b, callback, approved); end.Fragment != "connections/tracker=expired" {
		t.Fatalf("Bob opening Ada's approval: ended at %s", end)
	}
	if end := providerReturns(t, newBrowser(t, console), callback, approved); end.Fragment != "connections/tracker=expired" {
		t.Fatalf("a stranger opening Ada's approval: ended at %s", end)
	}
	end := providerReturns(t, a, callback, approved)
	if end.String() != console+"/?org=lab#connections/tracker=connected" {
		t.Fatalf("Ada back from provider at %s", end)
	}
	if i := integration(t, a, "lab", "tracker"); !i.Connected || i.Connect {
		t.Fatalf("after connect: %+v", i)
	}
	if got := logged(t, a, "lab", evConnected); len(got) != 1 || got[0] != "connection.added | Ada Lovelace | Tracker | Acme" {
		t.Fatalf("activity: %q", got)
	}
	// Spent state cannot be reused.
	if end := providerReturns(t, a, callback, approved); end.Fragment != "connections/tracker=expired" {
		t.Fatalf("reused state: %s", end)
	}
	// Cancelled approval maps to #connections/<name>=cancelled.
	_, at = clickConnect(t, a, "lab", "tracker")
	if end := providerReturns(t, a, callback, url.Values{"error": {"access_denied"}, "state": {at.Query().Get("state")}}); end.Fragment != "connections/tracker=cancelled" {
		t.Fatalf("cancelled approval: %s", end)
	}
}

func TestAnOwnerSetsUpAndDisconnectsAConfigurableExtensionFromTheConsole(t *testing.T) {
	ext := newFakeExt("chat", "TeamChat")
	ext.connectable = false
	o, p := newAccounts(t, ext)
	a, _ := signInAs(t, o, p, ada)
	a.call("POST", "orgs", true, map[string]string{"name": "lab"}, nil)
	if i := integration(t, a, "lab", "chat"); i.Connect || i.Setup != "cdrop chat setup" {
		t.Fatalf("before: %+v", i)
	}
	if code, _ := clickConnect(t, a, "lab", "chat"); code != http.StatusBadRequest {
		t.Fatalf("Connect when not connectable: %d", code)
	}
	if code := a.call("POST", "connections/chat/setup?org=lab", true, map[string]any{"values": map[string]string{"token": "bad"}}, nil); code != http.StatusBadRequest {
		t.Fatalf("bad setup token: %d", code)
	}
	if code := a.call("POST", "connections/chat/setup?org=lab", true, map[string]any{"values": map[string]string{"token": "good"}}, nil); code != http.StatusOK {
		t.Fatalf("good setup token: %d", code)
	}
	if i := integration(t, a, "lab", "chat"); !i.Connected {
		t.Fatalf("after setup: %+v", i)
	}
	if code := a.call("DELETE", "connections/chat?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatalf("disconnect: %d", code)
	}
	if i := integration(t, a, "lab", "chat"); i.Connected {
		t.Fatalf("after disconnect: %+v", i)
	}
}

func TestOnATailnetTheApprovalComesBackOnlyToTheDeviceThatStartedIt(t *testing.T) {
	ext := newFakeExt("tracker", "Tracker")
	f := newTailnet(t, ext)
	f.start(adaLaptop, "lab", "laptop")
	a := f.console(adaLaptop)
	code, at := clickConnect(t, a, "lab", "tracker")
	if code != http.StatusOK || at.Host != "provider.example" {
		t.Fatalf("Connect on a tailnet: %d %s", code, at)
	}
	approved := url.Values{"code": {"c1"}, "state": {at.Query().Get("state")}}
	callback := f.srv.URL + "/v1/tracker/oauth"
	for _, other := range []*browser{f.console(bobLaptop), f.console(adaDevbox)} {
		if end := providerReturns(t, other, callback, approved); end.Fragment != "connections/tracker=expired" {
			t.Fatalf("another device finishing Ada's approval: %s", end)
		}
	}
	if end := providerReturns(t, a, callback, approved); end.Fragment != "connections/tracker=connected" {
		t.Fatalf("Ada's laptop finishing it: %s", end)
	}
	if !f.logged(a, "lab", evConnected, "Ada Lovelace", "Tracker") {
		t.Fatal("the log does not say Ada connected Tracker")
	}
}

type catalogClaim struct{ *fakeExt }

func (e catalogClaim) Summary(ctx context.Context, org string) sdk.Summary {
	sum := e.fakeExt.Summary(ctx, org)
	sum.ReposEndpoint = "claimed/catalog"
	return sum
}

func TestConnectionSummaryCannotClaimRepositoryCatalog(t *testing.T) {
	l := newLab(t, &catalogClaim{newFakeExt("tracker", "Tracker")})
	if got := integration(t, l.ada, "lab", "tracker").ReposEndpoint; got != "" {
		t.Fatalf("non-provider advertised %q", got)
	}
}
