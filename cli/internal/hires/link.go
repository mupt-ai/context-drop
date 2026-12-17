package hires

// Dari Link lets a hire think with a person's own subscriptions, such as a ChatGPT plan, through
// Dari's router. Dari keeps each plan's sign-in, sealed, and serves the agent with it at any hour (keep
// "dari"). A plan kept on the person's computer serves only while that computer is on, which an agent that is
// always on can't rely on, so a grant that shares one is refused like one that shares a key. Context Drop never
// holds a sign-in. The server is an app at
// Dari Link, a confidential OAuth client with PKCE. A person clicks Connect With Dari in the console, approves
// at Dari, and the server trades the code for the grant's refresh token, which it keeps sealed in that
// person's saved credentials (see credentials.go): one connection a person, which every agent they put on it
// thinks with. Dari never turns a confidential client's refresh token over, so any number of agents refresh
// the one grant at once. For each message the server makes a fresh access token from it, which the worker
// calls Dari Gateway with; the refresh token never leaves this server, and is no use without the app's
// secret. The person picks what each agent asks Dari for from what the grant serves: Dari's router, which
// picks among their plans' models for each request, or one of those models. An agent connected before
// connections were a person's keeps the grant it has, sealed on itself, until it is connected again.
//
// A grant can also share API keys the person added at Dari, which Dari's servers call providers with. A
// hire on Dari Link takes plans only: a grant that shares a key is refused when it is connected
// and again before every message, and nothing falls back to a key of the org's or the server's. Dari is
// asked to offer only the plans that serve any app, and a grant with none of those is refused too: a
// Claude or Meta Muse plan serves only Claude Code's or Muse Code's own requests.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// dariLink is the provider for a shared plan model or router served by Dari Gateway with a Link grant.
const dariLink = "dari-link"

// DariURL is Dari's own address, where Dari Link is.
const DariURL = "https://routing.dari.dev"

// linkCallback is where Dari sends the person back to, at the server's public URL: the address the app
// is registered with.
const linkCallback = "/v1/agents/dari-link"

// linkTTL is how long a person has to approve at Dari.
const linkTTL = 10 * time.Minute

// linkPlans are the kinds of plan Dari offers a person connecting a hire: those that serve any
// app's requests, as the agent's are. linkKeep is where Dari keeps each one's sign-in: with Dari, so the
// agent is served while the person's computer is off. Asked for nothing else, Dari's approval page offers no
// plan kept on a computer, and connects a new one to be kept by Dari.
const (
	linkPlans = "openai_codex xai_grok opencode_go vercel_token_pass"
	linkKeep  = "dari"
)

// DariLink is the server's app at Dari Link. Without a client ID and secret, hires can't use it.
type DariLink struct {
	ClientID, ClientSecret string
	// URL is Dari's (default DariURL). It is the server's to set, for a test; an agent can't name another.
	URL string
}

// linkApp is the app the server is at whoever keeps a person's plans: Dari, or with own, a gateway the
// server's operator runs (see gateway.go). A grant is used only with the app it was made with.
type linkApp struct {
	url, id, secret string
	own             bool
}

func (a linkApp) on() bool { return a.url != "" && a.id != "" && a.secret != "" }

// dariApp is the server's app at Dari.
func (e *Ext) dariApp() linkApp {
	return linkApp{url: e.linkURL(), id: e.Link.ClientID, secret: e.Link.ClientSecret}
}

// connectApp is the app a person connects with now: the operator's gateway where the server has one, which
// then takes every new connection, and else Dari.
func (e *Ext) connectApp() linkApp {
	if own := e.ownApp(); own.on() {
		return own
	}
	return e.dariApp()
}

// connects reports whether a person can connect their plans here at all.
func (e *Ext) connects() bool { return e.connectApp().on() }

// appOf is the app a saved grant is with, by what it was bound to when it was made: nothing for Dari, as
// every grant was before a server could have a gateway of its own. It is not ok where the server is no longer
// set up with that app: the grant is then of no use here, and is never sent anywhere else.
func (e *Ext) appOf(on *linkBound) (linkApp, bool) {
	if on == nil {
		app := e.dariApp()
		return app, app.on()
	}
	app := e.ownApp()
	return app, app.on() && *on == e.bound(app, on.Plan)
}

