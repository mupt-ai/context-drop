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

	"contextdrop.dev/context-drop/internal/hires"
)

const (
	gatewayAppID     = "lnk_cd"
	gatewayAppSecret = "dlk_cs_cd"
	gatewayRefresh   = "dlk_rt_ada-at-the-gateway"
	sol              = "dari/model/openai/gpt-6.1-sol"
	luna             = "dari/model/openai/gpt-6.1-luna"
)

// fakeGateway is a Dari gateway the server's operator runs, restricted to the server's one app: the setup
// check, the token endpoint with its plan-bound children, and revocation. Its accounts are stand-ins.
type fakeGateway struct {
	*httptest.Server
	mu sync.Mutex
	// callback is the redirect URI the app was provisioned with.
	callback string
	// approved are the codes people approved, with the PKCE challenge each was asked with.
	approved map[string]string
	// plans are what the grant shares and models what it serves any app; state is the grant's, "ready" when
	// empty. extra is merged into what the token endpoint answers, and says into what the setup check does.
	plans  []map[string]any
	models []string
	state  string
	extra  map[string]any
	says   map[string]any
	// elsewhere, set, is where every call is redirected to.
	elsewhere string
	calls     map[string]int
	children  []url.Values
	revoked   []string
	minted    int
	access    string
	// refresh is the grant's refresh token now, gatewayRefresh when empty; turnTo, set, is what the next
	// refresh turns it over to, and with rotates every refresh turns it over.
	refresh, turnTo string
	rotates         bool
	turns           int
}

// current is the grant's refresh token now.
func (g *fakeGateway) current() string { return firstOf(g.refresh, gatewayRefresh) }

// chatgpt is a ChatGPT plan the gateway keeps, under id, serving two models.
func chatgpt(id string) map[string]any {
	return map[string]any{"id": id, "kind": "openai_codex", "title": "ChatGPT", "kept_by": "dari", "client": nil, "state": "ready",
		"models": []map[string]any{{"id": sol, "name": "GPT-6.1 Sol"}, {"id": luna, "name": "GPT-6.1 Luna"}}}
}

func newFakeGateway(t *testing.T) *fakeGateway {
	g := &fakeGateway{approved: map[string]string{}, plans: []map[string]any{chatgpt("p1")}, models: []string{sol, luna}, calls: map[string]int{}}
	g.Server = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.Close)
	return g
}

func (g *fakeGateway) approve(code, challenge string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.approved[code] = challenge
}

func (g *fakeGateway) set(fn func(g *fakeGateway)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	fn(g)
}

// called is how many calls the gateway took at path.
func (g *fakeGateway) called(path string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls[path]
}

// bound are the children the gateway made, as they were asked for.
func (g *fakeGateway) bound() []url.Values {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.children)
}

func (g *fakeGateway) wasRevoked(token string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Contains(g.revoked, token)
}

