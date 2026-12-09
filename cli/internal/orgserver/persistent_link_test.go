package orgserver

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"contextdrop.dev/context-drop/internal/persistent"
)

// fakeDari is Dari Link's token and revocation endpoints, for the server's app, cd-app.
type fakeDari struct {
	*httptest.Server
	mu sync.Mutex
	// approved are the codes people approved, with the PKCE challenge each was asked with.
	approved map[string]string
	// plans are what the grant shares, as Dari lists them; offline makes its computer offline.
	plans   []map[string]any
	offline bool
	minted  int
	revoked []string
}

const (
	dariAppID     = "cd-app"
	dariAppSecret = "cd-secret"
	dariRefresh   = "dlk_rt_grant-of-ada"
)

func newFakeDari(t *testing.T) *fakeDari {
	d := &fakeDari{approved: map[string]string{}, plans: []map[string]any{devicePlan()}}
	d.Server = httptest.NewServer(http.HandlerFunc(d.serve))
	t.Cleanup(d.Close)
	return d
}

func devicePlan() map[string]any {
	return map[string]any{"kind": "anthropic_claude_code", "title": "Claude", "device": map[string]any{"name": "Mac mini", "online": true}}
}

// approve is the person approving at Dari: the code Dari sends back, for the challenge it was asked with.
func (d *fakeDari) approve(code, challenge string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.approved[code] = challenge
}

func (d *fakeDari) set(fn func(d *fakeDari)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	fn(d)
}

func (d *fakeDari) serve(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	refuse := func(code, why string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": why})
	}
	id, secret, ok := r.BasicAuth()
	if !ok || id != dariAppID || secret != dariAppSecret || r.FormValue("client_id") != dariAppID {
		refuse("invalid_client", "not the app")
		return
	}
	switch r.URL.Path {
	case "/v1/link/revoke":
		d.revoked = append(d.revoked, r.FormValue("token"))
		return
	case "/v1/link/token":
	default:
		http.NotFound(w, r)
		return
	}
	switch r.FormValue("grant_type") {
	case "authorization_code":
		challenge, ok := d.approved[r.FormValue("code")]
		sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
		if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != challenge || !strings.HasSuffix(r.FormValue("redirect_uri"), "/v1/agents/dari-link") {
			refuse("invalid_grant", "the code, verifier, or redirect URI is wrong")
			return
		}
		delete(d.approved, r.FormValue("code"))
	case "refresh_token":
		if r.FormValue("refresh_token") != dariRefresh || slices.Contains(d.revoked, dariRefresh) {
			refuse("invalid_grant", "revoked")
			return
		}
	default:
		refuse("unsupported_grant_type", "")
		return
	}
	d.minted++
	plans, state, reason := d.plans, "ready", ""
	if d.offline {
		plans = []map[string]any{{"kind": "anthropic_claude_code", "device": map[string]any{"name": "Mac mini", "online": false}}}
		state, reason = "unavailable", "link_device_offline"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": fmt.Sprintf("dlk_at_%d", d.minted), "token_type": "Bearer", "expires_in": 3600,
		"refresh_token": dariRefresh, "grant_id": "g1", "state": state, "reason": reason, "plans": plans, "routes": state == "ready"})
}

// linkLab is the lab, on a server with an app at a fake Dari Link, and the org's persistent agent ops on an
// Anthropic key.
func linkLab(t *testing.T) (lab, *fakeDari, *fakeWorker) {
	t.Helper()
	d := newFakeDari(t)
	agents := newAgents(t, "")
	agents.Link = persistent.DariLink{ClientID: dariAppID, ClientSecret: dariAppSecret, URL: d.URL}
	l := newLab(t, agents)
	if code := l.ada.call("POST", "agents?org=lab", true, persistent.Settings{Name: "ops", Key: "sk-ant-right"}, nil); code != http.StatusCreated {
		t.Fatalf("Ada making ops: %d", code)
	}
	return l, d, fakeWorkerOf(t, agents)
}

// connectDariLink is b clicking Connect with Dari Link for one persistent agent: where the console sends the browser.
func connectDariLink(t *testing.T, b *browser, name string) (int, *url.URL) {
	t.Helper()
	var out struct{ URL string }
	code := b.call("POST", "connections/agents/items/"+name+"/connect?org=lab", true, nil, &out)
	u, _ := url.Parse(out.URL)
	return code, u
}

