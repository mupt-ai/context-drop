package orgserver

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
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
	// plans are what the grant shares, as Dari lists them, and models what it serves any app, with what Dari
	// says of some of them (deprecated, context_window) in about. state and reason are the grant's, "ready" when
	// empty; routes is whether Dari routes for it, true when nil, and window the largest prompt routing takes.
	routers       []map[string]any
	plans         []map[string]any
	models        []string
	about         map[string]map[string]any
	state, reason string
	routes        *bool
	window        int
	// down makes the token endpoint fail as a server; rotate makes refreshes hand out a new refresh token.
	down    bool
	rotate  bool
	minted  int
	revoked []string
	// refresh is the grant's refresh token now.
	refresh string
}

const (
	dariAppID     = "cd-app"
	dariAppSecret = "cd-secret"
	dariRefresh   = "dlk_rt_grant-of-ada"
)

func newFakeDari(t *testing.T) *fakeDari {
	d := &fakeDari{approved: map[string]string{}, plans: []map[string]any{keptPlan()}, models: []string{"dari/model/openai/gpt-5.5"}, refresh: dariRefresh}
	d.Server = httptest.NewServer(http.HandlerFunc(d.serve))
	t.Cleanup(d.Close)
	return d
}

// keptPlan is a ChatGPT plan whose sign-in Dari keeps: it serves any app, at any hour.
func keptPlan() map[string]any {
	return map[string]any{"id": "p1", "kind": "openai_codex", "title": "ChatGPT", "kept_by": "dari", "client": nil, "state": "ready"}
}

// devicePlan is a Grok plan kept on Ada's Mac mini: it serves only while that computer is on.
func devicePlan() map[string]any {
	return map[string]any{"id": "p2", "kind": "xai_grok", "title": "Grok", "kept_by": "device", "client": nil,
		"device": map[string]any{"name": "Mac mini", "online": true}}
}

