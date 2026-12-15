package slack

// Bots give agents Slack identities of their own. Each bot is its own Slack app, made from a manifest
// with the configuration token the org hands the server in `slack setup`, so people can
// @mention it, DM it, and invite it to channels. Every bot's events come to one route, keyed by its
// app ID.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// appKey is what each bot's app ID is claimed under, so its events find their org.
const appKey = Name + "-app"

// BotConfig is the configuration token the server makes and deletes bots' apps with, sealed. Slack
// expires it after 12 hours; the server rotates it with its refresh token before then.
type BotConfig struct {
	TokenSealed   string    `json:"token_sealed"`
	RefreshSealed string    `json:"refresh_sealed"`
	Expires       time.Time `json:"expires"`
	TeamID        string    `json:"team_id"`
	UserID        string    `json:"user_id"`
	By            string    `json:"by"`
}

// Bot is an agent's own Slack app. Secrets are sealed; TokenSealed is set once it is installed.
type Bot struct {
	NameWarning         string    `json:"name_warning,omitempty"`
	SyncedName          string    `json:"synced_name,omitempty"`
	SyncedIcon          string    `json:"synced_icon,omitempty"`
	SyncUntil           time.Time `json:"sync_until,omitzero"`
	AppID               string    `json:"app_id"`
	Name                string    `json:"name"`
	Agent               string    `json:"agent,omitempty"` // machine/session it speaks for
	ClientID            string    `json:"client_id"`
	ClientSecretSealed  string    `json:"client_secret_sealed"`
	SigningSecretSealed string    `json:"signing_secret_sealed"`
	TokenSealed         string    `json:"token_sealed,omitempty"`
	BotUserID           string    `json:"bot_user_id,omitempty"`
	TeamID              string    `json:"team_id,omitempty"`
	// Scopes are the scopes its install granted. A bot installed before they were kept has none here, and is
	// approved again for the ones bots were given later (see outdated).
	Scopes []string `json:"scopes,omitempty"`
	// Asks are the scopes its app's manifest lists, as Context Drop last wrote it. Slack grants only those, so a
	// bot whose manifest predates a scope bots ask for now is given it before it is approved again.
	Asks     []string `json:"asks,omitempty"`
	Archived bool     `json:"archived,omitempty"`
	// Brought is set for an app the org already had: deleting the bot disconnects it, and deletes the
	// app only when asked to.
	Brought   bool      `json:"brought,omitempty"`
	CreatedBy string    `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
	// EndedSaid are the conversations told that the bot's agent ended before it saw what was said there:
	// each hears it once. Giving the bot an agent clears them.
	EndedSaid []string `json:"ended_said,omitempty"`
}

// BotView is a bot as `slack bots list` shows it.
type BotView struct {
	IdentityWarning string `json:"identity_warning,omitempty"`
	AppID           string `json:"app_id"`
	Name            string `json:"name"`
	Agent           string `json:"agent,omitempty"`
	Installed       bool   `json:"installed"`
	Archived        bool   `json:"archived,omitempty"`
	BotUserID       string `json:"bot_user_id,omitempty"`
	InstallURL      string `json:"install_url,omitempty"`
	// Outdated is set for an installed bot that lacks scopes bots now ask for: InstallURL approves it again.
	Outdated bool `json:"outdated,omitempty"`
	// Managed is what came of a managed (zero-click) install, when the server tried one.
	Managed     string `json:"managed,omitempty"`
	SettingsURL string `json:"settings_url"`
}

// BotsRequest is one `slack bots` operation.
type BotsRequest struct {
	Op      string `json:"op"` // create, list, install, rename, restart, archive, delete
	Name    string `json:"name,omitempty"`
	NewName string `json:"new_name,omitempty"`
	// Agent is machine/session, or a session on the calling machine.
	Agent string `json:"agent,omitempty"`
	// Persistent agent names a persistent agent instead: its ID never changes, so the bot never needs restarting.
	Persistent string `json:"persistent,omitempty"`
	// App, with its credentials, is an app the org already has, for create to use instead of making one.
	App           string `json:"app_id,omitempty"`
	ClientID      string `json:"client_id,omitempty"`
	ClientSecret  string `json:"client_secret,omitempty"`
	SigningSecret string `json:"signing_secret,omitempty"`
	// DeleteApp has delete remove a brought app from Slack too.
	DeleteApp bool `json:"delete_app,omitempty"`
}

// BotsResult is what an operation returns.
type BotsResult struct {
	Bots    []BotView `json:"bots,omitempty"`
	Enabled bool      `json:"enabled"`
	Team    string    `json:"team,omitempty"`
}

// botScopes are what a bot asks for: enough to be mentioned, DMed, read its threads, and post, and to open the
// images people send its persistent agent (files:read).
var botScopes = []string{
	"app_mentions:read",
	"channels:history", "channels:read", "channels:join",
	"groups:history", "groups:read",
	"im:history", "im:read", "im:write",
	"chat:write", "chat:write.public",
	"users:read", "users:read.email",
	"reactions:write",
	"files:read",
}

// BotManifest is a bot's app manifest. Slack sends its events to events; with events empty it gets
// none yet, so its signing secret can be saved before Slack checks the URL.
func BotManifest(name, base, events string) map[string]any {
	base = strings.TrimRight(base, "/")
	settings := map[string]any{"org_deploy_enabled": false, "socket_mode_enabled": false, "token_rotation_enabled": false}
	if events != "" {
		settings["event_subscriptions"] = map[string]any{
			"request_url": events,
			"bot_events":  []string{"app_mention", "message.im", "message.channels", "message.groups", "app_uninstalled"},
		}
	}
	return map[string]any{
		"display_information": map[string]any{"name": name, "description": "A coding agent on Context Drop. Mention it or DM it."},
		"features": map[string]any{
			"app_home": map[string]any{"home_tab_enabled": false, "messages_tab_enabled": true, "messages_tab_read_only_enabled": false},
			"bot_user": map[string]any{"display_name": name, "always_online": true},
		},
		"oauth_config": map[string]any{"redirect_urls": []string{base + "/v1/slack/oauth"}, "scopes": map[string]any{"bot": botScopes}},
		"settings":     settings,
	}
}

func botAuthorizeURL(clientID, redirect, state string) string {
	q := url.Values{"client_id": {clientID}, "scope": {strings.Join(botScopes, ",")}, "redirect_uri": {redirect}, "state": {state}}
	return "https://slack.com/oauth/v2/authorize?" + q.Encode()
}

// ── the configuration token ────────────────────────────────────────────────

var rotateMu sync.Mutex

// rotate trades a refresh token for a fresh configuration token pair.
func (e *Ext) rotate(ctx context.Context, refresh string) (token, next string, cfg BotConfig, err error) {
	// Slack reads this method's argument from a form, and it takes no token: the refresh token is the credential.
	raw, err := Client{Base: e.API}.Form(ctx, "tooling.tokens.rotate", url.Values{"refresh_token": {refresh}})
	if err != nil {
		return "", "", cfg, err
	}
	var out struct {
		Token        string `json:"token"`
		RefreshToken string `json:"refresh_token"`
		TeamID       string `json:"team_id"`
		UserID       string `json:"user_id"`
		Exp          int64  `json:"exp"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", "", cfg, err
	}
	if out.Token == "" || out.RefreshToken == "" {
		return "", "", cfg, errors.New("slack tooling.tokens.rotate returned no token")
	}
	exp := time.Unix(out.Exp, 0).UTC()
	if out.Exp == 0 {
		exp = time.Now().Add(12 * time.Hour).UTC()
	}
	if cfg.TokenSealed, err = e.seal(out.Token); err != nil {
		return "", "", cfg, err
	}
	if cfg.RefreshSealed, err = e.seal(out.RefreshToken); err != nil {
		return "", "", cfg, err
	}
	cfg.Expires, cfg.TeamID, cfg.UserID = exp, out.TeamID, out.UserID
	return out.Token, out.RefreshToken, cfg, nil
}