func TestAPersistentAgentThinksWithAPersonsPlansThroughDariLink(t *testing.T) {
	l, d, w := linkLab(t)
	callback := l.srv.URL + "/v1/agents/dari-link"
	var page struct {
		Providers []struct {
			ID   string
			Link bool
		}
	}
	l.ada.call("GET", "agents?org=lab", true, nil, &page)
	if len(page.Providers) == 0 || page.Providers[0].ID != "dari-link" || !page.Providers[0].Link {
		t.Fatalf("the console's providers: %+v, want Dari Link first", page.Providers)
	}

	// Only whoever may change ops connects it.
	if code, _ := connectDariLink(t, l.bob, "ops"); code != http.StatusForbidden {
		t.Fatalf("Bob connecting the org's ops: %d", code)
	}
	code, at := connectDariLink(t, l.ada, "ops")
	q := at.Query()
	if code != http.StatusOK || !strings.HasPrefix(at.String(), d.URL+"/v1/link/authorize?") || q.Get("client_id") != dariAppID ||
		q.Get("redirect_uri") != callback || q.Get("response_type") != "code" || q.Get("scope") != "route" ||
		q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || !strings.HasPrefix(q.Get("state"), connectState) {
		t.Fatalf("Connect with Dari Link: %d %s, want Dari's approval page with PKCE", code, at)
	}
	d.approve("c1", q.Get("code_challenge"))
	approved := url.Values{"code": {"c1"}, "state": {q.Get("state")}}
	// Another browser with the link finishes nothing, and the one that started it finishes it once.
	if end := providerReturns(t, newBrowser(t, l.srv.URL), callback, approved); end.Fragment != "persistent/ops/model=expired" {
		t.Fatalf("another browser at the callback: %s", end)
	}
	if end := providerReturns(t, l.ada, callback, approved); end.Fragment != "persistent/ops/model=connected" {
		t.Fatalf("Ada back from Dari: %s", end)
	}
	if end := providerReturns(t, l.ada, callback, approved); end.Fragment != "persistent/ops/model=expired" {
		t.Fatalf("the same approval again: %s", end)
	}
	ops := consoleAgents(t, l.ada)["ops"]
	if ops.Model != (persistent.Model{Provider: "dari-link", Model: "dari/routing"}) || !ops.OwnKey {
		t.Fatalf("ops after connecting: %+v %v, want Dari Link connected", ops.Model, ops.OwnKey)
	}
	// The grant's tokens stay on the server.
	for _, path := range []string{"agents?org=lab", "state?org=lab"} {
		var raw json.RawMessage
		l.ada.call("GET", path, true, nil, &raw)
		if strings.Contains(string(raw), "dlk_") {
			t.Fatalf("the console's %s shows a Dari Link token: %s", path, raw)
		}
	}

	// Each message is served with a token made for it (the code's was the first), on Dari's own router.
	say := func(text string) {
		t.Helper()
		if code := l.ada.call("POST", "agents/ops/messages?org=lab", true, map[string]string{"text": text}, nil); code != http.StatusAccepted {
			t.Fatalf("messaging ops: %d", code)
		}
	}
	failed := func() string { return consoleAgents(t, l.ada)["ops"].Failed }
	say("what shipped today?")
	waitFor(t, "ops to be given the message", func() bool { return len(w.given()) == 1 })
	if got := w.given()[0]; got.Key != "dlk_at_2" || got.Model != (workerModel{Provider: "dari-link", Model: "dari/routing", BaseURL: d.URL + "/v1"}) {
		t.Fatalf("the worker was given %+v", got)
	}

	// While the computer with the plans is offline, a message gets no answer and says why; nothing else serves it.
	d.set(func(d *fakeDari) { d.offline = true })
	say("and yesterday?")
	waitFor(t, "ops to say its plans' computer is offline", func() bool { return strings.Contains(failed(), "Mac mini is offline") })
	// Once the grant shares an API key, which Dari's servers would call a provider with, it is refused too.
	d.set(func(d *fakeDari) {
		d.offline, d.plans = false, append(d.plans, map[string]any{"kind": "api_key", "title": "OpenRouter"})
	})
	say("and tomorrow?")
	waitFor(t, "ops to refuse a grant with a key", func() bool { return strings.Contains(failed(), "shares an API key") })
	if n := len(w.given()); n != 1 {
		t.Fatalf("the worker was given %d messages, want only the first", n)
	}

	// Another provider's model takes that provider's key: the grant's refresh token is never sent as one.
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, persistent.Settings{Name: "ops", Model: persistent.Model{Provider: "anthropic", Model: "claude-sonnet-5-5"}}, nil); code != http.StatusBadRequest {
		t.Fatalf("Ada choosing an Anthropic model for ops without a key: %d, want 400", code)
	}
	// Given a key of the org's instead, ops is done with the grant, and Dari is told.
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, persistent.Settings{Name: "ops", Key: "sk-ant-right"}, nil); code != http.StatusOK {
		t.Fatalf("Ada giving ops a key: %d", code)
	}
	waitFor(t, "the grant to be revoked", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return slices.Contains(d.revoked, dariRefresh)
	})
}