// linkStart is a connection to Dari Link a person started: the state it was sent with, as a hash, and its
// PKCE verifier, sealed. It is used once. Agent is the hire it was started for, which is put on
// the connection once it is made; empty when it was started for the person's credentials alone.
type linkStart struct {
	State    string    `json:"state"`
	Verifier string    `json:"verifier"`
	By       string    `json:"by"`
	Until    time.Time `json:"until"`
	Agent    string    `json:"agent,omitempty"`
	// On is the operator's gateway it was started with, for one that was: it is finished only there.
	On *linkBound `json:"on,omitempty"`
	// Taken is a person's connection whose code is being traded at Dari: the same state finishes nothing
	// twice, and the grant is theirs only if the start is still there when Dari has answered.
	Taken bool `json:"taken,omitempty"`
}

// is reports whether state is the one the connection was started with, and it has not run out.
func (s *linkStart) is(state string) bool {
	return !time.Now().After(s.Until) && subtle.ConstantTimeCompare([]byte(s.State), []byte(stateHash(state))) == 1
}

// pkce makes a PKCE verifier and the challenge Dari is sent.
func pkce() (verifier, challenge string, err error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", "", err
	}
	verifier = base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:]), nil
}

// authorizeURL is where a person approves, at Dari or at the operator's gateway. That gateway is asked for
// the one kind of plan it keeps that serves a hire, served from the gateway itself.
func (e *Ext) authorizeURL(app linkApp, state, challenge string) string {
	q := url.Values{"client_id": {app.id}, "redirect_uri": {e.linkRedirect()}, "response_type": {"code"}, "scope": {"route"},
		"state": {state}, "code_challenge": {challenge}, "code_challenge_method": {"S256"},
		"plans": {linkPlans}, "keep": {linkKeep}}
	if app.own {
		q.Set("plans", ownPlanKind)
		q.Set("inference", "cloud")
	}
	return app.url + "/v1/link/authorize?" + q.Encode()
}

func (e *Ext) linkURL() string { return strings.TrimRight(firstOf(e.Link.URL, DariURL), "/") }

// linkRedirect is the redirect URI the app is registered with.
func (e *Ext) linkRedirect() string { return strings.TrimRight(e.host.PublicURL(), "/") + linkCallback }

// handleLinkCallback is where Dari sends the person back. The dashboard started the connection, so the
// server hands the browser on to it; anything else is a link that has gone stale.
func (e *Ext) handleLinkCallback(w http.ResponseWriter, r *http.Request) {
	if e.host.HandOff(w, r) {
		return
	}
	extensionapi.Page(w, http.StatusBadRequest, "Link expired", "<p>Connect with Dari Link again from the hire's Model tab.</p>")
}

// ItemPage implements extensionapi.ItemConnecter.
func (e *Ext) ItemPage(item string) string {
	if item == credsItem {
		return "credentials/dari"
	}
	return "hires/" + url.PathEscape(item) + "/model"
}

// ConnectItem implements extensionapi.ItemConnecter: where a person approves their connection with Dari. item
// is their saved credentials, or a hire they may change, which is put on the connection too.
func (e *Ext) ConnectItem(_ context.Context, c extensionapi.WebCaller, item, state string) (string, error) {
	if item == credsItem {
		return e.connectCreds(c, "", state)
	}
	if !e.connects() {
		return "", pool.Errorf("unsupported", "this server has no Dari Link app, so its hires can't use Dari Link")
	}
	cur, err := e.lookup(c.Org, item)
	if errors.Is(err, errNoAgent) {
		return "", pool.Errorf("not_found", "%s has no hire named %s", c.Org, item)
	} else if err != nil {
		return "", err
	}
	if !mayEdit(c, cur) {
		return "", pool.Errorf("forbidden", "only whoever may change the hire %s connects it", item)
	}
	return e.connectCreds(c, cur.Name, state)
}

// What FinishItem tells the dashboard of a grant it would not take.
const (
	linkKeys    = "keys"    // the grant shares API keys
	linkDevice  = "device"  // the grant shares a plan kept on the person's computer
	linkNoPlans = "noplans" // the grant shares no plan that serves the agent
	linkOnePlan = "oneplan" // the grant, at the operator's gateway, is not one ChatGPT plan the gateway keeps
)

// FinishItem implements extensionapi.ItemConnecter: it trades Dari's code for the person's grant, and the
// agents on their connection think with it from their next message.
func (e *Ext) FinishItem(r *http.Request, c extensionapi.WebCaller, item, state, code string) string {
	if item == credsItem {
		return e.finishCreds(r, c, "", state, code)
	}
	cur, err := e.lookup(c.Org, item)
	if err != nil {
		return extensionapi.ItemExpired
	}
	if !mayEdit(c, cur) {
		return extensionapi.ItemForbidden
	}
	return e.finishCreds(r, c, cur.Name, state, code)
}

