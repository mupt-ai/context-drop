package linear

import (
	"cmp"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/extensions/sdk"
)

// Name is the extension's name and the capability a mod needs to use it.
const Name = "linear"

//go:embed logo.svg
var logo []byte

var logoURL = "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString(logo)

func init() {
	sdk.Register(Name, Build)
}

// Build constructs the in-process Linear extension from environment configuration.
func Build(_ context.Context, cfg sdk.BuildContext) (sdk.Extension, error) {
	clientID := strings.TrimSpace(cfg.Env("CONTEXT_DROP_LINEAR_CLIENT_ID"))
	clientSecret := strings.TrimSpace(cfg.Env("CONTEXT_DROP_LINEAR_CLIENT_SECRET"))
	webhookSecret := strings.TrimSpace(cfg.Env("CONTEXT_DROP_LINEAR_WEBHOOK_SECRET"))
	if !cfg.HasTokenKey {
		if clientID != "" {
			return nil, errors.New("linear needs CONTEXT_DROP_TOKEN_KEY to store tokens")
		}
		return nil, nil
	}
	if clientID != "" && (clientSecret == "" || webhookSecret == "") {
		return nil, errors.New("a Linear app needs CONTEXT_DROP_LINEAR_CLIENT_SECRET and CONTEXT_DROP_LINEAR_WEBHOOK_SECRET with CONTEXT_DROP_LINEAR_CLIENT_ID")
	}
	return &Ext{
		ClientID:      clientID,
		ClientSecret:  clientSecret,
		WebhookSecret: webhookSecret,
		API:           strings.TrimRight(strings.TrimSpace(cfg.Env("CONTEXT_DROP_LINEAR_API_URL")), "/"),
		TokenURL:      strings.TrimRight(strings.TrimSpace(cfg.Env("CONTEXT_DROP_LINEAR_TOKEN_URL")), "/"),
	}, nil
}

// Prefix starts every Linear send target: "linear:ENG-123".
const Prefix = "linear:"

// footer ends every comment an agent posts, so its own comments are never pushed back to it.
const footer = "reply in a comment to answer"

// oauthStateTTL is how long an OAuth install link stays valid (matching console Connect's 10 minutes).
const oauthStateTTL = 10 * time.Minute

// Ext connects orgs to Linear. With a Linear OAuth app (ClientID set), an admin approves the app in a
// browser and its comments appear as the app; without one, an org gives it an admin's API key.
type Ext struct {
	// The Linear OAuth app, if the server has one. WebhookSecret signs the app's webhooks.
	ClientID      string
	ClientSecret  string
	WebhookSecret string
	// API is the GraphQL endpoint and TokenURL the OAuth token endpoint; empty means Linear's.
	API      string
	TokenURL string
	// RefreshInterval and RefreshWindow control background OAuth token refresh in Run.
	// Zero values default to 1 hour and 2 hours respectively.
	RefreshInterval time.Duration
	RefreshWindow   time.Duration

	host sdk.Host
}

func (e *Ext) oauth() bool { return e.ClientID != "" }

func (e *Ext) publicURL() string { return strings.TrimRight(e.host.PublicURL(), "/") }

// Install is an org's connection to a Linear workspace. Its key and webhook secret are sealed.
type Install struct {
	Org       string `json:"org"`
	LinearOrg string `json:"linear_org"`
	Name      string `json:"name"`
	UserID    string `json:"user_id"`
	UserName  string `json:"user_name"`
	// An API key install: the key, and the webhook it made with its own secret.
	KeySealed    string `json:"key_sealed,omitempty"`
	WebhookID    string `json:"webhook_id,omitempty"`
	SecretSealed string `json:"secret_sealed,omitempty"`
	// An OAuth install: the app's tokens. Its webhooks are the app's, signed with Ext.WebhookSecret.
	TokenSealed   string    `json:"token_sealed,omitempty"`
	RefreshSealed string    `json:"refresh_sealed,omitempty"`
	Expires       time.Time `json:"expires,omitempty"`
	InstalledBy   string    `json:"installed_by"`
	InstalledAt   time.Time `json:"installed_at"`
}

