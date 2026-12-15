package linear

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// Name is the extension's name and the capability a mod needs to use it.
const Name = "linear"

func init() {
	extensionapi.Register(Name, Build)
}

// Build constructs the in-process Linear extension from environment configuration.
func Build(_ context.Context, cfg extensionapi.BuildContext) (extensionapi.Extension, error) {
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

	host extensionapi.Host
	// ready is set once Register has loaded the extension's state.
	ready bool
}

func (e *Ext) oauth() bool { return e.ClientID != "" }

func (e *Ext) log() *slog.Logger {
	if e.host != nil {
		return e.host.Log()
	}
	return slog.Default()
}

func (e *Ext) publicURL(_ context.Context) string {
	if e.host != nil {
		return strings.TrimRight(strings.TrimSpace(e.host.PublicURL()), "/")
	}
	return ""
}

func (e *Ext) eventsURL(ctx context.Context) string {
	return e.publicURL(ctx) + "/v1/linear/events"
}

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

// errTaken means another org connected the same Linear workspace first.
var errTaken = errors.New("workspace taken")

// ErrNotInstalled means the org has not connected Linear.
var ErrNotInstalled = errors.New("this org has not connected Linear; run `cdrop linear install`")

// Name implements extensionapi.Extension.
func (e *Ext) Name() string { return Name }

// Capabilities implements extensionapi.Capable.
func (e *Ext) Capabilities() []string { return []string{Name} }

// HandleMethod implements extensionapi.MethodHandler.
func (e *Ext) HandleMethod(w http.ResponseWriter, r *http.Request, c extensionapi.Caller, method string) bool {
	switch method {
	case "read":
		e.handleRead(w, r, c)
		return true
	case "api":
		e.handleAPI(w, r, c)
		return true
	case "issues":
		tool(e, func(ctx context.Context, cl Client, f IssueFilter) (any, error) { return cl.ListIssues(ctx, f) })(w, r, c)
		return true
	case "issue":
		tool(e, func(ctx context.Context, cl Client, in IDRequest) (any, error) { return cl.Details(ctx, in.ID) })(w, r, c)
		return true
	case "create_issue", "issues_create":
		tool(e, func(ctx context.Context, cl Client, in IssueInput) (any, error) { return cl.CreateIssue(ctx, in) })(w, r, c)
		return true
	case "update_issue", "issues_update":
		tool(e, func(ctx context.Context, cl Client, in UpdateRequest) (any, error) { return cl.UpdateIssue(ctx, in) })(w, r, c)
		return true
	case "teams":
		tool(e, func(ctx context.Context, cl Client, _ struct{}) (any, error) { return cl.Teams(ctx) })(w, r, c)
		return true
	case "message_linear":
		e.handleToolMethod(w, r, c, "message_linear")
		return true
	case "read_linear":
		e.handleToolMethod(w, r, c, "read_linear")
		return true
	case "install":
		e.handleInstall(w, r, c)
		return true
	case "uninstall":
		e.handleUninstall(w, r, c)
		return true
	case "status":
		e.handleStatus(w, r, c)
		return true
	}
	return false
}

func (e *Ext) handleToolMethod(w http.ResponseWriter, r *http.Request, c extensionapi.Caller, toolName string) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "could not read request body")
		return
	}
	out, err := e.CallTool(r.Context(), c, toolName, raw)
	if err != nil {
		var perr *pool.Error
		if errors.As(err, &perr) {
			extensionapi.Fail(w, perr)
			return
		}
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	if json.Valid([]byte(out)) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(out))
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, out)
}

// Owns reports whether a target is a Linear issue.
func (e *Ext) Owns(target string) bool { return strings.HasPrefix(target, Prefix) }