// linkTrade trades the code Dari sent back for a grant, and seals its refresh token. refused is why the grant
// won't do, when it won't: it is ended at Dari.
func (e *Ext) linkTrade(ctx context.Context, app linkApp, start *linkStart, code string, log *slog.Logger) (g linkGrant, sealed, refused string) {
	verifier, err := e.host.Unseal(start.Verifier)
	if err != nil {
		return g, "", extensionapi.ItemFailed
	}
	if app.own {
		// The code is sent only to a gateway that still says it is set up as it must be.
		if err := e.ownCheck(ctx, app); err != nil {
			log.Warn("hire: the subscription gateway is not set up for this server", "err", err)
			return g, "", extensionapi.ItemFailed
		}
	}
	g, err = e.linkToken(ctx, app, url.Values{"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {e.linkRedirect()}, "code_verifier": {verifier}})
	if err != nil {
		log.Warn("hire: Dari Link not connected", "err", err)
		return g, "", extensionapi.ItemFailed
	}
	refused = g.refused()
	if app.own {
		// At the operator's gateway one thing is taken, and what is wrong with anything else is one answer.
		refused = ""
		if _, err := g.ownPlan(""); err != nil {
			log.Info("hire: a subscription grant refused", "why", err)
			refused = linkOnePlan
		}
	}
	if refused != "" {
		log.Info("hire: a Dari Link grant refused", "why", refused)
		e.revokeLink(app, g.RefreshToken)
		return g, "", refused
	}
	if sealed, err = e.host.Seal(g.RefreshToken); err != nil {
		e.revokeLink(app, g.RefreshToken)
		return g, "", extensionapi.ItemFailed
	}
	return g, sealed, ""
}

func stateHash(state string) string {
	h := sha256.Sum256([]byte(state))
	return hex.EncodeToString(h[:])
}

// linkGrant is what Dari's token endpoint answers: the tokens, and what the grant shares now.
type linkGrant struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	// State is "ready", or "unavailable" for Reason, until AvailableAt when that is known.
	State       string     `json:"state"`
	Reason      string     `json:"reason"`
	AvailableAt string     `json:"available_at"`
	Plans       []linkPlan `json:"plans"`
	// Models are what the grant serves any app now. Routes is whether dari/routing is one of them: it is not
	// for a person without Dari's Autorouting plan whose plans serve several models. Dari always says;
	// absent, it routes.
	Models []linkModel `json:"models"`
	Routes *bool       `json:"routes"`
	// RoutingContextWindow is the largest prompt dari/routing takes for the grant: past it, Dari refuses the
	// request (context_length_exceeded). Zero where Dari doesn't say.
	RoutingContextWindow int          `json:"routing_context_window"`
	Routers              []linkRouter `json:"routers"`
	// Scope is what the grant is for, and Credentials a plan's own sign-in handed to the app, which a grant
	// whose plans the gateway keeps never carries.
	Scope       string          `json:"scope"`
	Credentials json.RawMessage `json:"credentials"`
	// app is the app the grant is with: the one that was asked for it.
	app linkApp
}

// linkPlan is a plan a grant shares.
type linkPlan struct {
	// ID is the plan as the gateway knows it, and State "ready" for one that can serve now. ModelPrefix is
	// set for a gateway's key, which serves any model named with it.
	ID          string `json:"id"`
	State       string `json:"state"`
	ModelPrefix string `json:"model_prefix"`
	Kind        string `json:"kind"`
	Title       string `json:"title"`
	// KeptBy is who keeps the plan's sign-in: "dari", "app", or "device" for the person's computer.
	KeptBy string `json:"kept_by"`
	// Client is the one client a plan serves, such as claude_code; empty for one that serves any app.
	Client string `json:"client"`
	// Models are the ones it serves: for a plan of one client, only that client.
	Models []linkModel `json:"models"`
	// Reason is why this plan can't serve now. NeedsReconnect is set when the provider ended the
	// sign-in Dari keeps.
	Reason         string `json:"reason"`
	NeedsReconnect bool   `json:"needs_reconnect"`
	// Device is the person's computer a plan kept there is on.
	Device *struct {
		Name string `json:"name"`
	} `json:"device"`
}

// A named router is a separate endpoint, not a model on the default router.
// Store only its selection ID. Never let a saved choice supply a token destination.
const linkRouterPrefix = "dari/router/"

type linkRouter struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Endpoint      string `json:"endpoint"`
	Model         string `json:"model"`
	ContextWindow int    `json:"context_window"`
	Serves        bool   `json:"serves"`
}