// claudeOnDevice is a Claude plan kept on Ada's Mac mini: it serves only Claude Code, never a persistent agent.
func claudeOnDevice() map[string]any {
	return map[string]any{"id": "p3", "kind": "anthropic_claude_code", "title": "Claude", "kept_by": "device", "client": "claude_code",
		"device": map[string]any{"name": "Mac mini", "online": false}}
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

func (d *fakeDari) wasRevoked(token string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Contains(d.revoked, token)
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
	if d.down {
		http.Error(w, "upstream connect error", http.StatusBadGateway)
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
		d.refresh = dariRefresh
	case "refresh_token":
		if r.FormValue("refresh_token") != d.refresh || slices.Contains(d.revoked, d.refresh) {
			refuse("invalid_grant", "revoked")
			return
		}
		if d.rotate {
			d.refresh = fmt.Sprintf("dlk_rt_turned-%d", d.minted)
		}
	default:
		refuse("unsupported_grant_type", "")
		return
	}
	d.minted++
	state := d.state
	if state == "" {
		state = "ready"
	}
	models := []map[string]any{}
	for _, m := range d.models {
		model := map[string]any{"id": m, "name": m, "client": nil}
		maps.Copy(model, d.about[m])
		models = append(models, model)
	}
	routes := state == "ready"
	if d.routes != nil {
		routes = *d.routes
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": fmt.Sprintf("dlk_at_%d", d.minted), "token_type": "Bearer", "expires_in": 3600,
		"refresh_token": d.refresh, "grant_id": "g1", "scope": "route", "state": state, "reason": nilIfEmpty(d.reason), "available_at": nil,
		"routers": d.routers, "plans": d.plans, "models": models, "routes": routes, "routing_context_window": d.window})
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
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

// linkConnected is Ada connecting ops with Dari Link and approving at Dari, which sends her back with code.
func linkConnected(t *testing.T, l lab, d *fakeDari, code string) string {
	t.Helper()
	_, at := connectDariLink(t, l.ada, "ops")
	d.approve(code, at.Query().Get("code_challenge"))
	return providerReturns(t, l.ada, l.srv.URL+"/v1/agents/dari-link", url.Values{"code": {code}, "state": {at.Query().Get("state")}}).Fragment
}

// say is Ada messaging ops.
func say(t *testing.T, l lab, text string) {
	t.Helper()
	if code := l.ada.call("POST", "agents/ops/messages?org=lab", true, map[string]string{"text": text}, nil); code != http.StatusAccepted {
		t.Fatalf("messaging ops: %d", code)
	}
}

// failedWith waits for ops's last message to have failed for want.
func failedWith(t *testing.T, l lab, want string) {
	t.Helper()
	waitFor(t, "ops to say "+want, func() bool { return strings.Contains(consoleAgents(t, l.ada)["ops"].Failed, want) })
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
	// Dari keeps the plans' sign-ins, never the person's computer; it offers only plans that serve any app, so no
	// Claude or Muse plan, and no API key.
	if q.Get("keep") != "dari" || q.Get("plans") != "openai_codex xai_grok opencode_go vercel_token_pass" {
		t.Fatalf("Connect with Dari Link asks Dari to keep %q and offer %q", q.Get("keep"), q.Get("plans"))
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
	// It starts on the first model of the plans the grant shares: Dari's router is the person's to pick.
	ops := consoleAgents(t, l.ada)["ops"]
	if ops.Model != (persistent.Model{Provider: "dari-link", Model: "dari/model/openai/gpt-5.5"}) || !ops.OwnKey {
		t.Fatalf("ops after connecting: %+v %v, want Dari Link connected, on its plan's model", ops.Model, ops.OwnKey)
	}
	// The grant's tokens stay on the server.
	for _, path := range []string{"agents?org=lab", "state?org=lab"} {
		var raw json.RawMessage
		l.ada.call("GET", path, true, nil, &raw)
		if strings.Contains(string(raw), "dlk_") {
			t.Fatalf("the console's %s shows a Dari Link token: %s", path, raw)
		}
	}

	// Each message is served with a token made for it (the code's was the first), at Dari.
	say(t, l, "what shipped today?")
	waitFor(t, "ops to be given the message", func() bool { return len(w.given()) == 1 })
	if got := w.given()[0]; got.Key != "dlk_at_2" || got.Model != (workerModel{Provider: "dari-link", Model: "dari/model/openai/gpt-5.5", BaseURL: d.URL + "/v1"}) {
		t.Fatalf("the worker was given %+v", got)
	}

	// Once the grant shares an API key, which Dari's servers would call a provider with, it is refused, and
	// nothing else serves the message.
	d.set(func(d *fakeDari) {
		d.plans = append(d.plans, map[string]any{"kind": "api_key", "title": "OpenRouter", "client": nil})
	})
	say(t, l, "and tomorrow?")
	failedWith(t, l, "shares an API key")
	if n := len(w.given()); n != 1 {
		t.Fatalf("the worker was given %d messages, want only the first", n)
	}

	// Another provider's model takes that provider's key: the grant's refresh token is never sent as one.
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, persistent.Settings{Name: "ops", Model: persistent.Model{Provider: "anthropic", Model: "claude-sonnet-5-5"}}, nil); code != http.StatusBadRequest {
		t.Fatalf("Ada choosing an Anthropic model for ops without a key: %d, want 400", code)
	}
	// Given a key of the org's instead, ops is off Ada's connection, which stays hers for her next agent: Dari is
	// told nothing.
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, persistent.Settings{Name: "ops", Key: "sk-ant-right"}, nil); code != http.StatusOK {
		t.Fatalf("Ada giving ops a key: %d", code)
	}
	if ops := consoleAgents(t, l.ada)["ops"]; ops.Model.Provider != "anthropic" || ops.KeyFrom != "" {
		t.Fatalf("ops given a key of its own: %+v from %q", ops.Model, ops.KeyFrom)
	}
	if d.wasRevoked(dariRefresh) {
		t.Fatal("giving one agent another key ended Ada's connection with Dari")
	}
}