// Register implements extensionapi.Extension.
func (e *Ext) Register(mux *http.ServeMux, h extensionapi.Host) error {
	e.host = h
	err := h.Each(Name, func(org string, data json.RawMessage) error {
		var st state
		if err := json.Unmarshal(data, &st); err != nil {
			return err
		}
		for _, i := range st.Installs {
			if err := h.Claim(Name, i.LinearOrg, org); err != nil {
				h.Log().Warn("linear workspace held by two orgs", "workspace", i.LinearOrg, "org", org, "err", err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	e.ready = true
	e.Public(mux)
	// A person's browser opens this, and that person can reach the server: on a tailnet, they are on it.
	mux.HandleFunc("GET /v1/linear/oauth", e.handleOAuth)
	mux.HandleFunc("POST /v1/{org}/linear/install", h.Authed(e.handleInstall))
	mux.HandleFunc("POST /v1/{org}/linear/uninstall", h.Authed(e.handleUninstall))
	mux.HandleFunc("POST /v1/{org}/linear/status", h.Authed(e.handleStatus))
	mux.HandleFunc("POST /v1/{org}/linear/read", h.Authed(e.handleRead))
	mux.HandleFunc("POST /v1/{org}/linear/api", h.Authed(e.handleAPI))
	mux.HandleFunc("POST /v1/{org}/linear/issues", h.Authed(tool(e, func(ctx context.Context, cl Client, f IssueFilter) (any, error) { return cl.ListIssues(ctx, f) })))
	mux.HandleFunc("POST /v1/{org}/linear/issue", h.Authed(tool(e, func(ctx context.Context, cl Client, in IDRequest) (any, error) { return cl.Details(ctx, in.ID) })))
	mux.HandleFunc("POST /v1/{org}/linear/issues/create", h.Authed(tool(e, func(ctx context.Context, cl Client, in IssueInput) (any, error) { return cl.CreateIssue(ctx, in) })))
	mux.HandleFunc("POST /v1/{org}/linear/issues/update", h.Authed(tool(e, func(ctx context.Context, cl Client, in UpdateRequest) (any, error) { return cl.UpdateIssue(ctx, in) })))
	mux.HandleFunc("POST /v1/{org}/linear/teams", h.Authed(tool(e, func(ctx context.Context, cl Client, _ struct{}) (any, error) { return cl.Teams(ctx) })))
	return nil
}

// Public implements extensionapi.Publisher: Linear's servers deliver comment webhooks.
func (e *Ext) Public(mux *http.ServeMux) {
	if !e.ready {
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
func (e *Ext) client(ctx context.Context, org string) (Client, *pool.Error) {
	in, ok := e.install(org)
	if !ok {
		return Client{}, pool.Errorf("not_found", "%v", ErrNotInstalled)
	}
	if in.KeySealed != "" {
		key, err := e.host.Unseal(in.KeySealed)
		if err != nil {
			return Client{}, pool.Errorf("internal", "%v", err)
		}
		return Client{Auth: key, URL: e.API}, nil
	}
	tok, err := e.token(ctx, org)
	if err != nil {
		return Client{}, pool.Errorf("forbidden", "Linear sign-in expired; run `cdrop linear install` again: %v", err)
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
	if err := e.host.Claim(Name, inst.LinearOrg, inst.Org); errors.Is(err, extensionapi.ErrTaken) {
		return errTaken
	} else if err != nil {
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

func asPoolError(err error) *pool.Error {
	var le *Error
	if errors.As(err, &le) {
		if strings.Contains(strings.ToLower(le.Message), "not found") || strings.HasPrefix(le.Message, "no issue") {
			return pool.Errorf("not_found", "%v", err)
		}
		return pool.Errorf("bad_request", "%v", err)
	}
	return pool.Errorf("internal", "%v", err)
}

// ── approvals & audit helpers ───────────────────────────────────────────────

func (e *Ext) approvedHTTP(w http.ResponseWriter, r *http.Request, c extensionapi.Caller, action, what string) bool {
	return e.host.Approved(w, r, c, action, what)
}

func (e *Ext) checkApproval(ctx context.Context, c extensionapi.Caller, action, what string) *pool.Error {
	approvalHdr := extensionapi.ApprovalHeader(ctx)
	req := httptest.NewRequest(http.MethodPost, "/v1/"+c.Org+"/linear", nil).WithContext(ctx)
	if approvalHdr != "" {
		req.Header.Set(pool.ApprovalHeader, approvalHdr)
	}
	rec := httptest.NewRecorder()
	if e.host.Approved(rec, req, c, action, what) {
		return nil
	}
	var fail struct {
		Error *pool.Error `json:"error"`
	}
	if json.Unmarshal(rec.Body.Bytes(), &fail) == nil && fail.Error != nil {
		return fail.Error
	}
	return pool.Errorf("approval_required", "owner approval required for %s", action)
}

func (e *Ext) recordConnection(_ context.Context, r *http.Request, org, by, name, workspace string, connected bool) {
	if e.host != nil {
		e.host.Connection(r, org, by, name, workspace, connected)
	}
}

// ── install ─────────────────────────────────────────────────────────────────

func (e *Ext) handleInstall(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	var in struct {
		Key string `json:"key"`
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	in.Key = strings.TrimSpace(in.Key)
	if in.Key == "" && !e.oauth() {
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "give a Linear API key (this server has no Linear app)")
		return
	}
	if !e.approvedHTTP(w, r, c, Name+".connect", in.Key) { // with this key, or with the server's app
		return
	}
	if in.Key == "" {
		state := e.state(c.Org, c.Machine, time.Now().Add(oauthStateTTL))
		extensionapi.WriteJSON(w, http.StatusOK, map[string]string{"url": AuthorizeURL(e.ClientID, e.redirect(r.Context()), state)})
		return
	}
	who, perr := e.installWithKey(r.Context(), r, c, in.Key)
	if perr != nil {
		status := extensionapi.StatusFor(perr)
		if perr.Code == "exists" {
			status = http.StatusConflict
		} else if perr.Code == "failed" {
			status = http.StatusInternalServerError
		}
		extensionapi.WriteError(w, status, perr.Code, perr.Message)
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, map[string]string{"workspace": who.OrgName, "user": who.UserName})
}

func (e *Ext) installWithKey(ctx context.Context, r *http.Request, c extensionapi.Caller, key string) (Workspace, *pool.Error) {
	cl := Client{Auth: key, URL: e.API}
	who, err := cl.Whoami(ctx)
	if err != nil {
		return Workspace{}, pool.Errorf("bad_request", "Linear refused the key: %v", err)
	}
	if owner, ok, _ := e.host.Owner(Name, who.OrgID); ok && owner != c.Org {
		return Workspace{}, pool.Errorf("exists", "Linear workspace %s is already connected to another org", who.OrgName)
	}
	old, _ := e.install(c.Org)

	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return Workspace{}, pool.Errorf("failed", "%v", err)
	}
	secret := hex.EncodeToString(buf)
	hook, err := cl.CreateWebhook(ctx, e.eventsURL(ctx), secret)
	if err != nil {
		return Workspace{}, pool.Errorf("bad_request", "Linear did not create the webhook (the key must belong to a workspace admin): %v", err)
	}
	keySealed, err := e.host.Seal(key)
	if err == nil {
		var secretSealed string
		if secretSealed, err = e.host.Seal(secret); err == nil {
			// saveInstall checks again: another org may have connected this workspace meanwhile.
			err = e.saveInstall(Install{Org: c.Org, LinearOrg: who.OrgID, Name: who.OrgName, UserID: who.UserID, UserName: who.UserName,
				KeySealed: keySealed, WebhookID: hook, SecretSealed: secretSealed, InstalledBy: c.Machine, InstalledAt: time.Now().UTC()})
		}
	}
	if err != nil {
		_ = cl.DeleteWebhook(ctx, hook)
		if isTakenError(err) {
			return Workspace{}, pool.Errorf("exists", "Linear workspace %s is already connected to another org", who.OrgName)
		}
		return Workspace{}, pool.Errorf("failed", "%v", err)
	}
	e.deleteWebhook(ctx, old)
	e.log().Info("linear connected", "org", c.Org, "workspace", who.OrgID, "by", c.Machine)
	e.recordConnection(ctx, r, c.Org, c.Machine, "Linear", who.OrgName, true)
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
		e.log().Warn("linear webhook not deleted", "org", in.Org, "err", err)
	}
}

func (e *Ext) handleUninstall(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) || !e.approvedHTTP(w, r, c, Name+".disconnect", "") {
		return
	}
	if _, err := e.Disconnect(r.Context(), c.Org); err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	e.recordConnection(r.Context(), r, c.Org, c.Machine, "Linear", "", false)
	extensionapi.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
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

// Status is what `linear status` returns.
type Status struct {
	Installed bool      `json:"installed"`
	Workspace string    `json:"workspace,omitempty"`
	User      string    `json:"user,omitempty"`
	Since     time.Time `json:"since,omitempty"`
}

func (e *Ext) handleStatus(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	in, ok := e.install(c.Org)
	extensionapi.WriteJSON(w, http.StatusOK, Status{Installed: ok, Workspace: in.Name, User: in.UserName, Since: in.InstalledAt})
}

// ── send and read ───────────────────────────────────────────────────────────

// Send comments on an issue. When an agent sends, later comments on the issue are pushed to it.
func (e *Ext) Send(ctx context.Context, c extensionapi.Caller, target, text, from, replyTo string) (pool.SendResult, *pool.Error) {
	cl, perr := e.client(ctx, c.Org)
	if perr != nil {
		return pool.SendResult{}, perr
	}
	issue, err := cl.Issue(ctx, strings.TrimPrefix(target, Prefix))
	if err != nil {
		return pool.SendResult{}, asPoolError(err)
	}
	if replyTo != "" {
		text += "\n\n_— agent `" + replyTo + "`; " + footer + "_"
	} else {
		text += "\n\n_— " + from + "_"
	}
	cm, err := cl.Comment(ctx, issue.ID, text)
	if err != nil {
		return pool.SendResult{}, asPoolError(err)
	}
	e.markSeen(c.Org, cm.ID)
	if replyTo != "" {
		if err := e.route(c.Org, issue, replyTo); err != nil {
			e.log().Warn("linear route", "err", err)
		}
	}
	return pool.SendResult{ID: Prefix + issue.Identifier, Delivered: true, Via: Name}, nil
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

// ReadRequest reads an issue's comments.
type ReadRequest struct {
	Target string `json:"target"` // "linear:ENG-123"
	Limit  int    `json:"limit,omitempty"`
}

// ReadResult is an issue and its latest comments, oldest first.
type ReadResult struct {
	Issue    Issue     `json:"issue"`
	Comments []Comment `json:"comments"`
}

func (e *Ext) doRead(ctx context.Context, org, target string, limit int) (ReadResult, *pool.Error) {
	cl, perr := e.client(ctx, org)
	if perr != nil {
		return ReadResult{}, perr
	}
	issue, err := cl.Issue(ctx, strings.TrimPrefix(target, Prefix))
	if err != nil {
		return ReadResult{}, asPoolError(err)
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	list, err := cl.Comments(ctx, issue.ID, limit)
	if err != nil {
		return ReadResult{}, asPoolError(err)
	}
	return ReadResult{Issue: issue, Comments: list}, nil
}

func (e *Ext) handleRead(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.Allowed(w, c, Name) {
		return
	}
	var in ReadRequest
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	res, perr := e.doRead(r.Context(), c.Org, in.Target, in.Limit)
	if perr != nil {
		extensionapi.Fail(w, perr)
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, res)
}

// tool is a handler that reads a request, runs fn with the org's Linear client, and returns its result.
func tool[T any](e *Ext, fn func(context.Context, Client, T) (any, error)) func(http.ResponseWriter, *http.Request, extensionapi.Caller) {
	return func(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
		if !extensionapi.Allowed(w, c, Name) {
			return
		}
		var in T
		if !extensionapi.Decode(w, r, &in) {
			return
		}
		cl, perr := e.client(r.Context(), c.Org)
		if perr != nil {
			extensionapi.Fail(w, perr)
			return
		}
		out, err := fn(r.Context(), cl, in)
		if err != nil {
			extensionapi.Fail(w, asPoolError(err))
			return
		}
		extensionapi.WriteJSON(w, http.StatusOK, out)
	}
}

// APIRequest is one GraphQL query or mutation for Linear's API.
type APIRequest struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables,omitempty"`
}

func (e *Ext) doAPI(ctx context.Context, org string, in APIRequest) (json.RawMessage, *pool.Error) {
	if strings.TrimSpace(in.Query) == "" {
		return nil, pool.Errorf("bad_request", "give a GraphQL query or mutation")
	}
	// A comment made here would miss the footer and the record send keeps, so the webhook would hand it
	// to the agents as a person's reply. Comments go through send.
	if strings.Contains(in.Query, "commentCreate") {
		return nil, pool.Errorf("bad_request", "comment with send linear:ENG-123, so the replies come back to you")
	}
	cl, perr := e.client(ctx, org)
	if perr != nil {
		return nil, perr
	}
	var data json.RawMessage
	if err := cl.Do(ctx, in.Query, in.Variables, &data); err != nil {
		return nil, asPoolError(err)
	}
	return data, nil
}

// handleAPI runs any GraphQL query or mutation on the org's Linear workspace, with the org's
// credential, and returns its data: searching, creating and changing issues, projects, cycles and the
// rest, for agents and mods.
func (e *Ext) handleAPI(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.Allowed(w, c, Name) {
		return
	}
	var in APIRequest
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	data, perr := e.doAPI(r.Context(), c.Org, in)
	if perr != nil {
		extensionapi.Fail(w, perr)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

// ── webhooks: people answering agents ───────────────────────────────────────

// markSeen records a comment as handled, by any server; it reports whether it was already.
func (e *Ext) markSeen(_ string, id string) bool {
	return !e.host.Once(Name, id)
}

type webhook struct {
	Action         string `json:"action"`
	Type           string `json:"type"`
	OrganizationID string `json:"organizationId"`
	Actor          struct {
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
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	var hook webhook
	if err := json.Unmarshal(body, &hook); err != nil {
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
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
		extensionapi.WriteError(w, http.StatusUnauthorized, "unauthorized", "bad or unknown webhook")
		return
	}
	w.WriteHeader(http.StatusOK)
	if hook.Type != "Comment" || hook.Action != "create" || hook.Data.IssueID == "" || e.markSeen(inst.Org, hook.Data.ID) {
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
	text := fmt.Sprintf("Linear comment from %s (a person on the org's Linear) on %s:\n\n%s\n\nReply to them with: cdrop reply %s%s \"...\"",
		who, rt.Identifier, hook.Data.Body, Prefix, rt.Identifier)
	styled := pool.WithStyle(text, e.host.Style(org))
	// One comment, however many agents it is handed to.
	ctx = extensionapi.WithMessage(ctx, "linear:"+hook.Data.ID)
	for _, id := range rt.Agents {
		// A persistent agent has its own instructions for how to write; any other agent is told the org's.
		said := styled
		if e.host.AsApp(org, id) {
			said = text
		}
		if perr := e.host.Deliver(ctx, org, id, said, who+" on Linear"); perr != nil {
			e.log().Info("linear delivery failed", "org", org, "agent", id, "err", perr.Message)
		}
	}
}

// Summary says whether the org is connected to Linear, for the dashboard.
func (e *Ext) Summary(_ context.Context, org string) extensionapi.Summary {
	in, ok := e.install(org)
	if !ok {
		// With the server's Linear app, an owner connects it from the dashboard; without one, the CLI
		// asks for an API key.
		return extensionapi.Summary{Title: "Linear", Icon: "linear", Docs: "linear", Order: 2, Setup: "cdrop linear install", Connect: e.oauth()}
	}
	detail := in.Name
	if in.UserName != "" {
		detail += " · as " + in.UserName
	}
	facts := []extensionapi.Fact{{Label: "Workspace", Value: in.Name}}
	if in.UserName != "" {
		facts = append(facts, extensionapi.Fact{Label: "Comments As", Value: in.UserName})
	}
	return extensionapi.Summary{Title: "Linear", Icon: "linear", Docs: "linear", Order: 2, Connected: true, Detail: detail, Facts: facts, Since: in.InstalledAt, By: in.InstalledBy}
}