func (g linkGrant) router(choice string) (linkRouter, bool) {
	for _, r := range g.Routers {
		if linkRouterPrefix+r.ID == choice {
			return r, true
		}
	}
	return linkRouter{}, false
}

// linkModel is a model a grant serves, by the ID a request names it with (dari/model/openai/gpt-5.5) and the
// name people know it by. ContextWindow is the largest prompt Dari takes for it, where Dari says. Deprecated is
// a model Dari still serves but no longer offers, such as one a newer version replaced.
type linkModel struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	ContextWindow int    `json:"context_window"`
	Deprecated    bool   `json:"deprecated"`
}

// refused is why a hire won't think with the grant: it shares an API key, which Dari's servers
// would call a provider with, a plan kept on the person's computer, which stops serving whenever that computer
// is off, or no plan that serves any app's requests. A key comes first whatever order Dari lists the plans in:
// reconnecting leaves it shared, so the person is told to stop sharing it before anything else. A plan of one
// client, such as Claude Code's, never serves the agent, so where it is kept is no matter.
func (g linkGrant) refused() string {
	serves, device := false, false
	for _, p := range g.Plans {
		if p.Kind == "api_key" {
			return linkKeys
		}
		device = device || p.onDevice()
		serves = serves || p.Client == ""
	}
	switch {
	case device:
		return linkDevice
	case !serves:
		return linkNoPlans
	}
	return ""
}

// serves reports whether the grant serves a model to any app now: Dari's router where Dari routes for the
// person, or one of its plans' models.
func (g linkGrant) serves(model string) bool {
	if model == dariRouter {
		return g.Routes == nil || *g.Routes
	}
	if strings.HasPrefix(model, linkRouterPrefix) {
		_, ok := g.router(model)
		return ok
	}
	return slices.ContainsFunc(g.Models, func(m linkModel) bool { return m.ID == model })
}

// model is what a message asks Dari for: the model chosen, which the grant must still serve, or else Dari's
// router, and where Dari won't route for the person, the first model it offers (one it deprecated only when it
// serves no other).
func (g linkGrant) model(chosen string) (string, error) {
	switch {
	case chosen != "" && chosen != dariRouter && g.serves(chosen):
		return chosen, nil
	case chosen != "" && chosen != dariRouter:
		return "", fmt.Errorf("Dari: the plans this agent's connection shares no longer serve %s: choose another model on the hire's Model tab", shortModel(chosen))
	case g.serves(dariRouter):
		return dariRouter, nil
	case g.firstOffered() != "":
		return g.firstOffered(), nil
	case len(g.Models) > 0:
		return g.Models[0].ID, nil
	}
	return "", errors.New("Dari: the plans this agent's connection shares serve no model now")
}

// firstModel is what an agent newly connected asks Dari for: the model it had on Dari Link, such as when a plan
// is signed in again, while the grant serves it; else the first model of the plans it shares. Dari's router is
// what the person picks, not where an agent starts: it is kept only from a connection it had, since one put on
// Dari Link before it was ever connected has it only as a placeholder.
func (g linkGrant) firstModel(had Model, connected bool) string {
	if had.Provider == dariLink && had.Model != "" && (had.Model != dariRouter || connected) && g.serves(had.Model) {
		return had.Model
	}
	if g.app.own {
		// The operator's gateway has no router: none until the plan offers a model.
		return g.firstOffered()
	}
	return firstOf(g.firstOffered(), dariRouter)
}

// firstOffered is the first of the plans' models the grant offers now, leaving out those Dari deprecated, or ""
// for none.
func (g linkGrant) firstOffered() string {
	for _, c := range g.choices("") {
		if c.ID != dariRouter && !strings.HasPrefix(c.ID, linkRouterPrefix) {
			return c.ID
		}
	}
	return ""
}

// LinkChoice is a model a hire on Dari Link may think with, as the console offers it: Dari's
// default router, a named router, or a model of one of the plans its grant shares.
type LinkChoice struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Plan string `json:"plan,omitempty"`
}