func TestDariLinkSaysWhyAGrantCantServeAMessage(t *testing.T) {
	l, d, w := linkLab(t)
	if end := linkConnected(t, l, d, "c1"); end != "persistent/ops/model=connected" {
		t.Fatalf("Ada back from Dari: %s", end)
	}
	// reconnect is why the console offers Reconnect, where only reconnecting serves the grant: never for a limit.
	for _, c := range []struct {
		name      string
		set       func(d *fakeDari)
		want      string
		reconnect string
	}{
		// A plan added at Dari on a computer, not kept by Dari, would stop whenever that computer is off: it is
		// connected again for Dari to keep, even while the computer is on.
		{"it shares a plan kept on a computer", func(d *fakeDari) {
			d.plans, d.state, d.reason = []map[string]any{keptPlan(), devicePlan()}, "", ""
		}, "shares Grok (Mac mini) kept on your computer", "device"},
		// With a key shared too, the key is what it says, and Reconnect, which would leave the key shared, isn't offered.
		{"it shares a plan kept on a computer and an API key", func(d *fakeDari) {
			d.plans, d.state, d.reason = []map[string]any{devicePlan(), {"kind": "api_key", "title": "OpenRouter", "client": nil}}, "", ""
		}, "now shares an API key", ""},
		// Dari stopped keeping the plan where it was, or the provider ended the sign-in Dari kept: it is signed in again.
		{"Dari moved the plan", func(d *fakeDari) {
			p := keptPlan()
			p["state"], p["reason"] = "unavailable", "plan_moved"
			d.plans, d.state, d.reason = []map[string]any{p}, "unavailable", "plan_moved"
		}, "ChatGPT must be signed in again", "sign_in"},
		{"the provider ended the sign-in", func(d *fakeDari) {
			p := keptPlan()
			p["state"], p["reason"], p["needs_reconnect"] = "unavailable", "credentials_missing", true
			d.plans, d.state, d.reason = []map[string]any{p}, "unavailable", "credentials_missing"
		}, "ChatGPT must be signed in again", "sign_in"},
		{"the plan is at its limit", func(d *fakeDari) {
			d.plans, d.state, d.reason = []map[string]any{keptPlan()}, "unavailable", "subscription_exhausted"
		}, "at their usage limits", ""},
		{"the person's limit is used", func(d *fakeDari) {
			d.plans, d.state, d.reason = []map[string]any{keptPlan()}, "unavailable", "grant_budget_exhausted"
		}, "the most you allowed it", ""},
		// The connection shares no plan now: connecting again chooses the plans at Dari.
		{"it shares no plan now", func(d *fakeDari) {
			d.plans, d.state, d.reason = []map[string]any{keptPlan()}, "unavailable", "model_not_granted"
		}, "shares no plan now", "no_plan"},
		// A Claude plan serves only Claude Code's own requests, never a persistent agent's.
		{"it shares only a Claude plan", func(d *fakeDari) {
			d.plans, d.state, d.reason = []map[string]any{{"kind": "anthropic_claude_code", "title": "Claude", "client": "claude_code"}}, "", ""
		}, "shares no plan it can use", ""},
		{"Dari can't make a token", func(d *fakeDari) {
			d.plans, d.state, d.reason, d.down = []map[string]any{keptPlan()}, "", "", true
		}, "Dari Link refused: 502", ""},
	} {
		d.set(c.set)
		say(t, l, c.name)
		failedWith(t, l, c.want)
		var listed struct{ Reconnect string }
		code := l.ada.call("GET", "agents/ops/link-models?org=lab", true, nil, &listed)
		if d.down {
			if code != http.StatusBadGateway {
				t.Fatalf("%s: the models ops may think with: %d, want 502", c.name, code)
			}
			continue
		}
		if code != http.StatusOK || listed.Reconnect != c.reconnect {
			t.Fatalf("%s: the models ops may think with: %d, reconnect %q, want %q", c.name, code, listed.Reconnect, c.reconnect)
		}
	}
	if n := len(w.given()); n != 0 {
		t.Fatalf("the worker was given %d messages, want none", n)
	}

	// Back to serving, ops answers again, and what went wrong is no longer shown. A Claude plan kept on a computer
	// that is off is no matter: it never serves ops, which thinks with the ChatGPT plan Dari keeps.
	d.set(func(d *fakeDari) {
		d.plans, d.state, d.reason, d.down = []map[string]any{keptPlan(), claudeOnDevice()}, "", "", false
	})
	say(t, l, "and now?")
	waitFor(t, "ops to be given the message", func() bool { return len(w.given()) == 1 })
	var listed struct{ Reconnect string }
	if code := l.ada.call("GET", "agents/ops/link-models?org=lab", true, nil, &listed); code != http.StatusOK || listed.Reconnect != "" {
		t.Fatalf("the models ops may think with beside a Claude plan on a computer: %d, reconnect %q", code, listed.Reconnect)
	}
}