// TokenLost is the code of the error that says Slack no longer takes the org's configuration token, and
// the server has forgotten it: `slack setup` gives it another.
const TokenLost = "slack_token"

// refused reports an answer from Slack that says a configuration token is no use any more: revoked, run
// out, or not one. Slack revokes a token that is renewed, and the ones a person revokes on its page.
func refused(err error) bool {
	var se *Error
	return errors.As(err, &se) && slices.Contains([]string{"token_revoked", "token_expired", "invalid_auth", "not_authed", "invalid_refresh_token"}, se.Code)
}

// configToken is the org's configuration token, renewed first when it has under an hour left.
func (e *Ext) configToken(ctx context.Context, org string) (string, error) {
	return e.token(ctx, org, false)
}

// token is the org's configuration token, renewed with its refresh token first when it has under an hour
// left, or when renew says Slack refused it. One Slack will not renew is forgotten, so the org is asked
// for another rather than told it has one.
func (e *Ext) token(ctx context.Context, org string, renew bool) (string, error) {
	rotateMu.Lock()
	defer rotateMu.Unlock()
	st, err := e.get(org)
	if err != nil {
		return "", err
	}
	c := st.BotConfig
	if c == nil {
		return "", errors.New("agents get their own Slack bots only with the org's own Slack app: run `cdrop slack setup`, which makes it and shows where to get the token Slack asks for")
	}
	if !renew && time.Until(c.Expires) > time.Hour {
		return e.unseal(c.TokenSealed)
	}
	refresh, err := e.unseal(c.RefreshSealed)
	if err != nil {
		return "", err
	}
	tok, _, fresh, err := e.rotate(ctx, refresh)
	if refused(err) {
		return e.lost(org, *c, err)
	}
	if err != nil {
		return "", fmt.Errorf("could not renew the Slack configuration token (%v)", err)
	}
	fresh.By = c.By
	return tok, e.keep(org, fresh)
}

// lost forgets a configuration token Slack will not renew, and says how the org gets another. Another
// server may have renewed it in the meantime, which spends the refresh token this one tried: then the
// token it kept is the org's.
func (e *Ext) lost(org string, c BotConfig, cause error) (string, error) {
	var now *BotConfig
	err := e.update(org, func(st *state) error {
		if st.BotConfig == nil || st.BotConfig.RefreshSealed != c.RefreshSealed {
			now = st.BotConfig
			return errNoChange
		}
		st.BotConfig = nil
		return nil
	})
	if err != nil && !errors.Is(err, errNoChange) {
		return "", err
	}
	if now != nil {
		return e.unseal(now.TokenSealed)
	}
	e.log().Warn("slack configuration token lost", "org", org, "err", cause)
	var se *Error
	code := ""
	if errors.As(cause, &se) {
		code = " (" + se.Code + ")"
	}
	return "", pool.Errorf(TokenLost, "Slack no longer takes the configuration token the server held for this org%s. The org's Slack app and its bots are as they were, "+
		"but the server makes and changes them with that token: run `cdrop slack setup` to give it a new one, which keeps the app the org has", code)
}

// keep saves the configuration token pair Slack just gave. Slack retired the pair before it as it answered, so a
// save that fails is tried again for a few seconds: giving up leaves the org with a refresh token that no longer works.
func (e *Ext) keep(org string, cfg BotConfig) error {
	for wait := 100 * time.Millisecond; ; wait *= 3 {
		err := e.update(org, func(st *state) error { st.BotConfig = &cfg; return nil })
		if err == nil {
			return nil
		}
		if wait > 3*time.Second {
			return fmt.Errorf("the server could not save the new configuration token Slack gave it (%v); run `cdrop slack setup` with a new one", err)
		}
		time.Sleep(wait)
	}
}

// ── the API ─────────────────────────────────────────────────────────────────

func (e *Ext) handleBots(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	var in BotsRequest
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	ctx := r.Context()
	fail := func(err error) {
		var pe *pool.Error
		if errors.As(err, &pe) {
			extensionapi.Fail(w, pe)
			return
		}
		var se *Error
		if errors.As(err, &se) {
			extensionapi.WriteError(w, http.StatusBadGateway, "slack", err.Error())
			return
		}
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
	}
	renewing := func(do func() error) error { return e.renewing(ctx, c.Org, do) }
	var err error
	var views []BotView
	switch in.Op {
	case "create":
		var v BotView
		err = renewing(func() (err error) { v, err = e.createBot(ctx, c, in); return err })
		views = []BotView{v}
	case "install":
		var v BotView
		v, err = e.botView(c.Org, in.Name)
		views = []BotView{v}
	case "rename":
		err = renewing(func() error { return e.renameBot(ctx, c.Org, in.Name, in.NewName) })
	case "restart":
		err = e.restartBot(ctx, c, in)
	case "archive":
		err = e.archiveBot(c.Org, in.Name)
	case "delete":
		err = renewing(func() error { return e.deleteBot(ctx, c.Org, in.Name, in.DeleteApp) })
	case "list":
	default:
		err = fmt.Errorf("unknown op %q", in.Op)
	}
	if err != nil {
		fail(err)
		return
	}
	st, gerr := e.get(c.Org)
	if gerr != nil {
		fail(gerr)
		return
	}
	out := BotsResult{Enabled: st.BotConfig != nil, Bots: views}
	if st.BotConfig != nil {
		out.Team = st.BotConfig.TeamID
	}
	if in.Op == "list" {
		for _, b := range st.Bots {
			out.Bots = append(out.Bots, e.view(c.Org, b, false))
		}
	}
	extensionapi.WriteJSON(w, http.StatusOK, out)
}

// renewing makes a change to one of the org's apps at Slack, which takes the org's configuration token.
// One Slack refuses is renewed and the change made again; one it will not renew is forgotten, and the
// error says how to give another.
func (e *Ext) renewing(ctx context.Context, org string, do func() error) error {
	err := do()
	if !refused(err) {
		return err
	}
	if _, rerr := e.token(ctx, org, true); rerr != nil {
		return rerr
	}
	return do()
}