func TestDariLinkTakesOnlyPlansOnPeoplesComputers(t *testing.T) {
	l, d, _ := linkLab(t)
	callback := l.srv.URL + "/v1/agents/dari-link"
	d.set(func(d *fakeDari) { d.plans = append(d.plans, map[string]any{"kind": "api_key", "title": "OpenRouter"}) })
	_, at := connectDariLink(t, l.ada, "ops")
	d.approve("c1", at.Query().Get("code_challenge"))
	if end := providerReturns(t, l.ada, callback, url.Values{"code": {"c1"}, "state": {at.Query().Get("state")}}); end.Fragment != "persistent/ops/model=keys" {
		t.Fatalf("a grant that shares an API key: %s", end)
	}
	if ops := consoleAgents(t, l.ada)["ops"]; ops.Model.Provider != "anthropic" {
		t.Fatalf("ops after a grant it refused: %+v, want its Anthropic key still", ops.Model)
	}
	waitFor(t, "the refused grant to be revoked", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return slices.Contains(d.revoked, dariRefresh)
	})
	// Someone who said no at Dari is told so, and ops keeps what it had.
	_, at = connectDariLink(t, l.ada, "ops")
	if end := providerReturns(t, l.ada, callback, url.Values{"error": {"access_denied"}, "state": {at.Query().Get("state")}}); end.Fragment != "persistent/ops/model=cancelled" {
		t.Fatalf("Ada saying no at Dari: %s", end)
	}
}

func TestAPersistentAgentDisconnectedAtDariIsNoLongerConnected(t *testing.T) {
	l, d, w := linkLab(t)
	_, at := connectDariLink(t, l.ada, "ops")
	d.approve("c1", at.Query().Get("code_challenge"))
	if end := providerReturns(t, l.ada, l.srv.URL+"/v1/agents/dari-link", url.Values{"code": {"c1"}, "state": {at.Query().Get("state")}}); end.Fragment != "persistent/ops/model=connected" {
		t.Fatalf("Ada back from Dari: %s", end)
	}
	// Ada disconnects Context Drop at Dari. The next message says so, and the console offers Connect With Dari again.
	d.set(func(d *fakeDari) { d.revoked = append(d.revoked, dariRefresh) })
	if code := l.ada.call("POST", "agents/ops/messages?org=lab", true, map[string]string{"text": "what shipped today?"}, nil); code != http.StatusAccepted {
		t.Fatalf("messaging ops: %d", code)
	}
	waitFor(t, "ops to say its connection was ended", func() bool { return strings.Contains(consoleAgents(t, l.ada)["ops"].Failed, "ended at Dari") })
	if ops := consoleAgents(t, l.ada)["ops"]; ops.Model.Provider != "dari-link" || ops.OwnKey {
		t.Fatalf("ops after Dari ended its connection: %+v connected=%v, want Dari Link, not connected", ops.Model, ops.OwnKey)
	}
	if n := len(w.given()); n != 0 {
		t.Fatalf("the worker was given %d messages", n)
	}
	// Connected again, what went wrong before is no longer shown.
	_, at = connectDariLink(t, l.ada, "ops")
	d.approve("c2", at.Query().Get("code_challenge"))
	if end := providerReturns(t, l.ada, l.srv.URL+"/v1/agents/dari-link", url.Values{"code": {"c2"}, "state": {at.Query().Get("state")}}); end.Fragment != "persistent/ops/model=connected" {
		t.Fatalf("Ada back from Dari again: %s", end)
	}
	if ops := consoleAgents(t, l.ada)["ops"]; !ops.OwnKey || ops.Failed != "" {
		t.Fatalf("ops connected again: connected=%v failed=%q", ops.OwnKey, ops.Failed)
	}
}