func TestDariLinkServesAPersonWithoutAutoroutingOnAModelOfTheirPlan(t *testing.T) {
	l, d, w := linkLab(t)
	if end := linkConnected(t, l, d, "c1"); end != "persistent/ops/model=connected" {
		t.Fatalf("Ada back from Dari: %s", end)
	}
	// Ada picks Dari's router, then Dari won't route among the plan's models for her, so ops asks for the first
	// it serves.
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, persistent.Settings{Name: "ops", Model: persistent.Model{Provider: "dari-link", Model: "dari/routing"}}, nil); code != http.StatusOK {
		t.Fatalf("Ada picking Dari's router: %d", code)
	}
	no := false
	d.set(func(d *fakeDari) {
		d.routes, d.models = &no, []string{"dari/model/openai/gpt-5.5", "dari/model/openai/gpt-5.5-mini"}
	})
	say(t, l, "what shipped today?")
	waitFor(t, "ops to be given the message", func() bool { return len(w.given()) == 1 })
	if got := w.given()[0].Model; got != (workerModel{Provider: "dari-link", Model: "dari/model/openai/gpt-5.5", BaseURL: d.URL + "/v1"}) {
		t.Fatalf("the worker was given %+v, want the plan's first model", got)
	}
	// One that serves no model at all says so.
	d.set(func(d *fakeDari) { d.models = nil })
	say(t, l, "and yesterday?")
	failedWith(t, l, "serve no model now")
	// The console still shows the agent on Dari's router, as Ada picked.
	if ops := consoleAgents(t, l.ada)["ops"]; ops.Model != (persistent.Model{Provider: "dari-link", Model: "dari/routing"}) {
		t.Fatalf("ops: %+v", ops.Model)
	}
}