// Route sends new comments on an issue to the agents that commented on it.
type Route struct {
	Org        string    `json:"org"`
	IssueID    string    `json:"issue_id"`
	Identifier string    `json:"identifier"`
	Agents     []string  `json:"agents"`
	At         time.Time `json:"at"`
}

type state struct {
	Installs []Install `json:"installs,omitempty"`
	Routes   []Route   `json:"routes,omitempty"`
}

// routeTTL is how long a route lives after its last use.
const routeTTL = 30 * 24 * time.Hour

// ErrNotInstalled means the org has not connected Linear.
var ErrNotInstalled = errors.New("this org has not connected Linear; run `cdrop linear install`")

// Name implements sdk.Extension.
func (e *Ext) Name() string { return Name }

// Capabilities implements sdk.Capable.
func (e *Ext) Capabilities() []string { return []string{Name} }

// Owns reports whether a target is a Linear issue.
func (e *Ext) Owns(target string) bool { return strings.HasPrefix(target, Prefix) }

// Register implements sdk.Extension.
func (e *Ext) Register(mux *http.ServeMux, h sdk.Host) error {
	e.host = h
	e.Public(mux)
	// A person's browser opens this, and that person can reach the server: on a tailnet, they are on it.
	mux.HandleFunc("GET /v1/linear/oauth", e.handleOAuth)
	return nil
}

// Public implements sdk.Publisher: Linear's servers deliver comment webhooks.
func (e *Ext) Public(mux *http.ServeMux) {
	if e.host == nil {
		return
	}
	mux.HandleFunc("POST /v1/linear/events", e.handleEvents)
}

func (e *Ext) get(org string) (state, error) {
	var st state
	_, err := e.host.Get(Name, org, &st)
	return st, err
}

// update changes an org's state, with no other server changing it in between.
func (e *Ext) update(ctx context.Context, org string, fn func(*state) error) error {
	var st state
	return e.host.Update(ctx, Name, org, &st, func() error { return fn(&st) })
}

func (e *Ext) install(org string) (Install, bool) {
	st, err := e.get(org)
	if err != nil || len(st.Installs) == 0 {
		return Install{}, false
	}
	return st.Installs[0], true
}

// client is the org's Linear client, refreshing an OAuth token that is about to expire.
func (e *Ext) client(ctx context.Context, org string) (Client, *agentapi.Error) {
	in, ok := e.install(org)
	if !ok {
		return Client{}, agentapi.Errorf("not_found", "%v", ErrNotInstalled)
	}
	if in.KeySealed != "" {
		key, err := e.host.Unseal(in.KeySealed)
		if err != nil {
			return Client{}, agentapi.Errorf("internal", "%v", err)
		}
		return Client{Auth: key, URL: e.API}, nil
	}
	tok, err := e.token(ctx, org)
	if err != nil {
		return Client{}, agentapi.Errorf("forbidden", "Linear sign-in expired; run `cdrop linear install` again: %v", err)
	}
	return Client{Auth: "Bearer " + tok, URL: e.API}, nil
}

// token is an OAuth install's access token, refreshed when it has under five minutes left. The
// refresh holds the org's state, so two servers never spend the same refresh token.
func (e *Ext) token(ctx context.Context, org string) (string, error) {
	return e.refreshTokenWithin(ctx, org, 5*time.Minute)
}

func (e *Ext) refreshTokenWithin(ctx context.Context, org string, window time.Duration) (string, error) {
	in, ok := e.install(org)
	if !ok {
		return "", ErrNotInstalled
	}
	if time.Until(in.Expires) > window {
		return e.host.Unseal(in.TokenSealed)
	}
	var access string
	err := e.update(ctx, org, func(st *state) error {
		if len(st.Installs) == 0 {
			return ErrNotInstalled
		}
		cur := &st.Installs[0]
		if cur.TokenSealed == "" || cur.RefreshSealed == "" {
			return nil
		}
		if time.Until(cur.Expires) > window { // another server refreshed it meanwhile
			var err error
			access, err = e.host.Unseal(cur.TokenSealed)
			return err
		}
		refresh, err := e.host.Unseal(cur.RefreshSealed)
		if err != nil {
			return err
		}
		tok, err := Exchange(ctx, e.TokenURL, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh},
			"client_id": {e.ClientID}, "client_secret": {e.ClientSecret}})
		if err != nil {
			return err
		}
		access = tok.Access
		return e.storeToken(cur, tok)
	})
	return access, err
}