func (g *fakeGateway) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls[r.URL.Path]++
	if g.elsewhere != "" {
		http.Redirect(w, r, g.elsewhere+r.URL.Path, http.StatusTemporaryRedirect)
		return
	}
	answer := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	refuse := func(code, why string) {
		answer(http.StatusBadRequest, map[string]string{"error": code, "error_description": why})
	}
	id, secret, ok := r.BasicAuth()
	if !ok || id != gatewayAppID || secret != gatewayAppSecret {
		answer(http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
		return
	}
	switch r.URL.Path {
	case "/v1/link/check":
		var in struct {
			Issuer      string `json:"issuer"`
			RedirectURI string `json:"redirect_uri"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.Issuer != g.URL {
			answer(http.StatusBadRequest, map[string]string{"error": "issuer_mismatch"})
			return
		}
		if in.RedirectURI != g.callback {
			answer(http.StatusBadRequest, map[string]string{"error": "callback_mismatch"})
			return
		}
		info := map[string]any{"issuer": g.URL, "client_id": gatewayAppID, "redirect_uri": g.callback, "registration": "restricted",
			"keep_modes": []string{"dari"}, "inference": "cloud", "plan_pins": []string{"openai_codex", "anthropic_claude_code"}, "synthetic": true}
		maps.Copy(info, g.says)
		answer(http.StatusOK, info)
		return
	case "/v1/link/revoke":
		g.revoked = append(g.revoked, r.FormValue("token"))
		return
	case "/v1/link/token":
	default:
		http.NotFound(w, r)
		return
	}
	if r.FormValue("client_id") != gatewayAppID {
		refuse("invalid_client", "not the app")
		return
	}
	switch r.FormValue("grant_type") {
	case "authorization_code":
		challenge, ok := g.approved[r.FormValue("code")]
		sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
		if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != challenge || r.FormValue("redirect_uri") != g.callback {
			refuse("invalid_grant", "the code, verifier, or redirect URI is wrong")
			return
		}
		delete(g.approved, r.FormValue("code"))
	case "refresh_token":
		if r.FormValue("refresh_token") != g.current() || slices.Contains(g.revoked, g.current()) {
			refuse("invalid_grant", "revoked")
			return
		}
		if g.turnTo != "" {
			g.refresh, g.turnTo = g.turnTo, ""
		} else if g.rotates {
			g.turns++
			g.refresh = fmt.Sprintf("dlk_rt_turn-%d", g.turns)
		}
	case "urn:ietf:params:oauth:grant-type:token-exchange":
		// A child is bound to the grant's one plan, its kind and one model, as the real gateway binds it.
		plan, model := r.FormValue("plan_id"), r.FormValue("model")
		if r.FormValue("subject_token") != g.access || len(g.plans) != 1 || g.plans[0]["id"] != plan || g.plans[0]["kind"] != r.FormValue("plan_kind") ||
			len(r.Form["model"]) != 1 || !slices.Contains(g.models, model) {
			refuse("invalid_target", "The grant must contain only the requested gateway-kept subscription.")
			return
		}
		g.children = append(g.children, r.Form)
		answer(http.StatusOK, map[string]any{"access_token": fmt.Sprintf("dlk_ct_plan~%d", len(g.children)), "token_type": "Bearer", "expires_in": 3600,
			"grant_id": "lgr_1", "plan_id": plan, "plan_kind": r.FormValue("plan_kind"), "models": []map[string]any{{"model": model, "thinking": nil}}})
		return
	default:
		refuse("unsupported_grant_type", "")
		return
	}
	g.minted++
	g.access = fmt.Sprintf("dlk_at_gw-%d", g.minted)
	state := g.state
	if state == "" {
		state = "ready"
	}
	models := []map[string]any{}
	for _, m := range g.models {
		models = append(models, map[string]any{"id": m, "name": m, "client": nil})
	}
	body := map[string]any{"access_token": g.access, "token_type": "Bearer", "expires_in": 3600, "refresh_token": g.current(),
		"grant_id": "lgr_1", "scope": "route", "state": state, "plans": g.plans, "models": models, "routes": true,
		"routers": []map[string]any{{"id": "team", "name": "Team", "endpoint": g.URL + "/team/v1", "model": "dari/routing", "serves": true}}}
	maps.Copy(body, g.extra)
	answer(http.StatusOK, body)
}

// gatewayLab is the lab on a server whose operator runs a gateway for people's subscriptions, with an app at
// Dari too, and the org's hire ops on an Anthropic key.
func gatewayLab(t *testing.T) (lab, *fakeGateway, *fakeDari, *fakeWorker) {
	t.Helper()
	g, d := newFakeGateway(t), newFakeDari(t)
	agents := newAgents(t, "")
	agents.Link = hires.DariLink{ClientID: dariAppID, ClientSecret: dariAppSecret, URL: d.URL}
	agents.Gateway = hires.Gateway{URL: g.URL, ClientID: gatewayAppID, ClientSecret: gatewayAppSecret}
	l := newLab(t, agents)
	g.set(func(g *fakeGateway) { g.callback = l.srv.URL + "/v1/agents/dari-link" })
	if code := l.ada.call("POST", "agents?org=lab", true, hires.Settings{Name: "ops", Key: "sk-ant-right"}, nil); code != http.StatusCreated {
		t.Fatalf("Ada making ops: %d", code)
	}
	return l, g, d, fakeWorkerOf(t, agents)
}

// subscribed is Ada connecting her subscription at the gateway and putting ops on it.
func subscribed(t *testing.T, l lab, g *fakeGateway) {
	t.Helper()
	code, at := connectDariLink(t, l.ada, "~credentials")
	if code != http.StatusOK {
		t.Fatalf("Connect Subscription: %d", code)
	}
	g.approve("c1", at.Query().Get("code_challenge"))
	if end := providerReturns(t, l.ada, l.srv.URL+"/v1/agents/dari-link", url.Values{"code": {"c1"}, "state": {at.Query().Get("state")}}); end.Fragment != "credentials/dari=connected" {
		t.Fatalf("Ada back from the gateway: %s", end)
	}
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, hires.Settings{Name: "ops", KeySaved: true, Model: hires.Model{Provider: "dari-link"}}, nil); code != http.StatusOK {
		t.Fatalf("Ada putting ops on her subscription: %d", code)
	}
}

// rebind changes what Ada's saved grant is bound to, as it is in the database.
func rebind(t *testing.T, l lab, change func(on map[string]any, cr map[string]any)) {
	t.Helper()
	changeAgentsState(t, l, func(st map[string]any) {
		changed := 0
		for _, cr := range st["creds"].(map[string]any) {
			cr := cr.(map[string]any)
			if on, ok := cr["link_on"].(map[string]any); ok {
				change(on, cr)
				changed++
			}
		}
		if changed != 1 {
			t.Fatalf("changing what Ada's grant is bound to: %d grants", changed)
		}
	})
}

// changeAgentsState changes the org's hires as they are in the database, only over what it read: a hire's
// server writing meanwhile, such as finishing a message, is not undone, and the change is made again on that.
func changeAgentsState(t *testing.T, l lab, change func(st map[string]any)) {
	t.Helper()
	for range 50 {
		was := agentsState(t, l)
		var st map[string]any
		if err := json.Unmarshal([]byte(was), &st); err != nil {
			t.Fatal(err)
		}
		change(st)
		data, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		res, err := l.server.store.db.Exec(`UPDATE extension_state SET data = ? WHERE name = 'agents' AND org = 'lab' AND data = ?`, string(data), was)
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return
		}
	}
	t.Fatal("the hires' state kept changing while it was changed")
}

func TestAPersonConnectsASubscriptionAtTheOperatorsGatewayAndAHireThinksWithIt(t *testing.T) {
	l, g, d, w := gatewayLab(t)

	// Connect Subscription goes to the operator's gateway, and asks for the one plan a hire can use, kept and
	// served by the gateway. Dari is not asked.
	code, at := connectDariLink(t, l.ada, "~credentials")
	q := at.Query()
	if code != http.StatusOK || at.Scheme+"://"+at.Host != g.URL || at.Path != "/v1/link/authorize" || q.Get("client_id") != gatewayAppID ||
		q.Get("plans") != "openai_codex" || q.Get("keep") != "dari" || q.Get("inference") != "cloud" || q.Get("code_challenge_method") != "S256" ||
		q.Get("scope") != "route" || q.Get("redirect_uri") != l.srv.URL+"/v1/agents/dari-link" {
		t.Fatalf("Connect Subscription: %d %s", code, at)
	}
	if g.called("/v1/link/check") == 0 {
		t.Fatal("the gateway was not asked whether it is set up before anyone was sent there")
	}
	g.approve("c1", q.Get("code_challenge"))
	if end := providerReturns(t, l.ada, l.srv.URL+"/v1/agents/dari-link", url.Values{"code": {"c1"}, "state": {q.Get("state")}}); end.Fragment != "credentials/dari=connected" {
		t.Fatalf("Ada back from the gateway: %s", end)
	}
	saved := agentsState(t, l)
	if strings.Contains(saved, "dlk_") || !strings.Contains(saved, `"link_on":{"issuer":"`+g.URL+`","client":"`+gatewayAppID+`","redirect":"`+l.srv.URL+`/v1/agents/dari-link","plan":"p1"}`) {
		t.Fatalf("Ada's grant as it is saved: %s", saved)
	}

	// What it serves is the plan's models and no router, and it is managed at the gateway.
	mine := credentials(t, l.ada, "&models")
	link := item(*mine.Mine, "dari-link")
	ids := []string{}
	for _, c := range link.Models {
		ids = append(ids, c.ID)
	}
	if !mine.Dari || !mine.Gateway || !slices.Equal(ids, []string{sol, luna}) || link.Manage != g.URL+"/v1/link/connections" || link.Failed != "" {
		t.Fatalf("Ada's subscription: %+v", link)
	}
	// The console offers it as a subscription of hers, not as Dari.
	var page struct {
		Providers []struct {
			ID, Name  string
			Link, Own bool
		}
	}
	l.ada.call("GET", "agents?org=lab", true, nil, &page)
	if len(page.Providers) == 0 || page.Providers[0].ID != "dari-link" || !page.Providers[0].Own || page.Providers[0].Name != "Subscription" {
		t.Fatalf("the console's providers: %+v, want her subscription first", page.Providers)
	}

	// A hire she makes with only a name is on it, and one she puts on it is too. A router is not a model here.
	var made consoleAgent
	if code := l.ada.call("POST", "agents?org=lab", true, hires.Settings{Name: "scout"}, &made); code != http.StatusCreated || made.Model != (hires.Model{Provider: "dari-link", Model: sol}) {
		t.Fatalf("Ada making scout: %d %+v", code, made.Model)
	}
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, hires.Settings{Name: "ops", KeySaved: true, Model: hires.Model{Provider: "dari-link"}}, nil); code != http.StatusOK {
		t.Fatalf("Ada putting ops on her subscription: %d", code)
	}
	for _, router := range []string{"dari/routing", "dari/router/team"} {
		if code := l.ada.call("PUT", "agents/ops?org=lab", true, hires.Settings{Name: "ops", Model: hires.Model{Provider: "dari-link", Model: router}}, nil); code != http.StatusBadRequest {
			t.Fatalf("Ada choosing %s for ops: %d, want 400", router, code)
		}
	}
	if code := l.ada.call("PUT", "agents/ops?org=lab", true, hires.Settings{Name: "ops", Model: hires.Model{Provider: "dari-link", Model: luna}}, nil); code != http.StatusOK {
		t.Fatalf("Ada choosing another of the plan's models for ops: %d", code)
	}
	// Its Model tab offers the same models, and manages the connection at the gateway too.
	var tab struct{ Models []hires.LinkChoice }
	if code := l.ada.call("GET", "agents/ops/link-models?org=lab", true, nil, &tab); code != http.StatusOK || len(tab.Models) != 2 {
		t.Fatalf("what ops may think with: %d %+v", code, tab)
	}
	if at := consoleAgents(t, l.ada)["ops"].Manage; at != g.URL+"/v1/link/connections" {
		t.Fatalf("where the connection ops is on is managed: %q", at)
	}

	// A message is served with a token bound to the one plan and the one model, never the grant's own.
	say(t, l, "what shipped today?")
	waitFor(t, "ops to be given the message", func() bool { return len(w.given()) == 1 })
	got := w.given()[0]
	if !strings.HasPrefix(got.Key, "dlk_ct_plan~") || got.Model != (workerModel{Provider: "dari-link", Model: luna, BaseURL: g.URL + "/v1"}) {
		t.Fatalf("the worker was given %+v", got)
	}
	if asked := g.bound(); len(asked) != 1 || asked[0].Get("plan_id") != "p1" || asked[0].Get("plan_kind") != "openai_codex" || asked[0].Get("model") != luna || asked[0].Get("expires_in") != "3600" {
		t.Fatalf("the gateway was asked for %v", asked)
	}
	if n := d.minted; n != 0 {
		t.Fatalf("Dari was asked for %d tokens, want none", n)
	}

	// She disconnects: it is gone here, the gateway is told, and ops says where to connect again.
	if code := l.ada.call("DELETE", "agent-credentials/mine/dari-link?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("Ada disconnecting: %d", code)
	}
	waitFor(t, "the grant to be revoked at the gateway", func() bool { return g.wasRevoked(gatewayRefresh) })
	if d.wasRevoked(gatewayRefresh) {
		t.Fatal("a grant of the gateway's was sent to Dari")
	}
	say(t, l, "and tomorrow?")
	failedWith(t, l, "Connect Subscription under Credentials")
}

func TestAGrantAtTheGatewayServesOnlyTheOnePlanThatWasApproved(t *testing.T) {
	l, g, _, w := gatewayLab(t)
	// One that is more than a ChatGPT plan is not taken as it is approved: it is ended at the gateway, and
	// nothing of it is saved.
	g.set(func(g *fakeGateway) {
		g.plans = append(g.plans, map[string]any{"id": "k0", "kind": "api_key", "title": "OpenAI", "kept_by": "dari", "client": nil, "state": "ready"})
	})
	_, at := connectDariLink(t, l.bob, "~credentials")
	g.approve("c-bob", at.Query().Get("code_challenge"))
	if end := providerReturns(t, l.bob, l.srv.URL+"/v1/agents/dari-link", url.Values{"code": {"c-bob"}, "state": {at.Query().Get("state")}}); end.Fragment != "credentials/dari=oneplan" {
		t.Fatalf("Bob back from the gateway with a plan and a key: %s", end)
	}
	waitFor(t, "the refused grant to be ended at the gateway", func() bool { return g.wasRevoked(gatewayRefresh) })
	if strings.Contains(agentsState(t, l), "link_on") {
		t.Fatal("a refused grant was saved")
	}
	g.set(func(g *fakeGateway) { g.plans, g.revoked = []map[string]any{chatgpt("p1")}, nil })
	subscribed(t, l, g)
	refused := func(what, want string) {
		t.Helper()
		before, tokens := len(g.bound()), len(w.given())
		say(t, l, what)
		failedWith(t, l, want)
		if len(g.bound()) != before || len(w.given()) != tokens {
			t.Fatalf("%s: a token was made, or the worker was given the message", what)
		}
	}

	// A key added to the grant since serves nothing: not through the plan's token, and not in its place.
	key := map[string]any{"id": "k1", "kind": "api_key", "title": "OpenAI", "provider": "openai", "kept_by": "dari", "client": nil, "state": "ready"}
	g.set(func(g *fakeGateway) { g.plans = []map[string]any{chatgpt("p1"), key} })
	refused("with a key beside the plan", "it shares more or less than one plan")
	g.set(func(g *fakeGateway) { g.plans = []map[string]any{key} })
	refused("with a key in the plan's place", "it shares no ChatGPT plan")
	// Nor does another account than the one she approved, a plan on a computer, or one for one client.
	g.set(func(g *fakeGateway) { g.plans = []map[string]any{chatgpt("p2")} })
	refused("with another account", "another account than the one approved")
	onDevice := chatgpt("p1")
	onDevice["kept_by"] = "device"
	g.set(func(g *fakeGateway) { g.plans = []map[string]any{onDevice} })
	refused("with the plan on a computer", "not one the gateway keeps")
	// A sign-in handed to the server is never taken.
	g.set(func(g *fakeGateway) {
		g.plans, g.extra = []map[string]any{chatgpt("p1")}, map[string]any{"credentials": "dcr_a-sign-in"}
	})
	refused("with a sign-in handed over", "it hands over a sign-in")

	// As it was approved, it serves again; at its limit it says so, and asks for no reconnecting.
	g.set(func(g *fakeGateway) { g.extra = nil })
	say(t, l, "as approved")
	waitFor(t, "ops to be given the message", func() bool { return len(w.given()) == 1 })
	limited := chatgpt("p1")
	limited["state"] = "unavailable"
	g.set(func(g *fakeGateway) {
		g.plans, g.models, g.state = []map[string]any{limited}, nil, "unavailable"
		g.extra = map[string]any{"reason": "subscription_exhausted"}
	})
	refused("at its limit", "Your subscription: the plans you shared are at their usage limits")
}

func TestAGatewayIsUsedOnlyWhileItSaysItIsSetUpForThisServer(t *testing.T) {
	l, g, _, w := gatewayLab(t)
	subscribed(t, l, g)
	other := newFakeGateway(t)

	// Each of these is a gateway that is not this server's alone: nothing is sent to its token endpoint, no
	// message is served, and nobody is sent there to connect.
	for name, says := range map[string]map[string]any{
		"open registration":    {"registration": "open"},
		"a plan on a computer": {"keep_modes": []string{"dari", "device"}},
		"local inference":      {"inference": "both"},
		"another app":          {"client_id": "lnk_other"},
		"another callback":     {"redirect_uri": "https://elsewhere.example/v1/agents/dari-link"},
		"no ChatGPT binding":   {"plan_pins": []string{"anthropic_claude_code"}},
	} {
		g.set(func(g *fakeGateway) { g.says = says })
		tokens, given := g.called("/v1/link/token"), len(w.given())
		say(t, l, "with "+name)
		failedWith(t, l, "did not confirm it is set up for it")
		if at := consoleAgents(t, l.ada)["ops"].Manage; at != g.URL+"/v1/link/connections" {
			t.Fatalf("with %s, where the connection ops is on is managed: %q", name, at)
		}
		if code, _ := connectDariLink(t, l.bob, "~credentials"); code == http.StatusOK {
			t.Fatalf("with %s, Bob was sent to the gateway", name)
		}
		if g.called("/v1/link/token") != tokens || len(w.given()) != given {
			t.Fatalf("with %s, the gateway was sent a grant or the worker a message", name)
		}
		// The failure is cleared for the next case by a message that is served.
		g.set(func(g *fakeGateway) { g.says = nil })
		say(t, l, "set up again")
		waitFor(t, "ops to be served again after "+name, func() bool { return len(w.given()) == given+1 })
	}

	// One that keeps people's real sign-ins, and not stand-in accounts, is used as any other.
	g.set(func(g *fakeGateway) { g.says = map[string]any{"synthetic": false} })
	given := len(w.given())
	say(t, l, "with real sign-ins")
	waitFor(t, "ops to be served by a gateway of real sign-ins", func() bool { return len(w.given()) == given+1 })
	if code, _ := connectDariLink(t, l.bob, "~credentials"); code != http.StatusOK {
		t.Fatalf("with real sign-ins, Bob connecting at the gateway: %d", code)
	}
	g.set(func(g *fakeGateway) { g.says = nil })

	// A gateway that points elsewhere is not followed: the app's secret and the grant stay with its origin.
	given = len(w.given())
	g.set(func(g *fakeGateway) { g.elsewhere = other.URL })
	say(t, l, "redirected")
	failedWith(t, l, "did not confirm it is set up for it")
	if n := other.called("/v1/link/check") + other.called("/v1/link/token"); n != 0 || len(w.given()) != given {
		t.Fatalf("a redirect was followed: %d calls elsewhere", n)
	}
}

func TestAGrantIsUsedOnlyWithTheGatewayItWasMadeWith(t *testing.T) {
	l, g, d, w := gatewayLab(t)
	subscribed(t, l, g)
	tokens := g.called("/v1/link/token")

	// One bound to another gateway, app or callback than the server has now is of no use here, and is sent
	// to neither: its hire says to connect again, and a new hire is not put on it.
	for field, value := range map[string]string{"issuer": "https://old-gateway.example", "client": "lnk_before", "redirect": "https://old.example/v1/agents/dari-link"} {
		var was any
		rebind(t, l, func(on, _ map[string]any) { was, on[field] = on[field], value })
		say(t, l, "bound to another "+field)
		failedWith(t, l, "no longer set up to use it: Connect Subscription again under Credentials")
		if code := l.ada.call("POST", "agents?org=lab", true, hires.Settings{Name: "scout-" + field, Personal: true}, nil); code != http.StatusBadRequest {
			t.Fatalf("Ada making a hire with her grant bound to another %s: %d, want 400", field, code)
		}
		rebind(t, l, func(on, _ map[string]any) { on[field] = was })
	}
	if g.called("/v1/link/token") != tokens || len(w.given()) != 0 || d.minted != 0 {
		t.Fatal("a grant bound elsewhere was sent to the gateway or to Dari")
	}

	// A connection started with the gateway as it was, or with Dari before the server had a gateway, is not
	// finished: its code goes to neither.
	for name, change := range map[string]func(start map[string]any){
		"another gateway": func(start map[string]any) { start["on"].(map[string]any)["issuer"] = "https://old-gateway.example" },
		"Dari":            func(start map[string]any) { delete(start, "on") },
	} {
		_, at := connectDariLink(t, l.bob, "~credentials")
		g.approve("c-bob", at.Query().Get("code_challenge"))
		d.approve("c-bob", at.Query().Get("code_challenge"))
		changeAgentsState(t, l, func(st map[string]any) {
			for _, cr := range st["creds"].(map[string]any) {
				if start, ok := cr.(map[string]any)["link_start"].(map[string]any); ok {
					change(start)
				}
			}
		})
		if end := providerReturns(t, l.bob, l.srv.URL+"/v1/agents/dari-link", url.Values{"code": {"c-bob"}, "state": {at.Query().Get("state")}}); end.Fragment != "credentials/dari=expired" {
			t.Fatalf("Bob finishing a connection started with %s: %s", name, end)
		}
		if g.called("/v1/link/token") != tokens || d.minted != 0 {
			t.Fatalf("a code of a connection started with %s was sent on", name)
		}
	}
}

func TestAConnectionWithDariKeepsServingBesideAGatewayUntilItIsConnectedAgain(t *testing.T) {
	l, g, d, w := gatewayLab(t)
	subscribed(t, l, g)
	// Ada's grant as one made at Dari, before the server had a gateway: bound to nothing.
	d.set(func(d *fakeDari) { d.refresh, d.models = gatewayRefresh, []string{sol, luna} })
	rebind(t, l, func(_, cr map[string]any) { delete(cr, "link_on") })
	children := len(g.bound())

	// It is still served by Dari, with Dari's token, and managed there.
	say(t, l, "from before the gateway")
	waitFor(t, "ops to be given the message", func() bool { return len(w.given()) == 1 })
	if got := w.given()[0]; !strings.HasPrefix(got.Key, "dlk_at_") || strings.HasPrefix(got.Key, "dlk_at_gw-") || got.Model.BaseURL != d.URL+"/v1" || len(g.bound()) != children {
		t.Fatalf("the worker was given %+v", got)
	}
	if link := item(*credentials(t, l.ada, "").Mine, "dari-link"); link.Manage != "https://link.dari.dev" || consoleAgents(t, l.ada)["ops"].Manage != link.Manage {
		t.Fatalf("where Ada manages a connection with Dari: %q", link.Manage)
	}
	// Everyone who sees ops sees that it is on a connection at Dari; only who may change it, where it is managed.
	if ada, bob := consoleAgents(t, l.ada)["ops"], consoleAgents(t, l.bob)["ops"]; ada.LinkAt != "dari" || bob.LinkAt != "dari" || bob.Manage != "" {
		t.Fatalf("where ops's connection is kept: Ada sees %q, Bob %q (manage %q)", ada.LinkAt, bob.LinkAt, bob.Manage)
	}

	// Connecting again goes to the gateway, and ends the one at Dari there.
	_, at := connectDariLink(t, l.ada, "~credentials")
	if at.Scheme+"://"+at.Host != g.URL {
		t.Fatalf("connecting again goes to %s, want the gateway", at)
	}
	g.approve("c2", at.Query().Get("code_challenge"))
	if end := providerReturns(t, l.ada, l.srv.URL+"/v1/agents/dari-link", url.Values{"code": {"c2"}, "state": {at.Query().Get("state")}}); end.Fragment != "credentials/dari=connected" {
		t.Fatalf("Ada back from the gateway: %s", end)
	}
	waitFor(t, "the grant at Dari to be revoked", func() bool { return d.wasRevoked(gatewayRefresh) })
	if g.wasRevoked(gatewayRefresh) {
		t.Fatal("the grant at Dari was ended at the gateway")
	}
	if bob := consoleAgents(t, l.bob)["ops"]; bob.LinkAt != "gateway" {
		t.Fatalf("where ops's connection is kept once Ada connected again, as Bob sees it: %q", bob.LinkAt)
	}
	say(t, l, "from the gateway")
	waitFor(t, "ops to be given the message", func() bool { return len(w.given()) == 2 })
	if got := w.given()[1]; !strings.HasPrefix(got.Key, "dlk_ct_plan~") || got.Model.BaseURL != g.URL+"/v1" {
		t.Fatalf("the worker was given %+v", got)
	}
}

// A refresh token the gateway turned over is kept even when the grant is refused as it is shared then: the
// connection serves again once it is shared as approved.
func TestATurnedOverRefreshTokenIsKeptWhenTheGrantIsRefused(t *testing.T) {
	l, g, _, w := gatewayLab(t)
	subscribed(t, l, g)
	g.set(func(g *fakeGateway) { g.plans, g.turnTo = []map[string]any{chatgpt("p2")}, "dlk_rt_turned" })
	say(t, l, "with another account")
	failedWith(t, l, "another account than the one approved")
	g.set(func(g *fakeGateway) { g.plans = []map[string]any{chatgpt("p1")} })
	say(t, l, "as approved")
	waitFor(t, "ops to be given the message on the turned-over token", func() bool { return len(w.given()) == 1 })
}

// The operator's gateway has no router: a hire put on a subscription that offers no model now, at its limit, is not saved on
// Dari's router in its place.
func TestAHireIsNotPutOnARouterTheGatewayDoesNotHave(t *testing.T) {
	l, g, _, _ := gatewayLab(t)
	subscribed(t, l, g)
	limited := chatgpt("p1")
	limited["state"] = "unavailable"
	g.set(func(g *fakeGateway) { g.plans, g.models, g.state = []map[string]any{limited}, nil, "unavailable" })
	if code := l.ada.call("POST", "agents?org=lab", true, hires.Settings{Name: "scout"}, nil); code != http.StatusBadRequest {
		t.Fatalf("Ada making scout while her subscription is at its limit: %d, want 400", code)
	}
	g.set(func(g *fakeGateway) {
		g.plans, g.models, g.state = []map[string]any{chatgpt("p1")}, []string{sol, luna}, ""
	})
	var made consoleAgent
	if code := l.ada.call("POST", "agents?org=lab", true, hires.Settings{Name: "scout"}, &made); code != http.StatusCreated || made.Model != (hires.Model{Provider: "dari-link", Model: sol}) {
		t.Fatalf("Ada making scout once it offers one: %d %+v", code, made.Model)
	}
}

// Refreshes of one subscription at once, from the console and a hire's message, take turns: a gateway that
// turns the token over at every refresh refuses none of them for the token another just replaced, and the
// subscription stays connected.
func TestConcurrentRefreshesOfASubscriptionKeepItConnected(t *testing.T) {
	l, g, _, w := gatewayLab(t)
	subscribed(t, l, g)
	g.set(func(g *fakeGateway) { g.rotates = true })
	var wg sync.WaitGroup
	codes := make([]int, 6)
	for i := range codes {
		wg.Go(func() {
			var out hires.Credentials
			codes[i] = l.ada.call("GET", "agent-credentials?org=lab&models", true, nil, &out)
			if out.Mine == nil {
				codes[i] = -1
			} else if link := item(*out.Mine, "dari-link"); link.Kind == "" || link.Failed != "" {
				codes[i] = -1
			}
		})
	}
	say(t, l, "while the console asks")
	wg.Wait()
	waitFor(t, "ops to be given the message", func() bool { return len(w.given()) == 1 })
	for i, code := range codes {
		if code != http.StatusOK {
			t.Fatalf("asking what the subscription serves, %d: %d", i, code)
		}
	}
	if link := item(*credentials(t, l.ada, "&models").Mine, "dari-link"); link.Failed != "" || len(link.Models) == 0 {
		t.Fatalf("Ada's subscription after refreshes at once: %+v", link)
	}
}