func TestAPersonPicksWhichOfTheirPlansModelsADariLinkAgentThinksWith(t *testing.T) {
	l, d, w := linkLab(t)
	gpt, mini, grok := "dari/model/openai/gpt-5.5", "dari/model/openai/gpt-5.5-mini", "dari/model/xai/grok-4.7"
	chatgpt, grokPlan := keptPlan(), map[string]any{"id": "p2", "kind": "xai_grok", "title": "Grok", "kept_by": "dari", "client": nil}
	chatgpt["models"] = []map[string]any{{"id": gpt, "name": "GPT-5.5"}, {"id": mini, "name": "GPT-5.5 Mini"}}
	grokPlan["models"] = []map[string]any{{"id": grok, "name": "Grok 4.7"}}
	d.set(func(d *fakeDari) { d.plans, d.models = []map[string]any{chatgpt, grokPlan}, []string{gpt, mini, grok} })
	// Put on Dari Link before it is connected, ops starts on the first model of the plans once it is: Dari's
	// router is for Ada to pick.
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, persistent.Settings{Name: "ops", Model: persistent.Model{Provider: "dari-link"}}, nil); code != http.StatusOK {
		t.Fatalf("Ada choosing Dari Link for ops: %d", code)
	}
	if end := linkConnected(t, l, d, "c1"); end != "persistent/ops/model=connected" {
		t.Fatalf("Ada back from Dari: %s", end)
	}
	if ops := consoleAgents(t, l.ada)["ops"]; ops.Model.Model != gpt {
		t.Fatalf("ops once connected: %+v, want the plan's first model", ops.Model)
	}

	// The console offers Dari's router and each plan's models, as Dari says the grant serves them now.
	var offered struct{ Models []persistent.LinkChoice }
	if code := l.ada.call("GET", "agents/ops/link-models?org=lab", true, nil, &offered); code != http.StatusOK {
		t.Fatalf("the models ops may think with: %d", code)
	}
	want := []persistent.LinkChoice{{ID: "dari/routing", Name: "Dari Router"}, {ID: gpt, Name: "GPT-5.5", Plan: "ChatGPT"},
		{ID: mini, Name: "GPT-5.5 Mini", Plan: "ChatGPT"}, {ID: grok, Name: "Grok 4.7", Plan: "Grok"}}
	if !slices.Equal(offered.Models, want) {
		t.Fatalf("the models ops may think with: %+v, want %+v", offered.Models, want)
	}
	if code := l.bob.call("GET", "agents/ops/link-models?org=lab", true, nil, nil); code != http.StatusForbidden {
		t.Fatalf("Bob listing the org's ops's models: %d", code)
	}

	// Ada picks Grok's model, naming only the model as `cdrop agent edit --model` does, and ops asks Dari for it.
	// Asking Dari whether the grant serves it turns the refresh token over, and the one Dari handed out is kept.
	d.set(func(d *fakeDari) { d.rotate = true })
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, persistent.Settings{Name: "ops", Model: persistent.Model{Model: grok}}, nil); code != http.StatusOK {
		t.Fatalf("Ada picking %s: %d", grok, code)
	}
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, persistent.Settings{Name: "ops", Model: persistent.Model{Provider: "dari-link", Model: "dari/model/google/gemini-4"}}, nil); code != http.StatusBadRequest {
		t.Fatalf("Ada picking a model no plan of hers serves: %d, want 400", code)
	}
	if ops := consoleAgents(t, l.ada)["ops"]; ops.Model != (persistent.Model{Provider: "dari-link", Model: grok}) || !ops.OwnKey {
		t.Fatalf("ops: %+v connected=%v", ops.Model, ops.OwnKey)
	}
	say(t, l, "what shipped today?")
	waitFor(t, "ops to be given the message", func() bool { return len(w.given()) == 1 })
	if got := w.given()[0].Model; got != (workerModel{Provider: "dari-link", Model: grok, BaseURL: d.URL + "/v1"}) {
		t.Fatalf("the worker was given %+v", got)
	}

	// Signing the plans in again keeps the model while the new grant serves it.
	d.set(func(d *fakeDari) { d.rotate = false })
	if end := linkConnected(t, l, d, "c2"); end != "persistent/ops/model=connected" {
		t.Fatalf("Ada reconnecting: %s", end)
	}
	waitFor(t, "the old grant to be revoked", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return len(d.revoked) == 1
	})
	d.set(func(d *fakeDari) { d.revoked = nil })
	if ops := consoleAgents(t, l.ada)["ops"]; ops.Model.Model != grok {
		t.Fatalf("ops after reconnecting: %+v", ops.Model)
	}
	// So does connecting again once Dari ended the connection.
	d.set(func(d *fakeDari) { d.revoked = append(d.revoked, dariRefresh) })
	say(t, l, "still there?")
	failedWith(t, l, "ended at Dari")
	d.set(func(d *fakeDari) { d.revoked = nil })
	if end := linkConnected(t, l, d, "c3"); end != "persistent/ops/model=connected" {
		t.Fatalf("Ada connecting again: %s", end)
	}
	if ops := consoleAgents(t, l.ada)["ops"]; ops.Model.Model != grok {
		t.Fatalf("ops connected again: %+v", ops.Model)
	}

	// Once Dari no longer serves it, a message says so, and nothing else is asked for in its place.
	d.set(func(d *fakeDari) { d.plans, d.models = []map[string]any{chatgpt}, []string{gpt, mini} })
	say(t, l, "and tomorrow?")
	failedWith(t, l, "no longer serve grok-4.7")
	if n := len(w.given()); n != 1 {
		t.Fatalf("the worker was given %d messages, want only the first", n)
	}

	// Back on Dari's router, Dari picks among the plans' models again.
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, persistent.Settings{Name: "ops", Model: persistent.Model{Provider: "dari-link", Model: "dari/routing"}}, nil); code != http.StatusOK {
		t.Fatalf("Ada picking Dari's router: %d", code)
	}
	say(t, l, "and now?")
	waitFor(t, "ops to be given the message", func() bool { return len(w.given()) == 2 })
	if got := w.given()[1].Model.Model; got != "dari/routing" {
		t.Fatalf("the worker was asked for %s, want Dari's router", got)
	}
}

