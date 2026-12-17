package hires

// A server can keep people's subscriptions on a gateway its own operator runs, in place of Dari: the same
// gateway software, self-hosted, with this server as its one app. A person connects there as they would with
// Dari, and what they approve is held to more than a grant at Dari is:
//
//   - The gateway says, each time it is asked anything, that it is set up for this server alone: this issuer,
//     this app, this callback, registration closed, plans kept by the gateway and served from it (ownCheck).
//   - A grant shares exactly one plan, a ChatGPT plan the gateway keeps, and nothing else: no key, no plan on a
//     computer, no router (ownPlan). It is bound to the gateway, the app, the callback and that plan as it is
//     saved (linkBound), and is never sent to another.
//   - A message is not served with the grant's own token. The server trades it for a child that reaches that
//     one plan for the one model, for an hour (ownChild), so a key or another plan added to the grant later
//     serves nothing.
//
// Until keeping a provider's sign-in for someone else is cleared with that provider, only a gateway that says
// it serves stand-in accounts is used (ownLive).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Gateway is the server's app at a gateway its operator runs to keep people's subscriptions: its address, an
// origin, and the confidential client provisioned there for this server's callback. With all three, every new
// connection is made there, and none at Dari.
type Gateway struct {
	URL, ClientID, ClientSecret string
}

// ownPlanKind is the kind of plan the operator's gateway keeps that serves a hire: a Claude plan serves only
// Claude Code's own requests.
const ownPlanKind = "openai_codex"

// ownModels is what every model of that plan is named with.
const ownModels = "dari/model/openai/"

// ownLive is whether a gateway that keeps real sign-ins may be used, and not only one of stand-in accounts.
const ownLive = false

// ownChildTTL is how long the token a message is served with lasts.
const ownChildTTL = time.Hour

// ownChildPrefix starts a token bound to one plan.
const ownChildPrefix = "dlk_ct_plan~"

// linkBound is what a saved grant is bound to, for one made at the operator's gateway: the gateway, the app
// and the callback it was made with, and the one plan it shares.
type linkBound struct {
	Issuer   string `json:"issuer"`
	Client   string `json:"client"`
	Redirect string `json:"redirect"`
	Plan     string `json:"plan,omitempty"`
}

// ownApp is the server's app at its operator's gateway.
func (e *Ext) ownApp() linkApp {
	return linkApp{url: e.Gateway.URL, id: e.Gateway.ClientID, secret: e.Gateway.ClientSecret, own: true}
}

// manageURL is where a person changes what a connection shares, and ends it: the connections page of the
// gateway it is bound to, or Dari's.
func manageURL(on *linkBound) string {
	if on != nil {
		return on.Issuer + "/v1/link/connections"
	}
	return "https://link.dari.dev"
}

// bound is what a grant made with app for plan is bound to.
func (e *Ext) bound(app linkApp, plan string) linkBound {
	return linkBound{Issuer: app.url, Client: app.id, Redirect: e.linkRedirect(), Plan: plan}
}

// linkHTTP is the client for calls to Dari Link, and ownHTTP for calls to the operator's gateway, which
// follows no redirect: the app's secret and a person's grant go to that origin and nowhere it points.
var (
	linkHTTP = &http.Client{Timeout: 30 * time.Second}
	ownHTTP  = &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return errors.New("the gateway answered with a redirect")
	}}
)

func (a linkApp) http() *http.Client {
	if a.own {
		return ownHTTP
	}
	return linkHTTP
}

// ownCheck asks the operator's gateway whether it is set up for this server and nothing else, and is an error
// unless it says so: the same issuer, app and callback, registration closed to any other app, plans kept by
// the gateway and served from it, the plan a hire uses among those its tokens can be bound to, and for now,
// stand-in accounts.
func (e *Ext) ownCheck(ctx context.Context, app linkApp) error {
	fail := func(why string) error {
		return errors.New("the gateway that keeps subscriptions for this server did not confirm it is set up for it (" + why + "): its operator checks the gateway")
	}
	redirect := e.linkRedirect()
	body, _ := json.Marshal(map[string]string{"issuer": app.url, "redirect_uri": redirect})
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, app.url+"/v1/link/check", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(app.id, app.secret)
	res, err := app.http().Do(req)
	if err != nil {
		return fail("it did not answer: " + netErr(err).Error())
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<16))
	if res.StatusCode != http.StatusOK {
		return fail(res.Status)
	}
	var info struct {
		Issuer       string   `json:"issuer"`
		ClientID     string   `json:"client_id"`
		RedirectURI  string   `json:"redirect_uri"`
		Registration string   `json:"registration"`
		Inference    string   `json:"inference"`
		KeepModes    []string `json:"keep_modes"`
		PlanPins     []string `json:"plan_pins"`
		Synthetic    bool     `json:"synthetic"`
	}
	switch err := json.Unmarshal(raw, &info); {
	case err != nil:
		return fail("its answer could not be read")
	case info.Issuer != app.url || info.ClientID != app.id || info.RedirectURI != redirect:
		return fail("it is set up for another server")
	case info.Registration != "restricted" || info.Inference != "cloud" || !slices.Equal(info.KeepModes, []string{linkKeep}):
		return fail("it is not restricted to plans it keeps and serves itself")
	case !slices.Contains(info.PlanPins, ownPlanKind):
		return fail("it binds no token to a ChatGPT plan")
	case !info.Synthetic && !ownLive:
		return fail("it keeps real sign-ins, which this server does not use yet")
	}
	return nil
}