// choices are the models the grant serves a hire now: Dari's router first, where Dari routes for
// the person, then their own routers and each plan's models. A model Dari deprecated is offered only as current, the one the
// agent thinks with.
func (g linkGrant) choices(current string) []LinkChoice {
	out := []LinkChoice{}
	if g.serves(dariRouter) {
		out = append(out, LinkChoice{ID: dariRouter, Name: "Dari Router"})
	}
	for _, r := range g.Routers {
		out = append(out, LinkChoice{ID: linkRouterPrefix + r.ID, Name: firstOf(r.Name, r.ID), Plan: "Router"})
	}
	// A deprecated model counts as already offered, so it is left out: deprecated wherever Dari lists it so, under a
	// plan or among what any app can name.
	seen := map[string]bool{}
	g.eachModel(func(m linkModel) {
		if m.Deprecated && m.ID != current {
			seen[m.ID] = true
		}
	})
	add := func(m linkModel, plan string) {
		if seen[m.ID] || !g.serves(m.ID) {
			return
		}
		seen[m.ID] = true
		out = append(out, LinkChoice{ID: m.ID, Name: firstOf(m.Name, shortModel(m.ID)), Plan: plan})
	}
	for _, p := range g.Plans {
		if p.Client == "" && p.Kind != "api_key" {
			for _, m := range p.Models {
				add(m, p.Title)
			}
		}
	}
	for _, m := range g.Models {
		add(m, "")
	}
	return out
}

// contextWindow is the largest prompt Dari takes for model on the grant, or zero where Dari doesn't say.
func (g linkGrant) contextWindow(model string) int {
	if model == dariRouter {
		return g.RoutingContextWindow
	}
	window := 0
	g.eachModel(func(m linkModel) {
		if m.ID == model && window == 0 {
			window = m.ContextWindow
		}
	})
	return window
}

// eachModel calls fn with each model the grant lists, under its plans and among what any app can name.
func (g linkGrant) eachModel(fn func(linkModel)) {
	for _, p := range g.Plans {
		for _, m := range p.Models {
			fn(m)
		}
	}
	for _, m := range g.Models {
		fn(m)
	}
}

// shortModel is a model's ID without Dari's prefix: gpt-5.5 for dari/model/openai/gpt-5.5.
func shortModel(id string) string {
	return id[strings.LastIndex(id, "/")+1:]
}

// unavailable says why the grant can't serve a message now, when Dari says it can't.
func (g linkGrant) unavailable() string {
	if g.State != "unavailable" {
		return ""
	}
	until := ""
	if t, err := time.Parse(time.RFC3339, g.AvailableAt); err == nil {
		until = " until " + t.UTC().Format("Jan 2 15:04 MST")
	}
	switch g.Reason {
	case "subscription_exhausted":
		return "Dari: the plans you shared are at their usage limits" + until + "."
	case "grant_budget_exhausted":
		return "Dari: this agent used the most you allowed it at Dari" + until + "."
	case "plan_moved", "credentials_missing":
		// Dari stopped keeping the plan where it was, or the provider ended the sign-in Dari kept.
		return "Dari: " + firstOf(g.planTitles(), "the plans you shared") + " must be signed in again: Reconnect on the hire's Model tab."
	case "model_not_granted":
		return "Dari: this agent's connection shares no plan now. Reconnect on the hire's Model tab."
	}
	return "Dari can't serve this agent now (" + firstOf(g.Reason, "unavailable") + ")."
}

// signedOut is a reason Dari gives for a plan that must be signed in again: Dari stopped keeping it where it
// was, or the provider ended the sign-in Dari kept.
func signedOut(reason string) bool { return reason == "plan_moved" || reason == "credentials_missing" }

// reconnect is why only reconnecting serves the grant again, as the console says beside Reconnect: "device"
// where it shares a plan kept on the person's computer, "sign_in" where Dari says a plan the grant shares must be
// signed in again, "no_plan" where the connection shares no plan now, and empty otherwise. A plan or the person
// at a limit is none of them.
func (g linkGrant) reconnect() string {
	if g.refused() == linkDevice {
		return "device"
	}
	if g.State == "unavailable" && g.Reason == "model_not_granted" {
		return "no_plan"
	}
	if g.State == "unavailable" && signedOut(g.Reason) {
		return "sign_in"
	}
	for _, p := range g.Plans {
		if p.NeedsReconnect || signedOut(p.Reason) {
			return "sign_in"
		}
	}
	return ""
}

// onDevice reports whether a plan that serves the agent has its sign-in kept on the person's computer rather
// than by Dari. A plan of one client serves the agent from nowhere, so it is never one.
func (p linkPlan) onDevice() bool { return p.Client == "" && (p.KeptBy == "device" || p.Device != nil) }