// Dari keeps serving a model it deprecated, such as one a newer version replaced, but no longer offers it; and it
// says the largest prompt it takes for each model and for its router, which the worker compacts against.
func TestDariLinkOffersNoDeprecatedModelAndSaysHowLongAPromptItTakes(t *testing.T) {
	l, d, w := linkLab(t)
	old, cur := "dari/model/openai/gpt-6.2-astra", "dari/model/openai/gpt-6.3-astra"
	chatgpt := keptPlan()
	chatgpt["models"] = []map[string]any{{"id": old, "name": "GPT-6.2 Astra", "deprecated": true, "context_window": 272_000},
		{"id": cur, "name": "GPT-6.3 Astra", "context_window": 272_000}}
	d.set(func(d *fakeDari) {
		d.plans, d.models, d.window = []map[string]any{chatgpt}, []string{old, cur}, 400_000
		d.about = map[string]map[string]any{old: {"deprecated": true, "context_window": 272_000}, cur: {"context_window": 272_000}}
	})
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, persistent.Settings{Name: "ops", Model: persistent.Model{Provider: "dari-link"}}, nil); code != http.StatusOK {
		t.Fatalf("Ada choosing Dari Link for ops: %d", code)
	}
	if end := linkConnected(t, l, d, "c1"); end != "persistent/ops/model=connected" {
		t.Fatalf("Ada back from Dari: %s", end)
	}
	if ops := consoleAgents(t, l.ada)["ops"]; ops.Model.Model != cur {
		t.Fatalf("ops once connected: %+v, want the first model Dari still offers", ops.Model)
	}
	offered := func() []persistent.LinkChoice {
		t.Helper()
		var out struct{ Models []persistent.LinkChoice }
		if code := l.ada.call("GET", "agents/ops/link-models?org=lab", true, nil, &out); code != http.StatusOK {
			t.Fatalf("the models ops may think with: %d", code)
		}
		return out.Models
	}
	router := persistent.LinkChoice{ID: "dari/routing", Name: "Dari Router"}
	if got, want := offered(), []persistent.LinkChoice{router, {ID: cur, Name: "GPT-6.3 Astra", Plan: "ChatGPT"}}; !slices.Equal(got, want) {
		t.Fatalf("the models ops may think with: %+v, want %+v", got, want)
	}
	say(t, l, "what shipped today?")
	waitFor(t, "ops to be given the message", func() bool { return len(w.given()) == 1 })
	if got := w.given()[0].Model; got != (workerModel{Provider: "dari-link", Model: cur, BaseURL: d.URL + "/v1", ContextWindow: 272_000}) {
		t.Fatalf("the worker was given %+v", got)
	}

	// Named anyway, as `cdrop agent edit --model` does, the deprecated model is served, and offered while ops has it.
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, persistent.Settings{Name: "ops", Model: persistent.Model{Model: old}}, nil); code != http.StatusOK {
		t.Fatalf("Ada naming %s: %d", old, code)
	}
	if got, want := offered(), []persistent.LinkChoice{router, {ID: old, Name: "GPT-6.2 Astra", Plan: "ChatGPT"}, {ID: cur, Name: "GPT-6.3 Astra", Plan: "ChatGPT"}}; !slices.Equal(got, want) {
		t.Fatalf("the models ops may think with on %s: %+v, want %+v", old, got, want)
	}

	// On Dari's router, the worker compacts against the largest prompt the router takes.
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, persistent.Settings{Name: "ops", Model: persistent.Model{Model: "dari/routing"}}, nil); code != http.StatusOK {
		t.Fatalf("Ada picking Dari's router: %d", code)
	}
	say(t, l, "and now?")
	waitFor(t, "ops to be given the message", func() bool { return len(w.given()) == 2 })
	if got := w.given()[1].Model; got != (workerModel{Provider: "dari-link", Model: "dari/routing", BaseURL: d.URL + "/v1", ContextWindow: 400_000}) {
		t.Fatalf("the worker was given %+v", got)
	}

	// Where Dari stops routing for Ada, ops is served the first model Dari offers, not the deprecated one listed first.
	no := false
	d.set(func(d *fakeDari) { d.routes = &no })
	say(t, l, "and without the router?")
	waitFor(t, "ops to be given the message", func() bool { return len(w.given()) == 3 })
	if got := w.given()[2].Model; got != (workerModel{Provider: "dari-link", Model: cur, BaseURL: d.URL + "/v1", ContextWindow: 272_000}) {
		t.Fatalf("the worker was given %+v", got)
	}
}

func TestDariLinkKeepsARefreshTokenThatTurnsOver(t *testing.T) {
	l, d, w := linkLab(t)
	if end := linkConnected(t, l, d, "c1"); end != "persistent/ops/model=connected" {
		t.Fatalf("Ada back from Dari: %s", end)
	}
	d.set(func(d *fakeDari) { d.rotate = true })
	for i, text := range []string{"one", "two", "three"} {
		say(t, l, text)
		waitFor(t, "ops to be given the message", func() bool { return len(w.given()) == i+1 })
	}
	// Each refresh was made with the token the one before handed out: Dari would refuse an old one.
	if ops := consoleAgents(t, l.ada)["ops"]; ops.Failed != "" || !ops.OwnKey {
		t.Fatalf("ops after its token turned over: failed=%q connected=%v", ops.Failed, ops.OwnKey)
	}
}