// Apps implements extensionapi.Source: an agent's apps on Slack are its bots, which the org makes once it
// has an app of its own.
func (e *Ext) Apps(ctx context.Context, org, agent string) extensionapi.AgentSource {
	out := extensionapi.AgentSource{Title: "Slack", Setup: "cdrop slack setup"}
	st, err := e.get(org)
	if err != nil {
		return out
	}
	if out.Ready = st.BotConfig != nil; out.Ready {
		out.Setup = ""
	}
	in, _, werr := e.workspace(org)
	out.Connected = werr == nil
	ownBot := false
	for _, b := range st.Bots {
		if b.Agent == agent && !b.Archived {
			app := appOf(e.view(org, b, false))
			if !pool.IsPersistentID(b.Agent) {
				app.Icon = e.botIcon(ctx, org, b)
			}
			out.Apps = append(out.Apps, app)
			ownBot = ownBot || app.Installed
		}
	}
	out.Overhears, out.OverhearSetup, out.OverhearOff = e.overhearing(in, out.Connected, ownBot)
	return out
}

// overhearing says whether a persistent agent hears what nobody addressed to anyone in its channels, as
// overhear decides it: with a model to tell what is an agent's business, and, for one with no installed
// bot of its own (ownBot), through the org's app in auto mode. One with a bot hears wherever the bot was
// invited, whatever the org's app and mode. When it doesn't hear, it gives the command that turns it on,
// where one does, and why it is off in a few words.
func (e *Ext) overhearing(in Workspace, connected, ownBot bool) (on bool, setup, off string) {
	switch {
	case ownBot:
	case !connected:
		return false, "", "Slack Not Connected"
	case modeOf(in) != ModeAuto:
		return false, "cdrop slack mode auto", "Auto Mode Off"
	}
	if e.Relevant == nil {
		return false, "", "Relevance Model Unavailable"
	}
	return true, "", ""
}

func appOf(v BotView) extensionapi.App {
	return extensionapi.App{IdentityWarning: v.IdentityWarning, Name: v.Name, Installed: v.Installed, Outdated: v.Outdated, InstallURL: v.InstallURL, SettingsURL: v.SettingsURL, ID: v.AppID}
}

// AddApp implements extensionapi.Source: it makes the agent a bot, as `slack bots create` does.
func (e *Ext) AddApp(ctx context.Context, org, by, agent, name string) (extensionapi.App, error) {
	var v BotView
	err := e.renewing(ctx, org, func() (err error) {
		v, err = e.createBot(ctx, extensionapi.NewCaller(org, by, "", nil), BotsRequest{Agent: agent})
		return err
	})
	return appOf(v), err
}

// RemoveApp implements extensionapi.Source: it deletes the agent's bot called name, as `slack bots delete`
// does. Only the agent's own bots are looked through, by their names, so a bot that is another agent's is
// not this agent's to delete.
func (e *Ext) RemoveApp(ctx context.Context, org, agent, name string) error {
	st, err := e.get(org)
	if err != nil {
		return err
	}
	b, err := e.findBot(org, st.Bots, name)
	if err != nil {
		return err
	}
	if b.Agent != agent {
		return pool.Errorf("not_found", "this agent has no bot named %q", name)
	}
	return e.renewing(ctx, org, func() error { return e.dropBot(ctx, org, *b, false) })
}

// RemoveApps implements extensionapi.Source: it deletes every bot the agent has.
func (e *Ext) RemoveApps(ctx context.Context, org, agent string) error {
	st, err := e.get(org)
	if err != nil {
		return err
	}
	var errs []error
	for _, b := range st.Bots {
		if b.Agent == agent {
			errs = append(errs, e.renewing(ctx, org, func() error { return e.dropBot(ctx, org, b, false) }))
		}
	}
	return errors.Join(errs...)
}

// Places implements extensionapi.Source: the places an agent is given on Slack are channels, named as
// "#deploys" or by ID.
func (e *Ext) Places(ctx context.Context, org string, names []string) ([]string, error) {
	cl, _, perr := e.client(org)
	if perr != nil {
		return nil, perr
	}
	ids := make([]string, 0, len(names))
	for _, name := range names {
		id, err := e.findChannel(ctx, cl, org, name)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// keepConfig trades a configuration token's refresh token for a fresh pair, which proves it works and
// starts a new 12 hours, and keeps it for the org. It returns the fresh token.
func (e *Ext) keepConfig(ctx context.Context, org, by, refresh string) (string, error) {
	rotateMu.Lock()
	defer rotateMu.Unlock()
	tok, _, cfg, err := e.rotate(ctx, refresh)
	if err != nil {
		return "", err
	}
	if inst, _, werr := e.workspace(org); werr == nil && cfg.TeamID != "" && inst.TeamID != cfg.TeamID {
		return "", fmt.Errorf("that token is for workspace %s, but the org is connected to %s (%s)", cfg.TeamID, inst.TeamName, inst.TeamID)
	}
	cfg.By = by
	return tok, e.keep(org, cfg)
}

// agentID turns a request's agent into an org agent's full ID: machine/session, a session on the caller's machine,
// or a persistent agent, by its name, as the one that has the name now.
func (e *Ext) agentID(ctx context.Context, c extensionapi.Caller, a, persistentName string) (string, error) {
	if persistentName = strings.TrimSpace(persistentName); persistentName != "" {
		a = pool.AgentPrefix + persistentName
	}
	a = strings.TrimSpace(a)
	if a == "" {
		return "", nil
	}
	if !strings.Contains(a, "/") && !pool.IsAgentAddress(a) {
		a = c.Machine + "/" + a
	}
	id, perr := e.shost.Address(ctx, c.Org, a)
	if perr != nil {
		return "", perr
	}
	if _, _, ok := pool.SplitID(id); !ok && persistentName != "" {
		return "", fmt.Errorf("the org has no persistent agent named %s", persistentName)
	} else if !ok {
		return "", fmt.Errorf("%q is not an agent like laptop/cc-1234abcd or agent-ops", a)
	}
	return id, nil
}

func validBotName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("name the bot")
	}
	if n := len([]rune(name)); n > MaxAppName {
		return "", fmt.Errorf("Slack app names are at most %d characters; %q has %d", MaxAppName, name, n)
	}
	return name, nil
}