// deviceNames names the plans kept on the person's computer, and which computer: "ChatGPT (MacBook Pro)".
func (g linkGrant) deviceNames() string {
	var names []string
	for _, p := range g.Plans {
		if !p.onDevice() {
			continue
		}
		name := firstOf(p.Title, "a plan")
		if p.Device != nil && p.Device.Name != "" {
			name += " (" + p.Device.Name + ")"
		}
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return firstOf(strings.Join(names, " and "), "a plan")
}

// planTitles names the plans that need signing in again.
func (g linkGrant) planTitles() string {
	var names []string
	for _, p := range g.Plans {
		if (p.NeedsReconnect || signedOut(p.Reason)) && p.Title != "" && !slices.Contains(names, p.Title) {
			names = append(names, p.Title)
		}
	}
	return strings.Join(names, " and ")
}

// linkError is what Dari's token endpoint refused with.
type linkError struct{ Code, Description string }

func (e *linkError) Error() string {
	if e.Description == "" {
		return "Dari Link refused: " + e.Code
	}
	return "Dari Link refused: " + e.Code + ": " + e.Description
}

// linkPost calls an app's token endpoint as the app, and returns what it answered.
func linkPost(ctx context.Context, app linkApp, form url.Values) ([]byte, error) {
	form.Set("client_id", app.id)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, app.url+"/v1/link/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(url.QueryEscape(app.id), url.QueryEscape(app.secret))
	res, err := app.http().Do(req)
	if err != nil {
		return nil, fmt.Errorf("Dari Link did not answer: %w", netErr(err))
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK {
		var le struct {
			Error       string `json:"error"`
			Description string `json:"error_description"`
		}
		_ = json.Unmarshal(raw, &le)
		return nil, &linkError{Code: firstOf(le.Error, res.Status), Description: oneLine(le.Description, 200)}
	}
	return raw, nil
}

// linkToken calls an app's token endpoint for a grant's tokens, and what the grant shares now.
func (e *Ext) linkToken(ctx context.Context, app linkApp, form url.Values) (linkGrant, error) {
	raw, err := linkPost(ctx, app, form)
	if err != nil {
		return linkGrant{}, err
	}
	var g linkGrant
	if err := json.Unmarshal(raw, &g); err != nil || g.AccessToken == "" {
		return linkGrant{}, errors.New("Dari Link answered with no token")
	}
	g.app = app
	if app.own {
		// The operator's gateway serves a hire one plan's models and nothing else: no router picks for it.
		none := false
		g.Routers, g.Routes = nil, &none
		return g, nil
	}
	// Accept only the Gateway's own /<id>/v1 route, even on refresh.
	g.Routers = slices.DeleteFunc(g.Routers, func(r linkRouter) bool {
		return !r.Serves || r.Model != dariRouter || r.ID == "" || r.ID == "." || r.ID == ".." ||
			strings.ContainsAny(r.ID, `/\%`) || r.Endpoint != app.url+"/"+url.PathEscape(r.ID)+"/v1"
	})
	return g, nil
}

// linkKept is the grant a hire thinks with, as it is kept: its refresh token, sealed in the
// credentials of the person whose connection the agent is on, or on the agent itself for one connected before
// connections were a person's. Empty is none.
func (e *Ext) linkKept(org string, c hire) (string, *linkBound, error) {
	if c.ModelFrom == "" {
		// As it is kept now, not as c was read: another refresh may have kept a newer token since. Only while it
		// is still the same hire on a grant of its own: a key given it since is no grant.
		now, err := e.get(org, c.Name)
		switch {
		case errors.Is(err, errNoAgent):
			return c.KeySealed, nil, nil
		case err != nil:
			return "", nil, err
		case now.Session == c.Session && now.ModelFrom == "" && now.Provider == dariLink:
			return now.KeySealed, nil, nil
		}
		return c.KeySealed, nil, nil
	}
	st, err := e.all(org)
	if err != nil {
		return "", nil, err
	}
	cr, err := e.read(st, org, c.ModelFrom)
	if err != nil || cr == nil {
		return "", nil, err
	}
	return cr.Link, cr.LinkOn, nil
}

// linkKeep keeps now in place of was, the grant c thinks with, where it is kept, unless it was changed since:
// empty is a grant that ended.
func (e *Ext) linkKeep(org string, c hire, was, now string) {
	if c.ModelFrom == "" {
		_ = e.update(org, c.Name, func(p *hire) error {
			if p.ModelFrom != "" || p.Provider != dariLink || p.KeySealed != was {
				return errNoChange
			}
			p.KeySealed = now
			return nil
		})
		return
	}
	_ = e.change(org, func(st *orgState) error {
		cr := st.Creds[c.ModelFrom]
		if cr == nil || cr.Link != was {
			return errNoChange
		}
		if cr.Link = now; now == "" {
			cr.LinkOn = nil
		}
		if cr.empty() {
			delete(st.Creds, c.ModelFrom)
		}
		return nil
	})
	e.forget(org)
}

// linked reports whether a hire on Dari Link has a grant to think with. An error is not knowing: where it is
// kept could not be read.
func (e *Ext) linked(org string, c hire) (bool, error) {
	if c.Provider != dariLink {
		return false, nil
	}
	sealed, _, err := e.linkKept(org, c)
	return sealed != "", err
}

// linkWhere is how a person connects the grant a hire thinks with, as the console names it: the button to
// click, and where it is. That is their saved credentials, or for one with a grant of its own, its Model tab.
func linkWhere(c hire) (button, place string) {
	if c.ModelFrom != "" {
		return "Connect Subscription", "under Credentials in the console"
	}
	return "Connect With Dari", "on the hire's Model tab"
}

// linkRefresh asks Dari for a fresh access token from the grant's refresh token, and with it what the grant
// shares and serves now. A refresh token that turns over is kept; one Dari ended leaves the agent, and every
// other on the same connection, unconnected.
func (e *Ext) linkRefresh(ctx context.Context, org string, c hire) (linkGrant, error) {
	// Refreshes of one saved grant take turns on this server: one that turns the token over keeps the new one
	// before the next reads it, so none is sent with the token it replaced.
	where := org + "\x00hire\x00" + c.Name
	if c.ModelFrom != "" {
		where = org + "\x00creds\x00" + c.ModelFrom
	}
	mu, _ := e.refreshing.LoadOrStore(where, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	return e.linkRefreshWith(ctx, org, c, true)
}

// refusedSettle is how long a refresh refused as ended waits for another server that may have just turned the
// token over to keep the new one.
const refusedSettle = time.Second

func (e *Ext) linkRefreshWith(ctx context.Context, org string, c hire, again bool) (linkGrant, error) {
	sealed, on, err := e.linkKept(org, c)
	if err != nil {
		return linkGrant{}, err
	}
	button, place := linkWhere(c)
	if sealed == "" {
		return linkGrant{}, errors.New("it isn't connected with Dari: " + button + " " + place)
	}
	app, ok := e.appOf(on)
	if !ok {
		// Connected where this server no longer has its app: the grant stays where it is, and goes nowhere else.
		return linkGrant{}, errors.New("its subscription was connected where this server is no longer set up to use it: " + button + " again " + place)
	}
	refresh, err := e.host.Unseal(sealed)
	if err != nil {
		return linkGrant{}, err
	}
	if app.own {
		if err := e.ownCheck(ctx, app); err != nil {
			return linkGrant{}, err
		}
	}
	g, err := e.linkToken(ctx, app, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}})
	var le *linkError
	switch {
	case errors.As(err, &le) && le.Code == "invalid_grant":
		// Another server refreshing the same grant may have turned the token over: refused with the one it
		// replaced, the grant is asked again with the one kept now, and is ended only when that is refused too.
		if again {
			if !pause(ctx, refusedSettle) {
				return linkGrant{}, ctx.Err()
			}
			if now, _, err := e.linkKept(org, c); err == nil && now != "" && now != sealed {
				return e.linkRefreshWith(ctx, org, c, false)
			}
		}
		// Ended at Dari: no longer connected, so the console offers Connect With Dari again.
		e.linkKeep(org, c, sealed, "")
		if app.own {
			return linkGrant{}, errors.New("its subscription was disconnected: " + button + " again " + place)
		}
		return linkGrant{}, errors.New("its Dari connection was ended at Dari: " + button + " again " + place)
	case err != nil:
		return linkGrant{}, err
	}
	if g.RefreshToken != "" && g.RefreshToken != refresh {
		// A token that turns over is kept, so the next message has it, even when this one is refused.
		if turned, err := e.host.Seal(g.RefreshToken); err == nil {
			e.linkKeep(org, c, sealed, turned)
		}
	}
	if app.own {
		// What the gateway shares is looked at whenever it is asked: only the one plan that was approved.
		if _, err := g.ownPlan(on.Plan); err != nil {
			return linkGrant{}, fmt.Errorf("its subscription can't be used as it is shared now (%w): %s again %s", err, button, place)
		}
	}
	return g, nil
}

// linkAccess makes the access token one message of a hire's is served with, once Dari says the
// grant still shares only plans and can serve it now, and the model the message asks Dari for, with the largest
// prompt Dari takes for it where Dari says. Anything else is why the message gets no answer, worded for the person.
func (e *Ext) linkAccess(ctx context.Context, org string, c hire) (Model, string, error) {
	m, token, err := e.linkServes(ctx, org, c)
	if err != nil && c.ModelFrom != "" {
		// Its connection is the person's, which they connect again in their credentials, not on its Model tab.
		_, place := linkWhere(c)
		err = errors.New(strings.ReplaceAll(err.Error(), "on the hire's Model tab", place))
	}
	return m, token, err
}

func (e *Ext) linkServes(ctx context.Context, org string, c hire) (Model, string, error) {
	g, err := e.linkRefresh(ctx, org, c)
	if err != nil {
		return Model{}, "", err
	}
	m, token, err := e.linkServed(ctx, g, c)
	if err != nil && g.app.own {
		// Dari has no part in a connection at the operator's gateway.
		err = errors.New(strings.NewReplacer("Dari: ", "Your subscription: ", "Dari can't", "Your subscription can't").Replace(err.Error()))
	}
	return m, token, err
}

// linkServed is the model and token a message is served with on the grant as it was just refreshed.
func (e *Ext) linkServed(ctx context.Context, g linkGrant, c hire) (Model, string, error) {
	switch g.refused() {
	case linkKeys:
		return Model{}, "", errors.New("Dari: this agent's connection now shares an API key, and a hire uses only the plans you share. Stop sharing the key at link.dari.dev")
	case linkDevice:
		return Model{}, "", fmt.Errorf("Dari: this agent's connection shares %s kept on your computer, so it can't answer while that computer is off. Reconnect on the hire's Model tab and connect the plan again for Dari to keep", g.deviceNames())
	case linkNoPlans:
		return Model{}, "", errors.New("Dari: this agent's connection shares no plan it can use now, such as a ChatGPT plan. Share one at link.dari.dev")
	}
	if why := g.unavailable(); why != "" {
		return Model{}, "", errors.New(why)
	}
	model, err := g.model(c.Model.Model)
	if err != nil {
		return Model{}, "", err
	}
	if g.app.own {
		// The worker is given a token that reaches the one plan for the one model, and nothing else of the grant.
		child, err := e.ownChild(ctx, g, model)
		if err != nil {
			return Model{}, "", err
		}
		return Model{Provider: dariLink, Model: model, BaseURL: g.app.url + "/v1", ContextWindow: g.contextWindow(model)}, child, nil
	}
	if r, ok := g.router(model); ok {
		return Model{Provider: dariLink, Model: r.Model, BaseURL: r.Endpoint, ContextWindow: r.ContextWindow}, g.AccessToken, nil
	}
	return Model{Provider: dariLink, Model: model, BaseURL: g.app.url + "/v1", ContextWindow: g.contextWindow(model)}, g.AccessToken, nil
}

// revokeSealed ends the Dari Link grant a hire had to itself, if it had one, as when it is removed
// or given another model. One on a person's connection has none: that grant is the person's to end.
func (e *Ext) revokeSealed(was hire) {
	if was.Provider == dariLink && was.ModelFrom == "" {
		e.revokeSealedLink(was.KeySealed, nil)
	}
}

// revokeSealedLink ends a grant by its sealed refresh token, with the app it is bound to; empty is none. One
// whose app the server no longer has is left: there is nobody here to end it with.
func (e *Ext) revokeSealedLink(sealed string, on *linkBound) {
	app, ok := e.appOf(on)
	if sealed == "" || !ok {
		return
	}
	if token, err := e.host.Unseal(sealed); err == nil {
		e.revokeLink(app, token)
	}
}

// revokeLink ends a grant with its app, in the background: the agent is done with it whatever the app says.
func (e *Ext) revokeLink(app linkApp, refresh string) {
	if !app.on() || refresh == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		form := url.Values{"client_id": {app.id}, "token": {refresh}}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, app.url+"/v1/link/revoke", strings.NewReader(form.Encode()))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.SetBasicAuth(url.QueryEscape(app.id), url.QueryEscape(app.secret))
		res, err := app.http().Do(req)
		if err != nil {
			e.host.Log().Warn("hire: a Dari Link grant was not revoked", "err", netErr(err))
			return
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			e.host.Log().Warn("hire: a Dari Link grant was not revoked", "status", res.StatusCode)
		}
	}()
}

// netErr is why a call did not get an answer, without the address it went to.
func netErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