func TestDariLinkTakesOnlyPlansThatServeAPersistentAgent(t *testing.T) {
	l, d, _ := linkLab(t)
	callback := l.srv.URL + "/v1/agents/dari-link"
	for _, c := range []struct {
		name  string
		plans []map[string]any
		want  string
	}{
		{"an API key", []map[string]any{keptPlan(), {"kind": "api_key", "title": "OpenRouter", "client": nil}}, "keys"},
		{"a plan kept on a computer", []map[string]any{keptPlan(), devicePlan()}, "device"},
		// The key is what it is refused for, whichever Dari lists first: reconnecting would leave it shared.
		{"a plan kept on a computer, then an API key", []map[string]any{devicePlan(), {"kind": "api_key", "title": "OpenRouter", "client": nil}}, "keys"},
		{"only a Claude plan", []map[string]any{{"kind": "anthropic_claude_code", "title": "Claude", "client": "claude_code"}}, "noplans"},
		{"nothing", []map[string]any{}, "noplans"},
	} {
		d.set(func(d *fakeDari) { d.plans, d.revoked = c.plans, nil })
		if end := linkConnected(t, l, d, "c-"+c.want); end != "persistent/ops/model="+c.want {
			t.Fatalf("a grant that shares %s: %s", c.name, end)
		}
		if ops := consoleAgents(t, l.ada)["ops"]; ops.Model.Provider != "anthropic" {
			t.Fatalf("ops after a grant it refused: %+v, want its Anthropic key still", ops.Model)
		}
		waitFor(t, "the refused grant to be revoked", func() bool { return d.wasRevoked(dariRefresh) })
	}
	// A code Dari won't trade, and Dari not answering, fail without changing ops.
	_, at := connectDariLink(t, l.ada, "ops")
	if end := providerReturns(t, l.ada, callback, url.Values{"code": {"never-approved"}, "state": {at.Query().Get("state")}}); end.Fragment != "persistent/ops/model=failed" {
		t.Fatalf("a code Dari refuses: %s", end)
	}
	d.set(func(d *fakeDari) { d.plans, d.down = []map[string]any{keptPlan()}, true })
	if end := linkConnected(t, l, d, "c-down"); end != "persistent/ops/model=failed" {
		t.Fatalf("Dari down at the callback: %s", end)
	}
	// Someone who said no at Dari is told so, and ops keeps what it had.
	_, at = connectDariLink(t, l.ada, "ops")
	if end := providerReturns(t, l.ada, callback, url.Values{"error": {"access_denied"}, "state": {at.Query().Get("state")}}); end.Fragment != "persistent/ops/model=cancelled" {
		t.Fatalf("Ada saying no at Dari: %s", end)
	}
	if ops := consoleAgents(t, l.ada)["ops"]; ops.Model.Provider != "anthropic" || !ops.OwnKey {
		t.Fatalf("ops after connections that failed: %+v", ops.Model)
	}
}

func TestAPersistentAgentDisconnectedAtDariIsNoLongerConnected(t *testing.T) {
	l, d, w := linkLab(t)
	if end := linkConnected(t, l, d, "c1"); end != "persistent/ops/model=connected" {
		t.Fatalf("Ada back from Dari: %s", end)
	}
	// Ada disconnects Context Drop at Dari. The next message says so, and the console offers Connect With Dari again.
	d.set(func(d *fakeDari) { d.revoked = append(d.revoked, dariRefresh) })
	say(t, l, "what shipped today?")
	failedWith(t, l, "ended at Dari")
	if ops := consoleAgents(t, l.ada)["ops"]; ops.Model.Provider != "dari-link" || ops.OwnKey {
		t.Fatalf("ops after Dari ended its connection: %+v connected=%v, want Dari Link, not connected", ops.Model, ops.OwnKey)
	}
	// Until it is connected again, each message says it isn't, without asking Dari.
	say(t, l, "and yesterday?")
	failedWith(t, l, "isn't connected with Dari")
	if n := len(w.given()); n != 0 {
		t.Fatalf("the worker was given %d messages", n)
	}
	// Connected again, what went wrong before is no longer shown.
	d.set(func(d *fakeDari) { d.revoked = nil })
	if end := linkConnected(t, l, d, "c2"); end != "persistent/ops/model=connected" {
		t.Fatalf("Ada back from Dari again: %s", end)
	}
	if ops := consoleAgents(t, l.ada)["ops"]; !ops.OwnKey || ops.Failed != "" {
		t.Fatalf("ops connected again: connected=%v failed=%q", ops.OwnKey, ops.Failed)
	}
	// Removed, ops leaves Ada's connection as it is. She ends it herself, in her credentials, and Dari is told.
	if code := l.ada.call("DELETE", "agents/ops?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("Ada removing ops: %d", code)
	}
	if d.wasRevoked(dariRefresh) {
		t.Fatal("removing an agent ended Ada's connection with Dari")
	}
	if code := l.ada.call("DELETE", "agent-credentials/mine/dari-link?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("Ada removing her connection with Dari: %d", code)
	}
	waitFor(t, "the grant to be revoked", func() bool { return d.wasRevoked(dariRefresh) })
}