// storeToken seals a token into an install using Host.
func (e *Ext) storeToken(in *Install, tok Token) error {
	a, err := e.host.Seal(tok.Access)
	if err != nil {
		return err
	}
	r, err := e.host.Seal(tok.Refresh)
	if err != nil {
		return err
	}
	in.TokenSealed, in.RefreshSealed, in.Expires = a, r, tok.Expires
	return nil
}

// saveInstall records an install unless another org already has that Linear workspace.
func (e *Ext) saveInstall(inst Install) error {
	if err := e.host.Claim(Name, inst.LinearOrg, inst.Org); err != nil {
		return err
	}
	var old string
	err := e.update(context.Background(), inst.Org, func(st *state) error {
		if len(st.Installs) > 0 {
			old = st.Installs[0].LinearOrg
		}
		st.Installs = []Install{inst}
		return nil
	})
	if err != nil {
		// Free the workspace unless the org's saved install uses it (another install may have won).
		if st, gerr := e.get(inst.Org); gerr == nil && (len(st.Installs) == 0 || st.Installs[0].LinearOrg != inst.LinearOrg) {
			_ = e.host.Release(Name, inst.LinearOrg, inst.Org)
		}
	}
	if err == nil && old != "" && old != inst.LinearOrg {
		_ = e.host.Release(Name, old, inst.Org)
	}
	return err
}

func asPoolError(err error) *agentapi.Error {
	var perr *agentapi.Error
	if errors.As(err, &perr) {
		return perr
	}
	var le *Error
	if errors.As(err, &le) {
		if strings.Contains(strings.ToLower(le.Message), "not found") || strings.HasPrefix(le.Message, "no issue") {
			return agentapi.Errorf("not_found", "%v", err)
		}
		return agentapi.Errorf("bad_request", "%v", err)
	}
	return agentapi.Errorf("internal", "%v", err)
}

// ── install ─────────────────────────────────────────────────────────────────

func (e *Ext) installWithKey(ctx context.Context, c sdk.Caller, key string) (Workspace, *agentapi.Error) {
	cl := Client{Auth: key, URL: e.API}
	who, err := cl.Whoami(ctx)
	if err != nil {
		return Workspace{}, agentapi.Errorf("bad_request", "Linear refused the key: %v", err)
	}
	if owner, ok, _ := e.host.Owner(Name, who.OrgID); ok && owner != c.Org {
		return Workspace{}, agentapi.Errorf("exists", "Linear workspace %s is already connected to another org", who.OrgName)
	}
	old, _ := e.install(c.Org)

	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return Workspace{}, agentapi.Errorf("failed", "%v", err)
	}
	secret := hex.EncodeToString(buf)
	keySealed, err := e.host.Seal(key)
	if err != nil {
		return Workspace{}, agentapi.Errorf("failed", "%v", err)
	}
	secretSealed, err := e.host.Seal(secret)
	if err != nil {
		return Workspace{}, agentapi.Errorf("failed", "%v", err)
	}
	hook, err := cl.CreateWebhook(ctx, e.publicURL()+"/v1/linear/events", secret)
	if err != nil {
		return Workspace{}, agentapi.Errorf("bad_request", "Linear did not create the webhook (the key must belong to a workspace admin): %v", err)
	}
	// saveInstall checks again: another org may have connected this workspace meanwhile.
	err = e.saveInstall(Install{Org: c.Org, LinearOrg: who.OrgID, Name: who.OrgName, UserID: who.UserID, UserName: who.UserName,
		KeySealed: keySealed, WebhookID: hook, SecretSealed: secretSealed, InstalledBy: c.Machine, InstalledAt: time.Now().UTC()})
	if err != nil {
		_ = cl.DeleteWebhook(ctx, hook)
		if errors.Is(err, sdk.ErrTaken) {
			return Workspace{}, agentapi.Errorf("exists", "Linear workspace %s is already connected to another org", who.OrgName)
		}
		return Workspace{}, agentapi.Errorf("failed", "%v", err)
	}
	e.deleteWebhook(ctx, old)
	e.host.Log().Info("linear connected", "org", c.Org, "workspace", who.OrgID, "by", c.Machine)
	e.host.Connection(nil, c.Org, c.Machine, "Linear", who.OrgName, true)
	return who, nil
}