func (e *Ext) createBot(ctx context.Context, c extensionapi.Caller, in BotsRequest) (BotView, error) {
	agent, err := e.agentID(ctx, c, in.Agent, in.Persistent)
	if err != nil {
		return BotView{}, err
	}
	if pool.IsPersistentID(agent) {
		if in.Name != "" {
			return BotView{}, errors.New("a persistent agent's bot uses its name; omit the bot name")
		}
		profile, err := e.identity(c.Org, agent)
		if err != nil {
			return BotView{}, err
		}
		in.Name = profile.Name
	}
	name, err := validBotName(in.Name)
	if err != nil {
		return BotView{}, err
	}
	if _, err := e.availableName(c.Org, "", name); err != nil {
		return BotView{}, err
	}
	tok, err := e.configToken(ctx, c.Org)
	if err != nil {
		return BotView{}, err
	}

	base := strings.TrimRight(e.publicURL(), "/")
	bring := strings.TrimSpace(in.App)
	var app App
	var theirs map[string]any
	if bring != "" {
		if in.ClientID == "" || in.ClientSecret == "" || in.SigningSecret == "" {
			return BotView{}, errors.New("bringing an app needs its client ID, client secret, and signing secret (its Basic Information page)")
		}
		if theirs, err = ExportApp(ctx, e.API, tok, bring); err != nil {
			return BotView{}, fmt.Errorf("could not read the app %s (%w); the configuration token must be from someone who can manage it", bring, err)
		}
		app = App{ID: bring, ClientID: strings.TrimSpace(in.ClientID), ClientSecret: strings.TrimSpace(in.ClientSecret), SigningSecret: strings.TrimSpace(in.SigningSecret)}
	} else if app, err = CreateApp(ctx, e.API, tok, BotManifest(name, base, "")); err != nil {
		return BotView{}, err
	}
	b := Bot{AppID: app.ID, Name: name, Agent: agent, ClientID: app.ClientID, Brought: bring != "", CreatedBy: c.Machine, CreatedAt: time.Now().UTC(),
		Asks: botScopes}
	if pool.IsPersistentID(agent) {
		b.SyncUntil = time.Now().UTC().Add(time.Minute)
	}
	if b.ClientSecretSealed, err = e.seal(app.ClientSecret); err == nil {
		b.SigningSecretSealed, err = e.seal(app.SigningSecret)
	}
	stored := false
	if err == nil {
		// Token rotation and app creation may have taken seconds. Resolve names
		// again under the agent rename lease, immediately before inserting.
		err = func() error {
			unlock, err := extensionapi.LockAgentNames(e.host, c.Org)
			if err != nil {
				return err
			}
			defer unlock()
			if pool.IsPersistentID(agent) {
				profile, err := e.identity(c.Org, agent)
				if err != nil {
					return err
				}
				if profile.Name != name {
					return errors.New("the agent was renamed; try again")
				}
			}
			names, err := e.availableName(c.Org, "", name)
			if err != nil {
				return err
			}
			return e.updateBotKey(c.Org, app.ID, false, func(st *state) error {
				if (st.App != nil && st.App.AppID == app.ID) || slices.ContainsFunc(st.Bots, func(cur Bot) bool { return cur.AppID == app.ID }) {
					return errors.New("this Slack app is already connected")
				}
				if err := names.check(st.Bots, "", name); err != nil {
					return err
				}
				st.Bots = append(st.Bots, b)
				return nil
			})
		}()
		stored = err == nil
	}
	if err == nil {
		events := base + "/v1/slack/bots/events/" + url.PathEscape(app.ID)
		manifest := BotManifest(name, base, events)
		if theirs != nil {
			manifest = Adopt(theirs, manifest)
			if pool.IsPersistentID(agent) {
				manifest = Rename(manifest, name)
			}
		}
		err = UpdateApp(ctx, e.API, tok, app.ID, manifest)
	}
	if err != nil {
		// A bot whose events never arrive is no use: take it back out of Slack (unless it was brought) and the org.
		if bring == "" {
			_, _ = Client{Token: tok, Base: e.API}.Call(context.WithoutCancel(ctx), "apps.manifest.delete", map[string]any{"app_id": app.ID})
		}
		if stored {
			_ = e.forgetBot(c.Org, app.ID)
		}
		return BotView{}, err
	}
	e.log().Info("slack bot created", "org", c.Org, "app", app.ID, "agent", agent)
	if pool.IsPersistentID(agent) {
		// Only checkpoint a successful manifest update. A crash before this
		// point leaves an expired lease and an unsynced name for reconciliation.
		_ = e.withBot(c.Org, b.AppID, func(cur *Bot) error {
			if cur.Agent == agent && cur.SyncUntil.Equal(b.SyncUntil) {
				cur.SyncUntil = time.Time{}
				cur.SyncedName = name
			}
			return nil
		})
		_ = e.SyncIdentity(ctx, c.Org, agent)
		if fresh, err := e.botNamed(c.Org, b.AppID); err == nil {
			b = fresh
		}
	}
	v := e.view(c.Org, b, true)
	if e.ManagedInstall {
		if merr := e.managedInstall(ctx, c.Org, tok, app.ID); merr != nil {
			v.Managed = "not available: " + merr.Error()
		} else {
			v.Managed, v.Installed, v.InstallURL = "installed", true, ""
		}
	}
	return v, nil
}