func TestAServerWithoutADariLinkAppOffersNone(t *testing.T) {
	l := newLab(t, newAgents(t, ""))
	if code := l.ada.call("POST", "agents?org=lab", true, persistent.Settings{Name: "ops", Key: "sk-ant-right"}, nil); code != http.StatusCreated {
		t.Fatalf("Ada making ops: %d", code)
	}
	var page struct{ Providers []struct{ Link bool } }
	l.ada.call("GET", "agents?org=lab", true, nil, &page)
	if slices.ContainsFunc(page.Providers, func(p struct{ Link bool }) bool { return p.Link }) {
		t.Fatalf("the console offers Dari Link on a server without an app there")
	}
	if code, _ := connectDariLink(t, l.ada, "ops"); code == http.StatusOK {
		t.Fatalf("connecting with Dari Link on a server without an app: %d", code)
	}
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, persistent.Settings{Name: "ops", Model: persistent.Model{Provider: "dari-link"}}, nil); code != http.StatusBadRequest {
		t.Fatalf("choosing Dari Link on a server without an app: %d", code)
	}
}

func TestDariLinkNamedRouter(t *testing.T) {
	l, d, w := linkLab(t)
	router := func(id string, serves bool) map[string]any {
		return map[string]any{"id": id, "name": "Review", "serves": serves, "endpoint": d.URL + "/" + id + "/v1", "model": "dari/routing", "context_window": 96000}
	}
	other := router("other", true)
	other["endpoint"] = "https://elsewhere.invalid/other/v1"
	d.set(func(d *fakeDari) {
		d.routers = []map[string]any{router("review", true), router("paused", false), other, router("..", true)}
	})
	if end := linkConnected(t, l, d, "c1"); end != "persistent/ops/model=connected" {
		t.Fatal(end)
	}
	if got := consoleAgents(t, l.ada)["ops"].Model.Model; got != "dari/model/openai/gpt-5.5" {
		t.Fatalf("new connection started on %s", got)
	}
	var out struct{ Models []persistent.LinkChoice }
	if code := l.ada.call("GET", "agents/ops/link-models?org=lab", true, nil, &out); code != http.StatusOK {
		t.Fatal(code)
	}
	if len(out.Models) != 3 || out.Models[1] != (persistent.LinkChoice{ID: "dari/router/review", Name: "Review", Plan: "Router"}) {
		t.Fatalf("offered %+v", out.Models)
	}
	pick := func(id string) int {
		return l.ada.call("PUT", "agents/ops?org=lab", true, persistent.Settings{Name: "ops", Model: persistent.Model{Model: "dari/router/" + id}}, nil)
	}
	if pick("other") != http.StatusBadRequest || pick("review") != http.StatusOK {
		t.Fatal("expected only review to be selectable")
	}
	say(t, l, "review this")
	waitFor(t, "the worker to get the selected router", func() bool { return len(w.given()) == 1 })
	if got := w.given()[0].Model; got != (workerModel{Provider: "dari-link", Model: "dari/routing", BaseURL: d.URL + "/review/v1", ContextWindow: 96000}) {
		t.Fatalf("worker got %+v", got)
	}
	d.set(func(d *fakeDari) { d.routers = nil })
	say(t, l, "review again")
	failedWith(t, l, "no longer serve review")
	if len(w.given()) != 1 {
		t.Fatal("fell back to another router")
	}
}