// deleteWebhook removes an API key install's webhook with its own key; it is best effort. An OAuth
// install has no webhook of its own.
func (e *Ext) deleteWebhook(ctx context.Context, in Install) {
	if in.KeySealed == "" || in.WebhookID == "" {
		return
	}
	key, err := e.host.Unseal(in.KeySealed)
	if err != nil {
		return
	}
	if err := (Client{Auth: key, URL: e.API}).DeleteWebhook(ctx, in.WebhookID); err != nil {
		e.host.Log().Warn("linear webhook not deleted", "org", in.Org, "err", err)
	}
}

// Disconnect takes the org's workspace away, with the webhook an API key made for it.
func (e *Ext) Disconnect(ctx context.Context, org string) (bool, error) {
	in, ok := e.install(org)
	if ok {
		e.deleteWebhook(ctx, in)
	}
	err := e.update(ctx, org, func(st *state) error { *st = state{}; return nil })
	if ok && err == nil {
		_ = e.host.Release(Name, in.LinearOrg, org)
	}
	return ok, err
}

// ── send and read ───────────────────────────────────────────────────────────

// Send comments on an issue. When an agent sends, later comments on the issue are pushed to it.
func (e *Ext) Send(ctx context.Context, c sdk.Caller, target, text, from, replyTo string) (agentapi.SendResult, *agentapi.Error) {
	cl, perr := e.client(ctx, c.Org)
	if perr != nil {
		return agentapi.SendResult{}, perr
	}
	issue, err := cl.Issue(ctx, strings.TrimPrefix(target, Prefix))
	if err != nil {
		return agentapi.SendResult{}, asPoolError(err)
	}
	if replyTo != "" {
		text += "\n\n_— agent `" + replyTo + "`; " + footer + "_"
	} else {
		text += "\n\n_— " + from + "_"
	}
	cm, err := cl.Comment(ctx, issue.ID, text)
	if err != nil {
		return agentapi.SendResult{}, asPoolError(err)
	}
	e.host.Once(Name, cm.ID) // its webhook is nobody's news
	if replyTo != "" {
		if err := e.route(c.Org, issue, replyTo); err != nil {
			e.host.Log().Warn("linear route", "err", err)
		}
	}
	return agentapi.SendResult{ID: Prefix + issue.Identifier, Delivered: true, Via: Name}, nil
}

func (e *Ext) route(org string, issue Issue, agent string) error {
	return e.update(context.Background(), org, func(st *state) error {
		now := time.Now().UTC()
		st.Routes = slices.DeleteFunc(st.Routes, func(r Route) bool { return now.Sub(r.At) > routeTTL })
		for i := range st.Routes {
			r := &st.Routes[i]
			if r.IssueID == issue.ID {
				r.At = now
				if !slices.Contains(r.Agents, agent) {
					r.Agents = append(r.Agents, agent)
				}
				return nil
			}
		}
		st.Routes = append(st.Routes, Route{Org: org, IssueID: issue.ID, Identifier: issue.Identifier, Agents: []string{agent}, At: now})
		return nil
	})
}

func (e *Ext) routed(org, issueID string) (Route, bool) {
	st, _ := e.get(org)
	for _, r := range st.Routes {
		if r.IssueID == issueID && time.Since(r.At) <= routeTTL {
			return r, true
		}
	}
	return Route{}, false
}

// ── webhooks: people answering agents ───────────────────────────────────────