// managedInstall installs a bot with no OAuth click. Only manager apps that Slack's partner program
// enrolled may (managed_apps:install); everyone else falls back to the install link.
func (e *Ext) managedInstall(ctx context.Context, org, tok, appID string) error {
	raw, err := Client{Token: tok, Base: e.API}.Call(ctx, "apps.managedInstall", map[string]any{"app_id": appID})
	if err != nil {
		return err
	}
	var out struct {
		Team struct {
			ID string `json:"id"`
		} `json:"team"`
		BotUserID string `json:"bot_user_id"`
		Tokens    struct {
			Bot string `json:"bot_access_token"`
		} `json:"api_access_tokens"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Tokens.Bot == "" {
		return errors.New("apps.managedInstall returned no bot token")
	}
	// A managed install grants the scopes of the manifest the bot was just made with.
	return e.saveBotInstall(org, appID, Install{Token: out.Tokens.Bot, TeamID: out.Team.ID, BotUserID: out.BotUserID, Scopes: botScopes})
}

func (e *Ext) view(org string, b Bot, link bool) BotView {
	v := BotView{AppID: b.AppID, Name: b.Name, Agent: b.Agent, Installed: b.TokenSealed != "", Archived: b.Archived, BotUserID: b.BotUserID,
		SettingsURL: SettingsURL(b.AppID)}
	if pool.IsPersistentID(b.Agent) {
		v.SettingsURL = ""
		p, err := e.identity(org, b.Agent)
		if err == nil {
			v.Name = p.Name
		}
		if err != nil || b.SyncedName != p.Name || b.SyncedIcon != iconKey(p) {
			v.IdentityWarning = b.NameWarning + syncPending
		}
		if err == nil {
			if _, invalid := validBotName(p.Name); invalid != nil {
				v.IdentityWarning = invalid.Error() + ". Rename this agent to sync its Slack profile."
			}
		}
	}
	v.Outdated = v.Installed && b.outdated()
	if link || !v.Installed || v.Outdated {
		if state, err := e.state("bot", org, b.AppID, time.Now().Add(30*time.Minute)); err == nil {
			v.InstallURL = strings.TrimRight(e.publicURL(), "/") + "/v1/slack/bots/approve?" + url.Values{"state": {state}}.Encode()
		}
	}
	return v
}

// handleBotApprove is a bot's install link. It gives the bot's app the manifest bots have now, then sends the
// person on to approve it in Slack, which grants only the scopes an app's manifest lists: a bot made before bots
// asked for files:read gets it that way. The link's state is what Slack hands back to finish the install.
func (e *Ext) handleBotApprove(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	kind, org, appID, ok := e.checkState(state)
	if !ok || kind != "bot" {
		extensionapi.Page(w, http.StatusBadRequest, "Link expired", "<p>Run the command again for a fresh link.</p>")
		return
	}
	b, err := e.botNamed(org, appID)
	if err != nil || b.AppID != appID {
		extensionapi.Page(w, http.StatusNotFound, "No such bot", "<p>The bot is gone.</p>")
		return
	}
	if lacks(b.Asks) {
		if err := e.renewing(r.Context(), org, func() error { return e.writeManifest(r.Context(), org, b, b.Name) }); err != nil {
			// Slack's page then asks for what the manifest has: the bot stays outdated, and the link is offered again.
			e.log().Warn("slack bot manifest not updated before approving", "org", org, "app", appID, "err", err)
		}
	}
	http.Redirect(w, r, botAuthorizeURL(b.ClientID, e.redirect(), state), http.StatusFound)
}

// addedBotScopes are the scopes bots ask for that bots made earlier were not given: files:read, to open the images
// people send a persistent agent.
var addedBotScopes = []string{"files:read"}

// lacks says the scopes s leave out one bots were later given (addedBotScopes).
func lacks(s []string) bool {
	return slices.ContainsFunc(addedBotScopes, func(a string) bool { return !slices.Contains(s, a) })
}

// outdated says an installed bot lacks a scope bots were later given (addedBotScopes): it keeps working, and is
// approved again in Slack to get it. A bot installed before granted scopes were kept has none on record.
func (b Bot) outdated() bool {
	return lacks(b.Scopes)
}

func (e *Ext) botNamed(org, name string) (Bot, error) {
	st, err := e.get(org)
	if err != nil {
		return Bot{}, err
	}
	b, err := e.findBot(org, st.Bots, name)
	if err != nil {
		return Bot{}, err
	}
	return *b, nil
}

// App IDs take precedence. Several legacy bots can share an agent's name.
func (e *Ext) findBot(org string, bots []Bot, name string) (*Bot, error) {
	for i := range bots {
		if bots[i].AppID == name {
			return &bots[i], nil
		}
	}
	e.resolveNames(org, bots)
	var match *Bot
	ambiguous := false
	for i := range bots {
		b := &bots[i]
		if strings.EqualFold(b.Name, name) {
			ambiguous = match != nil
			match = b
		}
	}
	if ambiguous {
		return nil, errors.New("multiple bots have that name; use the app ID from `cdrop slack bots list`")
	}
	if match == nil {
		return nil, pool.Errorf("not_found", "the org has no bot named %q; `cdrop slack bots list` shows them", name)
	}
	return match, nil
}

// Resolve outside a write transaction. Match just the name shown in list,
// including while migrating an older bot or waiting for a sync lease.
func (e *Ext) resolveNames(org string, bots []Bot) {
	for i, b := range bots {
		if pool.IsPersistentID(b.Agent) {
			if p, err := e.identity(org, b.Agent); err == nil {
				bots[i].Name = p.Name
			}
		}
	}
}

func (e *Ext) archiveBot(org, name string) error {
	b, err := e.botNamed(org, name)
	if err != nil {
		return err
	}
	return e.withBot(org, b.AppID, func(cur *Bot) error { cur.Archived = true; return nil })
}

// Internal operations always use the exact app ID, never a display name.
func (e *Ext) withBot(org, id string, fn func(*Bot) error) error {
	return e.update(org, func(st *state) error {
		for i := range st.Bots {
			if st.Bots[i].AppID == id {
				return fn(&st.Bots[i])
			}
		}
		return pool.Errorf("not_found", "the org has no bot with app ID %q", id)
	})
}

// Carry the same resolved names into the transaction without nesting store
// reads. A new, renamed or rebound bot won't match its earlier snapshot.
type botNameKey struct{ app, agent, stored string }
type botNames map[botNameKey]string

func (names botNames) check(bots []Bot, except, name string) error {
	for _, b := range bots {
		current := b.Name
		if preferred, ok := names[botNameKey{b.AppID, b.Agent, b.Name}]; ok {
			current = preferred
		}
		if b.AppID != except && strings.EqualFold(current, name) {
			return fmt.Errorf("the org already has a bot named %q", name)
		}
	}
	return nil
}

func (e *Ext) availableName(org, except, name string) (botNames, error) {
	st, err := e.get(org)
	if err != nil {
		return nil, err
	}
	names := botNames{}
	for _, b := range st.Bots {
		if pool.IsPersistentID(b.Agent) {
			if p, err := e.identity(org, b.Agent); err == nil {
				names[botNameKey{b.AppID, b.Agent, b.Name}] = p.Name
			}
		}
	}
	return names, names.check(st.Bots, except, name)
}

func (e *Ext) renameBot(ctx context.Context, org, name, to string) error {
	to, err := validBotName(to)
	if err != nil {
		return err
	}
	b, err := e.botNamed(org, name)
	if err != nil {
		return err
	}
	if pool.IsPersistentID(b.Agent) {
		return errors.New("rename the persistent agent instead of its Slack bot")
	}
	unlock, err := extensionapi.LockAgentNames(e.host, org)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := e.availableName(org, b.AppID, to); err != nil {
		return err
	}
	return e.writeManifest(ctx, org, b, to)
}

// writeManifest gives a bot's app the manifest bots have now, named to. An app the org brought keeps its own
// manifest, with what bots need added.
func (e *Ext) writeManifest(ctx context.Context, org string, b Bot, to string) error {
	release, err := e.lockProfile(org, b)
	if err != nil {
		return err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	if pool.IsPersistentID(b.Agent) {
		p, err := e.identity(org, b.Agent)
		if err != nil {
			return err
		}
		to = p.Name
	}
	tok, err := e.configToken(ctx, org)
	if err != nil {
		return err
	}
	base := strings.TrimRight(e.publicURL(), "/")
	manifest := BotManifest(to, base, base+"/v1/slack/bots/events/"+url.PathEscape(b.AppID))
	if b.Brought {
		theirs, err := ExportApp(ctx, e.API, tok, b.AppID)
		if err != nil {
			return err
		}
		manifest = Rename(Adopt(theirs, manifest), to)
	}
	if err := UpdateApp(ctx, e.API, tok, b.AppID, manifest); err != nil {
		return err
	}
	return e.withBot(org, b.AppID, func(cur *Bot) error {
		if cur.Agent != b.Agent {
			return errors.New("bot changed")
		}
		cur.Asks = botScopes
		if !pool.IsPersistentID(cur.Agent) {
			cur.Name = to
		}
		return nil
	})
}

// botView is a bot with the link that installs it, or approves it again (see handleBotApprove).
func (e *Ext) botView(org, name string) (BotView, error) {
	b, err := e.botNamed(org, name)
	if err != nil {
		return BotView{}, err
	}
	return e.view(org, b, true), nil
}

func (e *Ext) restartBot(ctx context.Context, c extensionapi.Caller, in BotsRequest) error {
	agent, err := e.agentID(ctx, c, in.Agent, in.Persistent)
	if err != nil {
		return err
	}
	b, err := e.botNamed(c.Org, in.Name)
	if err != nil {
		return err
	}
	if agent == "" {
		agent = b.Agent
	}
	unlock, err := extensionapi.LockAgentNames(e.host, c.Org)
	if err != nil {
		return err
	}
	defer unlock()
	var linkedName string
	var names botNames
	if pool.IsPersistentID(agent) {
		p, err := e.identity(c.Org, agent)
		if err != nil {
			return err
		}
		if _, err := validBotName(p.Name); err != nil {
			return err
		}
		if agent != b.Agent {
			linkedName = p.Name
			if names, err = e.availableName(c.Org, b.AppID, linkedName); err != nil {
				return err
			}
		}
	}
	err = e.update(c.Org, func(st *state) error {
		for i := range st.Bots {
			cur := &st.Bots[i]
			if cur.AppID != b.AppID {
				continue
			}
			if cur.Agent != b.Agent || cur.SyncUntil.After(time.Now()) {
				return errors.New("the bot changed or is syncing; try again")
			}
			cur.Archived = false
			if cur.Agent != agent {
				if linkedName != "" {
					if err := names.check(st.Bots, b.AppID, linkedName); err != nil {
						return err
					}
					cur.Name = linkedName
				}
				cur.Agent, cur.EndedSaid = agent, nil
				cur.SyncedName, cur.SyncedIcon, cur.NameWarning = "", "", ""
				st.Routes = slices.DeleteFunc(st.Routes, func(r Route) bool { return r.App == b.AppID })
			}
			return nil
		}
		return errors.New("bot no longer exists")
	})
	unlock()
	if err == nil && pool.IsPersistentID(agent) {
		return e.SyncIdentity(ctx, c.Org, agent)
	}
	return err
}

// deleteBot deletes the bot's app from Slack, which takes it out of every workspace, then forgets it.
// An app the org brought is only forgotten, unless deleteApp is set.
func (e *Ext) deleteBot(ctx context.Context, org, name string, deleteApp bool) error {
	b, err := e.botNamed(org, name)
	if err != nil {
		return err
	}
	return e.dropBot(ctx, org, b, deleteApp)
}

// dropBot deletes the bot b: its app from Slack, unless it is one the org brought and deleteApp is not
// set, and what the org kept of it.
func (e *Ext) dropBot(ctx context.Context, org string, b Bot, deleteApp bool) error {
	if b.Brought && !deleteApp {
		return e.forgetBot(org, b.AppID)
	}
	tok, err := e.configToken(ctx, org)
	if err != nil {
		return err
	}
	_, err = Client{Token: tok, Base: e.API}.Call(ctx, "apps.manifest.delete", map[string]any{"app_id": b.AppID})
	var se *Error
	if err != nil && !(errors.As(err, &se) && (se.Code == "app_not_found" || se.Code == "invalid_app_id")) {
		return err
	}
	e.log().Info("slack bot deleted", "org", org, "app", b.AppID)
	return e.forgetBot(org, b.AppID)
}

// Commit the event routing key with the bot. A failed insert must neither
// strand the key nor release another writer's existing claim.
func (e *Ext) updateBotKey(org, appID string, release bool, fn func(*state) error) error {
	h, ok := e.host.(extensionapi.KeyedUpdater)
	if !ok {
		return errors.New("this server cannot update bot routing keys")
	}
	var st state
	return h.UpdateKeyed(context.Background(), Name, org, appKey, appID, release, &st, func() error { return fn(&st) })
}

func (e *Ext) forgetBot(org, appID string) error {
	return e.updateBotKey(org, appID, true, func(st *state) error {
		st.Bots = slices.DeleteFunc(st.Bots, func(b Bot) bool { return b.AppID == appID })
		st.Routes = slices.DeleteFunc(st.Routes, func(r Route) bool { return r.App == appID })
		return nil
	})
}

// ── install ─────────────────────────────────────────────────────────────────

func (e *Ext) saveBotInstall(org, appID string, got Install) error {
	sealed, err := e.seal(got.Token)
	if err != nil {
		return err
	}
	return e.withBot(org, appID, func(b *Bot) error {
		b.TokenSealed, b.BotUserID, b.TeamID, b.Scopes = sealed, got.BotUserID, got.TeamID, got.Scopes
		return nil
	})
}

// finishBotInstall is the OAuth callback for a bot's install link.
func (e *Ext) finishBotInstall(w http.ResponseWriter, r *http.Request, org, appID string) {
	page := func(status int, title, body string) {
		extensionapi.Page(w, status, title, "<p>"+html.EscapeString(body)+"</p>")
	}
	b, err := e.botNamed(org, appID)
	if err != nil {
		page(http.StatusNotFound, "Not installed", err.Error())
		return
	}
	secret, err := e.unseal(b.ClientSecretSealed)
	if err != nil {
		page(http.StatusInternalServerError, "Not installed", err.Error())
		return
	}
	got, err := Exchange(r.Context(), e.API, b.ClientID, secret, r.URL.Query().Get("code"), e.redirect())
	if err == nil {
		if inst, _, werr := e.workspace(org); werr == nil && inst.TeamID != got.TeamID {
			err = fmt.Errorf("the org is connected to Slack workspace %s, not %s", inst.TeamName, got.TeamName)
		}
	}
	if err == nil {
		err = e.saveBotInstall(org, appID, got)
	}
	if err != nil {
		page(http.StatusConflict, "Not installed", err.Error())
		return
	}
	e.log().Info("slack bot installed", "org", org, "app", appID, "team", got.TeamID)
	page(http.StatusOK, "Bot installed", fmt.Sprintf("%s is in %s. Mention it, DM it, or /invite it to a channel. You can close this tab.", b.Name, got.TeamName))
}

// ── sending as a bot ────────────────────────────────────────────────────────

// botFor is the installed, active bot an agent speaks through, with its token.
func (e *Ext) botFor(org, agent string) (Bot, string, bool) {
	if agent == "" {
		return Bot{}, "", false
	}
	st, err := e.get(org)
	if err != nil {
		return Bot{}, "", false
	}
	for _, b := range st.Bots {
		if b.Agent == agent && !b.Archived && b.TokenSealed != "" {
			tok, err := e.unseal(b.TokenSealed)
			return b, tok, err == nil
		}
	}
	return Bot{}, "", false
}

// botOfMachine is the installed bot of the persistent agent that machine is, with its token.
func (e *Ext) botOfMachine(org, machine string) (Bot, string, bool) {
	if machine == "" {
		return Bot{}, "", false
	}
	st, err := e.get(org)
	if err != nil {
		return Bot{}, "", false
	}
	for _, b := range st.Bots {
		if m, _, ok := pool.SplitID(b.Agent); ok && m == machine && !b.Archived && b.TokenSealed != "" {
			tok, err := e.unseal(b.TokenSealed)
			return b, tok, err == nil
		}
	}
	return Bot{}, "", false
}

// memberOf reports whether the bot cl speaks as is a member of channel, as Slack says: someone invited
// it there. A DM or a name that is no channel's is not one.
func memberOf(ctx context.Context, cl Client, channel string) bool {
	if !strings.HasPrefix(channel, "C") && !strings.HasPrefix(channel, "G") {
		return false
	}
	raw, err := cl.Get(ctx, "conversations.info", url.Values{"channel": {channel}})
	if err != nil {
		return false
	}
	var out struct {
		Channel struct {
			IsMember bool `json:"is_member"`
		} `json:"channel"`
	}
	return json.Unmarshal(raw, &out) == nil && out.Channel.IsMember
}

// sendAsBot posts as the agent's own bot: its own name and picture, its own DMs and threads.
func (e *Ext) sendAsBot(ctx context.Context, org string, b Bot, tok, target, text, agent string) (pool.SendResult, *pool.Error) {
	cl := Client{Token: tok, Base: e.API}
	var conv conversation
	var err error
	if strings.HasPrefix(strings.TrimSpace(target), "@") {
		// The bot's DM with a person is its own, not the org app's.
		var id string
		if id, _, err = e.findUser(ctx, cl, org, strings.TrimSpace(target)); err == nil {
			var raw json.RawMessage
			if raw, err = cl.Call(ctx, "conversations.open", map[string]any{"users": id}); err == nil {
				var out struct {
					Channel struct {
						ID string `json:"id"`
					} `json:"channel"`
				}
				err = json.Unmarshal(raw, &out)
				conv = conversation{channel: out.Channel.ID, dm: true}
			}
		}
	} else {
		conv, err = e.resolve(ctx, cl, org, target)
	}
	if err != nil {
		return pool.SendResult{}, asPoolError(err)
	}
	// A persistent agent posts only where it was given or its bot was invited, through its bot as through
	// the app, and in a thread under a message it overheard where its bot was invited.
	if machine, _, ok := pool.SplitID(agent); ok {
		reach := e.reachOf(org, conv, false)
		reach.Overheard = e.overheardThread(org, b.AppID, conv.channel, conv.thread, agent)
		err := e.shost.MayReach(ctx, org, machine, reach)
		if err != nil && !conv.dm && memberOf(ctx, cl, conv.channel) {
			reach.Member = true
			err = e.shost.MayReach(ctx, org, machine, reach)
		}
		if err != nil {
			return pool.SendResult{}, pool.Errorf("forbidden", "%v", err)
		}
	}
	args := map[string]any{"channel": conv.channel, "text": text, "unfurl_links": false, "unfurl_media": false}
	if conv.thread != "" {
		args["thread_ts"] = conv.thread
	}
	raw, err := cl.Call(ctx, "chat.postMessage", args)
	var se *Error
	if errors.As(err, &se) && se.Code == "not_in_channel" && strings.HasPrefix(conv.channel, "C") {
		if _, jerr := cl.Call(ctx, "conversations.join", map[string]any{"channel": conv.channel}); jerr == nil {
			raw, err = cl.Call(ctx, "chat.postMessage", args)
		}
	}
	if err != nil {
		return pool.SendResult{}, asPoolError(err)
	}
	var posted struct {
		Channel string `json:"channel"`
		TS      string `json:"ts"`
	}
	if err := json.Unmarshal(raw, &posted); err != nil {
		return pool.SendResult{}, pool.Errorf("internal", "%v", err)
	}
	root := conv.thread
	if root == "" {
		root = posted.TS
	}
	if err := e.botRoute(org, b.AppID, posted.Channel, root, agent); err != nil {
		e.log().Warn("slack bot route", "err", err)
	}
	e.echo(ctx, org, posted.Channel, conv.thread, posted.TS, agent, text, "")
	return pool.SendResult{ID: ref(posted.Channel, root), Delivered: true, Via: Name, TS: posted.TS}, nil
}

// botRoute remembers a thread a bot is in, so replies there reach its agent.
func (e *Ext) botRoute(org, app, channel, ts, agent string) error {
	now := time.Now().UTC()
	return e.update(org, func(st *state) error {
		for i, r := range st.Routes {
			if r.App == app && r.Channel == channel && r.TS == ts {
				st.Routes[i].Agents, st.Routes[i].At = []string{agent}, now
				return nil
			}
		}
		st.Routes = append(st.Routes, Route{Org: org, App: app, Channel: channel, TS: ts, Agents: []string{agent}, At: now})
		return nil
	})
}

// overheardRoute puts a bot in the thread under a message its agent overheard, unless it is in it already.
func (e *Ext) overheardRoute(org, app, channel, ts, agent string) error {
	now := time.Now().UTC()
	return e.update(org, func(st *state) error {
		if slices.ContainsFunc(st.Routes, func(r Route) bool { return r.App == app && r.Channel == channel && r.TS == ts }) {
			return nil
		}
		st.Routes = append(st.Routes, Route{Org: org, App: app, Channel: channel, TS: ts, Agents: []string{agent}, At: now, Overheard: true})
		return nil
	})
}

// overheardThread says a bot is in a thread for its agent because the agent overheard the message at its top.
func (e *Ext) overheardThread(org, app, channel, ts, agent string) bool {
	if ts == "" {
		return false
	}
	st, err := e.get(org)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(st.Routes, func(r Route) bool {
		return r.App == app && r.Channel == channel && r.TS == ts && r.Overheard && slices.Contains(r.Agents, agent) && time.Since(r.At) < routeTTL
	})
}

func (e *Ext) botRouted(org, app, channel, ts string) bool {
	st, err := e.get(org)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(st.Routes, func(r Route) bool {
		return r.App == app && r.Channel == channel && r.TS == ts && time.Since(r.At) < routeTTL
	})
}

// ── events: one route for every bot, keyed by its app ID ───────────────────

func (e *Ext) handleBotEvents(w http.ResponseWriter, r *http.Request) {
	appID := r.PathValue("app")
	org, ok, err := e.host.Owner(appKey, appID)
	if err != nil || !ok {
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", "no such bot")
		return
	}
	b, err := e.botNamed(org, appID)
	if err != nil {
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", "no such bot")
		return
	}
	secret, err := e.unseal(b.SigningSecretSealed)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	env, ok := e.verified(w, r, secret)
	if !ok {
		return
	}
	if env.APIAppID != "" && env.APIAppID != appID {
		return // signed by this app, but about another: ignore
	}
	bg := context.WithoutCancel(r.Context())
	go func() {
		ctx, cancel := context.WithTimeout(bg, 2*time.Minute)
		defer cancel()
		e.deliverToBot(ctx, org, appID, env)
	}()
}

func (e *Ext) deliverToBot(ctx context.Context, org, appID string, env envelope) {
	ev := env.Event
	b, err := e.botNamed(org, appID)
	if err != nil {
		return
	}
	if ev.Type == "app_uninstalled" {
		_ = e.withBot(org, appID, func(b *Bot) error { b.TokenSealed, b.BotUserID = "", ""; return nil })
		return
	}
	if (ev.Type != "message" && ev.Type != "app_mention") || ev.BotID != "" || ev.User == "" || ev.User == b.BotUserID {
		return
	}
	if b.TokenSealed == "" {
		e.count(org, viaBot, notBotInstalled)
		return
	}
	if ev.Subtype != "" && ev.Subtype != "file_share" && ev.Subtype != "thread_broadcast" {
		e.count(org, viaBot, notSubtype)
		return
	}
	dm := ev.ChannelType == "im"
	threaded := ev.ThreadTS != "" && ev.ThreadTS != ev.TS
	mention := "<@" + b.BotUserID + ">"
	mentioned := strings.Contains(ev.Text, mention)
	overheard := false
	if ev.Type == "message" && !dm {
		// A channel message reaches the bot as a reply in a thread it is in, or one its persistent agent
		// overhears; a mention comes as app_mention.
		switch {
		case mentioned:
			return
		case !threaded:
			overheard = true
		case !e.botRouted(org, appID, ev.Channel, ev.ThreadTS):
			e.count(org, viaBot, notThreadFollowed)
			return
		}
	}
	if threaded {
		e.personSpoke(org, ev.Channel, ev.ThreadTS)
	}
	tok, err := e.unseal(b.TokenSealed)
	if err != nil {
		return
	}
	cl := Client{Token: tok, Base: e.API}
	if overheard {
		// The bot was invited to the channel, or Slack would not have told it: that is all its agent needs to
		// hear what is its business there, with no install of the org's app, auto mode, or channel given. Not
		// in a channel shared with another organization, nor from a workspace other than the bot's own.
		switch {
		case b.Archived:
			e.count(org, viaBot, notArchived)
		case b.Agent == "":
			e.count(org, viaBot, notNoAgent)
		case env.ExtShared:
			e.count(org, viaBot, notSlackConnect)
		case b.TeamID != "" && env.TeamID != b.TeamID:
			e.count(org, viaBot, notOtherWorkspace)
		default:
			e.overhear(ctx, org, cl, ev, &b)
		}
		return
	}
	root := ev.TS
	if threaded {
		root = ev.ThreadTS
	}
	notice := func(text string) {
		args := map[string]any{"channel": ev.Channel, "text": text}
		if !dm {
			args["thread_ts"] = root
		}
		_, _ = cl.Call(ctx, "chat.postMessage", args)
	}
	member, linked := e.Member(org, ev.User)
	if e.restricted(org) && !linked {
		notice("You aren't linked to this Context Drop org, so agents won't see your messages. Ask someone in the org to run `cdrop slack access allow @you`.")
		return
	}
	if !linked {
		member = Member{Org: org, UserID: ev.User, Name: e.userName(ctx, cl, org, ev.User)}
	}
	switch {
	case b.Archived:
		notice(b.Name + " is archived. `cdrop slack bots restart \"" + b.Name + "\"` brings it back.")
		return
	case b.Agent == "":
		notice(b.Name + " has no agent yet. `cdrop slack bots restart \"" + b.Name + "\" --agent <id>` gives it one.")
		return
	}
	// A DM at the top is answered at the top, as through the org's app; a reply in a thread stays in it,
	// and a channel message is answered in a thread under it.
	replyRef := ref(ev.Channel, root)
	if dm && !threaded {
		replyRef = ref(ev.Channel, "")
	}
	where := "a DM with " + b.Name
	switch {
	case dm:
	case mentioned:
		where = "<#" + ev.Channel + ">, mentioning " + b.Name
	default:
		where = "a thread you are in, in <#" + ev.Channel + ">"
	}
	shown := ev
	shown.Text = strings.TrimSpace(strings.ReplaceAll(ev.Text, mention, "@"+b.Name))
	// Every agent in a thread hears every reply there; one addressed to someone else says so. A DM is
	// said to the agent, whoever it names.
	note := ""
	if !dm {
		note = e.elsewhere(ctx, cl, org, ev.Text, b.BotUserID)
	}
	var msg string
	var files []pool.Attachment
	if e.shost.AsApp(ctx, org, b.Agent) {
		// A persistent agent answers with its own tools, not a command: it is given what they take, as
		// through the org's app, so a DM at the top comes with no thread to answer in. One said to it is
		// given its images, as the bot, from the bot's own workspace.
		if team := cmp.Or(b.TeamID, env.TeamID); dm || mentioned {
			files = give(&shown, team, appID, env.ExtShared || env.TeamID != team)
		}
		msg = frontText(member, "", note, shown)
	} else {
		text := content(shown)
		if note != "" {
			text += "\n\n" + note
		}
		msg = fmt.Sprintf("Slack message from %s (a person on the org's Slack) in %s:\n\n%s\n\n%s",
			member.Name, where, text, replyLine(replyRef, dm && !threaded, ev))
		// A persistent agent has its own instructions for how to write; any other agent is told the org's.
		msg = pool.WithStyle(msg, e.shost.Style(ctx, org))
	}
	if !dm {
		if err := e.botRoute(org, appID, ev.Channel, root, b.Agent); err != nil {
			e.log().Warn("slack bot route", "err", err)
		}
	}
	// 📨 says it was handed over; 👀 takes its place when the agent takes it in (see Receipts), which for
	// an agent in the middle of something is when it gets to it.
	_, _ = cl.Call(ctx, "reactions.add", map[string]any{"channel": ev.Channel, "timestamp": ev.TS, "name": reactDelivered})
	thread := root
	if dm {
		thread = "" // a notice in a DM is not threaded, as above
	}
	watch := extensionapi.Watch{Message: watched(ev.Channel, ev.TS, appID), Conversation: watched(ev.Channel, thread, appID)}
	// A persistent agent may answer where it was asked. That is so before the message is handed over: it can
	// be answering before the hand-over returns, and its answer must not be refused. A reply in a thread it
	// is in only because it overheard the top asks it nothing: it may answer in that thread, as it could
	// already, and is not given the channel.
	if dm || mentioned || !e.overheardThread(org, appID, ev.Channel, root, b.Agent) {
		e.shost.Reached(ctx, org, b.Agent, ev.Channel)
	}
	if perr := e.shost.DeliverWatched(e.asPerson(ctx, org, ev), org, b.Agent, msg, member.Name+" on Slack", watch, files...); perr != nil {
		_, _ = cl.Call(ctx, "reactions.remove", map[string]any{"channel": ev.Channel, "timestamp": ev.TS, "name": reactDelivered})
		if perr.Code == "not_found" {
			notice(fmt.Sprintf("%s's agent (`%s`) has ended. `cdrop slack bots restart \"%s\" --agent <id>` points it at a new one.", b.Name, b.Agent, b.Name))
			return
		}
		notice("Not delivered to `" + b.Agent + "` (" + perr.Message + ").")
	}
}