// ownPlan is the one plan a grant at the operator's gateway shares, and an error for a grant that is anything
// but that: a ChatGPT plan the gateway keeps, serving any app the models it lists, with no key, no plan on a
// computer and no sign-in handed over. plan is the one it was bound to when it was approved, and empty as it
// is approved, when it must also be ready to serve.
func (g linkGrant) ownPlan(plan string) (linkPlan, error) {
	if len(g.Credentials) > 0 && string(g.Credentials) != "null" {
		return linkPlan{}, errors.New("it hands over a sign-in")
	}
	if g.Scope != "route" || len(g.Plans) != 1 {
		return linkPlan{}, errors.New("it shares more or less than one plan")
	}
	p := g.Plans[0]
	ready := g.State == "ready" && p.State == "ready"
	switch {
	case p.ID == "" || p.Kind != ownPlanKind:
		return linkPlan{}, errors.New("it shares no ChatGPT plan")
	case plan != "" && p.ID != plan:
		return linkPlan{}, errors.New("it shares another account than the one approved")
	case p.KeptBy != linkKeep || p.Device != nil || p.Client != "" || p.ModelPrefix != "":
		return linkPlan{}, errors.New("its plan is not one the gateway keeps for any app")
	case plan == "" && !ready:
		return linkPlan{}, errors.New("its plan can't serve now")
	case !ready:
		// At a limit, say: what it lists then is no measure of what it is.
		return p, nil
	case len(p.Models) == 0 || len(g.Models) == 0:
		return linkPlan{}, errors.New("its plan serves no model")
	}
	named := func(id string) bool {
		return slices.ContainsFunc(p.Models, func(m linkModel) bool { return m.ID == id })
	}
	for _, m := range p.Models {
		if !strings.HasPrefix(m.ID, ownModels) {
			return linkPlan{}, errors.New("its plan serves a model that is not its own")
		}
	}
	for _, m := range g.Models {
		if !named(m.ID) {
			return linkPlan{}, errors.New("it serves a model its plan does not")
		}
	}
	return p, nil
}

// ownChild trades the grant's token for the one a message is served with: bound to the grant's one plan and
// to model, for an hour. The gateway's answer must say the same plan, kind and model back, and be a token of
// the kind that is bound to a plan.
func (e *Ext) ownChild(ctx context.Context, g linkGrant, model string) (string, error) {
	p, err := g.ownPlan("")
	if err != nil {
		return "", fmt.Errorf("its subscription can't serve now: %w", err)
	}
	if !slices.ContainsFunc(p.Models, func(m linkModel) bool { return m.ID == model }) {
		return "", fmt.Errorf("its subscription does not serve %s", shortModel(model))
	}
	raw, err := linkPost(ctx, g.app, url.Values{
		"grant_type":         {"urn:ietf:params:oauth:grant-type:token-exchange"},
		"subject_token":      {g.AccessToken},
		"subject_token_type": {"urn:ietf:params:oauth:token-type:access_token"},
		"plan_id":            {p.ID},
		"plan_kind":          {ownPlanKind},
		"model":              {model},
		"expires_in":         {fmt.Sprint(int(ownChildTTL / time.Second))},
	})
	if err != nil {
		return "", fmt.Errorf("its subscription would not serve %s now: %w", shortModel(model), err)
	}
	var child struct {
		AccessToken string `json:"access_token"`
		PlanID      string `json:"plan_id"`
		PlanKind    string `json:"plan_kind"`
		Models      []struct {
			Model    string  `json:"model"`
			Thinking *string `json:"thinking"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &child); err != nil || !strings.HasPrefix(child.AccessToken, ownChildPrefix) ||
		child.PlanID != p.ID || child.PlanKind != ownPlanKind ||
		len(child.Models) != 1 || child.Models[0].Model != model || child.Models[0].Thinking != nil {
		return "", errors.New("the gateway that keeps subscriptions gave no token bound to the plan and model asked for")
	}
	return child.AccessToken, nil
}