type webhook struct {
	Action         string `json:"action"`
	Type           string `json:"type"`
	OrganizationID string `json:"organizationId"`
	Actor          struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"actor"`
	Data struct {
		ID      string `json:"id"`
		Body    string `json:"body"`
		IssueID string `json:"issueId"`
	} `json:"data"`
}

func (e *Ext) handleEvents(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		sdk.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	var hook webhook
	if err := json.Unmarshal(body, &hook); err != nil {
		sdk.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	var inst Install
	if org, ok, _ := e.host.Owner(Name, hook.OrganizationID); ok {
		if in, ok := e.install(org); ok && in.LinearOrg == hook.OrganizationID {
			inst = in
		}
	}
	secret, err := e.WebhookSecret, error(nil)
	if inst.SecretSealed != "" {
		secret, err = e.host.Unseal(inst.SecretSealed)
	}
	if inst.Org == "" || err != nil || Verify(secret, r.Header, body, time.Now()) != nil {
		sdk.WriteError(w, http.StatusUnauthorized, "unauthorized", "bad or unknown webhook")
		return
	}
	w.WriteHeader(http.StatusOK)
	if hook.Type != "Comment" || hook.Action != "create" || hook.Data.IssueID == "" || !e.host.Once(Name, hook.Data.ID) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		e.deliver(ctx, inst.Org, hook)
	}()
}

// deliver pushes a person's comment to the agents that commented on the issue. Comments on other
// issues, and the agents' own comments, go nowhere.
func (e *Ext) deliver(ctx context.Context, org string, hook webhook) {
	if strings.Contains(hook.Data.Body, footer) {
		return // an agent's own comment
	}
	rt, ok := e.routed(org, hook.Data.IssueID)
	if !ok {
		return
	}
	who := hook.Actor.Name
	if who == "" {
		who = "someone"
	}
	text := fmt.Sprintf("Linear comment from %s (a person on the org's Linear) on %s:\n\n%s\n\nReply to them with: cdrop send %s%s \"...\"",
		who, rt.Identifier, hook.Data.Body, Prefix, rt.Identifier)
	styled := agentapi.WithStyle(text, e.host.Style(org))
	// One comment, however many agents it is handed to.
	ctx = sdk.WithMessage(ctx, "linear:"+hook.Data.ID)
	ctx = sdk.WithWords(ctx, hook.Data.Body)
	ctx = sdk.WithMessageDetails(ctx, sdk.MessageDetails{Sender: cmp.Or(hook.Actor.ID, who), Channel: rt.Identifier, Thread: hook.Data.IssueID, ID: hook.Data.ID, Reply: true, ReplyTo: Prefix + rt.Identifier, Team: hook.OrganizationID})
	for _, id := range rt.Agents {
		// A hire has its own instructions for how to write; any other agent is told the org's.
		said := styled
		if e.host.AsApp(org, id) {
			said = text
		}
		if perr := e.host.Deliver(ctx, org, id, said, who+" on Linear"); perr != nil {
			e.host.Log().Info("linear delivery failed", "org", org, "agent", id, "err", perr.Message)
		}
	}
}

// Summary says whether the org is connected to Linear, for the dashboard.
func (e *Ext) Summary(_ context.Context, org string) sdk.Summary {
	in, ok := e.install(org)
	if !ok {
		// With the server's Linear app, an owner connects it from the dashboard; without one, the CLI
		// asks for an API key.
		return sdk.Summary{Title: "Linear", Icon: logoURL, Docs: "linear", Order: 2, Setup: "cdrop linear install", Connect: e.oauth()}
	}
	detail := in.Name
	if in.UserName != "" {
		detail += " · as " + in.UserName
	}
	facts := []sdk.Fact{{Label: "Workspace", Value: in.Name}}
	if in.UserName != "" {
		facts = append(facts, sdk.Fact{Label: "Comments As", Value: in.UserName})
	}
	return sdk.Summary{Title: "Linear", Icon: logoURL, Docs: "linear", Order: 2, Connected: true, Detail: detail, Facts: facts, Since: in.InstalledAt, By: in.InstalledBy}
}
