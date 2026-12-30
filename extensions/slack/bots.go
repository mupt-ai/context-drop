package slack

// Bots give agents Slack identities of their own. Each bot is its own Slack app, made from a manifest
// with the configuration token the org hands the server in `slack setup`, so people can
// @mention it, DM it, and invite it to channels. Every bot's events come to one route, keyed by its
// app ID.

import (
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

	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
)

// appKey is what each bot's app ID is claimed under, so its events find their org.
const appKey = Name + "-app"

// Bot is an agent's own Slack app. Secrets are sealed; TokenSealed is set once it is installed.
type Bot struct {
	AppID               string `json:"app_id"`
	Name                string `json:"name"`
	Agent               string `json:"agent,omitempty"` // machine/session it speaks for
	ClientID            string `json:"client_id"`
	ClientSecretSealed  string `json:"client_secret_sealed"`
	SigningSecretSealed string `json:"signing_secret_sealed"`
	TokenSealed         string `json:"token_sealed,omitempty"`
	BotUserID           string `json:"bot_user_id,omitempty"`
	TeamID              string `json:"team_id,omitempty"`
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
	AppID      string `json:"app_id"`
	Name       string `json:"name"`
	Agent      string `json:"agent,omitempty"`
	Installed  bool   `json:"installed"`
	Archived   bool   `json:"archived,omitempty"`
	BotUserID  string `json:"bot_user_id,omitempty"`
	InstallURL string `json:"install_url,omitempty"`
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
	// Agent is machine/session, a session on the calling machine, or a hire by its machine (agent-NAME): a
	// hire's ID never changes, so its bot never needs restarting.
	Agent string `json:"agent,omitempty"`
	BroughtApp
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
// images people send its hire (files:read).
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

// ── the API ─────────────────────────────────────────────────────────────────

func (e *Ext) handleBots(w http.ResponseWriter, r *http.Request, c sdk.Caller) {
	if !sdk.MachinesOnly(w, c) {
		return
	}
	var in BotsRequest
	if !sdk.Decode(w, r, &in) {
		return
	}
	what, err := e.botAccess(r.Context(), c, &in)
	if err != nil {
		sdk.Fail(w, botError(err))
		return
	}
	if what != "" && !e.host.Approved(w, r, c, Name+".access", what) {
		return
	}
	var views []BotView
	if in.Op != "list" {
		v, err := e.runBots(r.Context(), c, in)
		if err != nil {
			sdk.Fail(w, botError(err))
			return
		}
		if in.Op == "create" || in.Op == "install" {
			views = []BotView{v}
		}
	}
	st, err := e.get(c.Org)
	if err != nil {
		sdk.Fail(w, botError(err))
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
	sdk.WriteJSON(w, http.StatusOK, out)
}

// botAccess is what a request would change of who reaches agents on Slack, for an owner to approve, or "" when
// nothing: a bot given an agent, or brought back, lets people reach that agent. It resolves the agent in names.
func (e *Ext) botAccess(ctx context.Context, c sdk.Caller, in *BotsRequest) (what string, err error) {
	if in.Agent, err = e.agentID(ctx, c, in.Agent); err != nil {
		return "", err
	}
	agent := in.Agent
	if in.Op == "restart" && agent == "" {
		b, err := e.botNamed(c.Org, in.Name)
		if err != nil {
			return "", err
		}
		agent = b.Agent // it is brought back for the one it had
	}
	if agent == "" || in.Op != "restart" && in.Op != "create" {
		return "", nil
	}
	return "people reach " + agent + " through the bot " + in.Name, nil
}

// runBots does one operation on the org's bots. create and install return the bot.
func (e *Ext) runBots(ctx context.Context, c sdk.Caller, in BotsRequest) (v BotView, err error) {
	switch in.Op {
	case "create":
		err = e.renewing(ctx, c.Org, func() (err error) { v, err = e.createBot(ctx, c, in); return err })
	case "install":
		var b Bot
		b, err = e.botNamed(c.Org, in.Name)
		v = e.view(c.Org, b, true)
	case "rename":
		err = e.renewing(ctx, c.Org, func() error { return e.renameBot(ctx, c.Org, in.Name, in.NewName) })
	case "restart":
		err = e.restartBot(ctx, c, in)
	case "archive":
		err = e.withBot(c.Org, in.Name, func(b *Bot) error { b.Archived = true; return nil })
	case "delete":
		err = e.renewing(ctx, c.Org, func() error { return e.deleteBot(ctx, c.Org, in.Name, in.DeleteApp) })
	default:
		err = fmt.Errorf("unknown op %q", in.Op)
	}
	return v, err
}

// botError is err with the code people's tools know it by.
func botError(err error) *pool.Error {
	var pe *pool.Error
	var se *Error
	switch {
	case errors.As(err, &pe):
		return pe
	case errors.As(err, &se):
		return pool.Errorf("slack", "%v", err)
	}
	return pool.Errorf("bad_request", "%v", err)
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

// Apps implements sdk.Source: an agent's apps on Slack are its bots, which the org makes once it
// has an app of its own.
func (e *Ext) Apps(_ context.Context, org, agent string) sdk.AgentSource {
	out := sdk.AgentSource{Title: "Slack", Setup: "cdrop slack setup",
		Help: "People @mention and DM its bot, and invite the bot to channels, by its name."}
	st, err := e.get(org)
	if err != nil {
		return out
	}
	if out.Ready = st.BotConfig != nil; out.Ready {
		out.Setup = ""
	}
	in, _, werr := e.workspaceIn(st)
	out.Connected = werr == nil
	ownBot := false
	for _, b := range st.Bots {
		if b.Agent == agent && !b.Archived {
			app := appOf(e.view(org, b, false))
			app.Icon = e.cachedBotIcon(org, b)
			out.Apps = append(out.Apps, app)
			ownBot = ownBot || app.Installed
		}
	}
	out.Overhears, out.OverhearSetup, out.OverhearOff = e.overhearing(in, out.Connected, ownBot)
	return out
}

// overhearing says whether a hire hears what nobody addressed to anyone in its channels, as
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

func appOf(v BotView) sdk.App {
	return sdk.App{Name: v.Name, Installed: v.Installed, Outdated: v.Outdated, InstallURL: v.InstallURL, SettingsURL: v.SettingsURL, ID: v.AppID}
}

// AddApp implements sdk.Source: it makes the agent a bot, as `slack bots create` does. A bot of that
// name the agent had, archived, is brought back instead, as `slack bots restart` does: the name is still its.
func (e *Ext) AddApp(ctx context.Context, org, by, agent, name string) (sdk.App, error) {
	st, err := e.get(org)
	if err != nil {
		return sdk.App{}, err
	}
	for _, b := range st.Bots {
		if b.Agent == agent && b.Archived && strings.EqualFold(b.Name, name) {
			if err := e.withBot(org, b.AppID, func(b *Bot) error { b.Archived, b.EndedSaid = false, nil; return nil }); err != nil {
				return sdk.App{}, err
			}
			b.Archived = false
			return appOf(e.view(org, b, false)), nil
		}
	}
	var v BotView
	err = e.renewing(ctx, org, func() (err error) {
		v, err = e.createBot(ctx, sdk.NewCaller(org, by, "", nil), BotsRequest{Name: name, Agent: agent})
		return err
	})
	return appOf(v), err
}

// RemoveApp implements sdk.Source: it deletes the agent's bot called name, as `slack bots delete`
// does. Only the agent's own bots are looked through, by their names, so a bot that is another agent's is
// not this agent's to delete.
func (e *Ext) RemoveApp(ctx context.Context, org, agent, name string) error {
	st, err := e.get(org)
	if err != nil {
		return err
	}
	for _, b := range st.Bots {
		if b.Agent == agent && strings.EqualFold(b.Name, name) {
			return e.renewing(ctx, org, func() error { return e.dropBot(ctx, org, b, false) })
		}
	}
	return pool.Errorf("not_found", "this agent has no bot named %q", name)
}

// RemoveApps implements sdk.Source: it deletes every bot the agent has.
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

// RenameApps implements sdk.AppRenamer: the agent's bots named for it, by one of the names in from,
// take its new name, at Slack first and then here, as `slack bots rename` does. Each is asked again just
// before Slack is: a bot given to another agent, archived, or renamed meanwhile is left alone. A bot someone
// named otherwise keeps the name they chose, and an app the org brought is the org's to rename.
func (e *Ext) RenameApps(ctx context.Context, org, agent string, from []string, to string) error {
	renamingBots.Lock()
	defer renamingBots.Unlock()
	st, err := e.get(org)
	if err != nil {
		return err
	}
	var errs []error
	for _, b := range st.Bots {
		if !b.namedFor(agent, from, to) {
			continue
		}
		if b.Brought {
			errs = append(errs, fmt.Errorf("its Slack app %s is one the org brought, so it keeps its name; `cdrop slack bots rename %s %s` renames it", b.Name, b.AppID, to))
			continue
		}
		if err := e.renameAgentBot(ctx, org, agent, b.AppID, from, to); err != nil {
			errs = append(errs, fmt.Errorf("its Slack bot is still called %s (%w)", b.Name, err))
		}
	}
	return errors.Join(errs...)
}

// renamingBots takes renames that follow agents' one at a time, so one that started first never writes its
// name over a later one's.
var renamingBots sync.Mutex

// namedFor reports whether b is agent's own active bot, called one of the names in from and not to already.
func (b Bot) namedFor(agent string, from []string, to string) bool {
	return b.Agent == agent && !b.Archived && !strings.EqualFold(b.Name, to) &&
		slices.ContainsFunc(from, func(n string) bool { return strings.EqualFold(b.Name, n) })
}

// renameAgentBot renames the bot app to to, while it is still agent's and named for it (namedFor).
func (e *Ext) renameAgentBot(ctx context.Context, org, agent, app string, from []string, to string) error {
	to, err := validBotName(to)
	if err != nil {
		return err
	}
	return e.renewing(ctx, org, func() error {
		st, err := e.get(org)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(st.Bots, func(b Bot) bool { return b.AppID == app })
		if i < 0 || !st.Bots[i].namedFor(agent, from, to) {
			return nil
		}
		if slices.ContainsFunc(st.Bots, func(b Bot) bool { return b.AppID != app && strings.EqualFold(b.Name, to) }) {
			return fmt.Errorf("the org already has a bot named %q", to)
		}
		if err := e.writeManifest(ctx, org, st.Bots[i], to); err != nil {
			return err
		}
		e.host.Log().Info("slack bot renamed with its agent", "org", org, "app", app, "agent", agent, "name", to)
		return e.update(org, func(st *state) error {
			for i := range st.Bots {
				if st.Bots[i].AppID == app {
					st.Bots[i].Name = to
				}
			}
			return nil
		})
	})
}

// Places implements sdk.Source: the places an agent is given on Slack are channels, named as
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

// agentID turns a request's agent into an org agent's full ID: machine/session, a session on the caller's machine,
// or a hire by its machine (agent-NAME), as the one that has the name now.
func (e *Ext) agentID(ctx context.Context, c sdk.Caller, a string) (string, error) {
	a = strings.TrimSpace(a)
	if a == "" {
		return "", nil
	}
	if !strings.Contains(a, "/") && !pool.IsAgentAddress(a) {
		a = c.Machine + "/" + a
	}
	id, perr := e.host.Address(c.Org, a)
	if perr != nil {
		return "", perr
	}
	if _, _, ok := pool.SplitID(id); !ok {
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

func (e *Ext) createBot(ctx context.Context, c sdk.Caller, in BotsRequest) (BotView, error) {
	name, err := validBotName(in.Name)
	if err != nil {
		return BotView{}, err
	}
	if st, err := e.get(c.Org); err != nil {
		return BotView{}, err
	} else if slices.ContainsFunc(st.Bots, func(b Bot) bool { return strings.EqualFold(b.Name, name) }) {
		return BotView{}, fmt.Errorf("the org already has a bot named %q", name)
	}
	tok, err := e.configToken(ctx, c.Org)
	if err != nil {
		return BotView{}, err
	}
	agent, err := e.agentID(ctx, c, in.Agent)
	if err != nil {
		return BotView{}, err
	}
	base := e.publicURL()
	brought := in.BroughtApp.trimmed()
	bring := brought.App != ""
	var app App
	var theirs map[string]any
	if bring {
		if len(brought.missing()) > 0 {
			return BotView{}, errMissingCredentials
		}
		if theirs, err = ExportApp(ctx, e.API, tok, brought.App); err != nil {
			return BotView{}, fmt.Errorf("could not read the app %s (%w); the configuration token must be from someone who can manage it", brought.App, err)
		}
		app = brought.app()
	} else if app, err = CreateApp(ctx, e.API, tok, BotManifest(name, base, "")); err != nil {
		return BotView{}, err
	}
	b := Bot{AppID: app.ID, Name: name, Agent: agent, ClientID: app.ClientID, Brought: bring, CreatedBy: c.Machine, CreatedAt: time.Now().UTC(),
		Asks: botScopes}
	if b.ClientSecretSealed, err = e.host.Seal(app.ClientSecret); err == nil {
		b.SigningSecretSealed, err = e.host.Seal(app.SigningSecret)
	}
	if err == nil {
		err = e.host.Claim(appKey, app.ID, c.Org)
	}
	if err == nil {
		err = e.update(c.Org, func(st *state) error { st.Bots = append(st.Bots, b); return nil })
	}
	if err == nil {
		events := base + "/v1/slack/bots/events/" + url.PathEscape(app.ID)
		manifest := BotManifest(name, base, events)
		if theirs != nil {
			manifest = Adopt(theirs, manifest)
		}
		err = UpdateApp(ctx, e.API, tok, app.ID, manifest)
	}
	if err != nil {
		// A bot whose events never arrive is no use: take it back out of Slack (unless it was brought) and the org.
		if !bring {
			_, _ = Client{Token: tok, Base: e.API}.Call(context.WithoutCancel(ctx), "apps.manifest.delete", map[string]any{"app_id": app.ID})
		}
		_ = e.forgetBot(c.Org, app.ID)
		return BotView{}, err
	}
	e.host.Log().Info("slack bot created", "org", c.Org, "app", app.ID, "agent", agent)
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
	v.Outdated = v.Installed && b.outdated()
	if link || !v.Installed || v.Outdated {
		if state, err := e.state("bot", org, b.AppID, time.Now().Add(30*time.Minute)); err == nil {
			v.InstallURL = e.publicURL() + "/v1/slack/bots/approve?" + url.Values{"state": {state}}.Encode()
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
		sdk.Page(w, http.StatusBadRequest, "Link expired", "<p>Run the command again for a fresh link.</p>")
		return
	}
	b, err := e.botNamed(org, appID)
	if err != nil || b.AppID != appID {
		sdk.Page(w, http.StatusNotFound, "No such bot", "<p>The bot is gone.</p>")
		return
	}
	if lacks(b.Asks) {
		if err := e.renewing(r.Context(), org, func() error { return e.writeManifest(r.Context(), org, b, b.Name) }); err != nil {
			// Slack's page then asks for what the manifest has: the bot stays outdated, and the link is offered again.
			e.host.Log().Warn("slack bot manifest not updated before approving", "org", org, "app", appID, "err", err)
		}
	}
	http.Redirect(w, r, botAuthorizeURL(b.ClientID, e.redirect(), state), http.StatusFound)
}

// addedBotScopes are the scopes bots ask for that bots made earlier were not given: files:read, to open the images
// people send a hire.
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
	for _, b := range st.Bots {
		if strings.EqualFold(b.Name, name) || b.AppID == name {
			return b, nil
		}
	}
	return Bot{}, pool.Errorf("not_found", "the org has no bot named %q; `cdrop slack bots list` shows them", name)
}

// withBot changes one bot, found by name or app ID.
func (e *Ext) withBot(org, name string, fn func(*Bot) error) error {
	found := false
	err := e.update(org, func(st *state) error {
		for i := range st.Bots {
			if strings.EqualFold(st.Bots[i].Name, name) || st.Bots[i].AppID == name {
				found = true
				return fn(&st.Bots[i])
			}
		}
		return nil
	})
	if err == nil && !found {
		return pool.Errorf("not_found", "the org has no bot named %q", name)
	}
	return err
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
	if err := e.writeManifest(ctx, org, b, to); err != nil {
		return err
	}
	return e.withBot(org, b.AppID, func(b *Bot) error { b.Name = to; return nil })
}

// writeManifest gives a bot's app the manifest bots have now, named to. An app the org brought keeps its own
// manifest, with what bots need added.
func (e *Ext) writeManifest(ctx context.Context, org string, b Bot, to string) error {
	tok, err := e.configToken(ctx, org)
	if err != nil {
		return err
	}
	base := e.publicURL()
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
	return e.withBot(org, b.AppID, func(b *Bot) error { b.Asks = botScopes; return nil })
}

func (e *Ext) restartBot(ctx context.Context, c sdk.Caller, in BotsRequest) error {
	agent, err := e.agentID(ctx, c, in.Agent)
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
	if err := e.withBot(c.Org, b.AppID, func(b *Bot) error { b.Archived, b.Agent, b.EndedSaid = false, agent, nil; return nil }); err != nil {
		return err
	}
	if agent == b.Agent {
		// Brought back for the agent it had: its conversations are still its own.
		return nil
	}
	// Conversations the old session had through this bot no longer reach it.
	return e.update(c.Org, func(st *state) error {
		st.Routes = slices.DeleteFunc(st.Routes, func(r Route) bool { return r.App == b.AppID })
		return nil
	})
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
	e.host.Log().Info("slack bot deleted", "org", org, "app", b.AppID)
	return e.forgetBot(org, b.AppID)
}

func (e *Ext) forgetBot(org, appID string) error {
	err := e.update(org, func(st *state) error {
		st.Bots = slices.DeleteFunc(st.Bots, func(b Bot) bool { return b.AppID == appID })
		st.Parents = slices.DeleteFunc(st.Parents, func(p parentPost) bool { return p.Key.App == appID })
		st.Routes = slices.DeleteFunc(st.Routes, func(r Route) bool { return r.App == appID })
		return nil
	})
	_ = e.host.Release(appKey, appID, org)
	return err
}

// ── install ─────────────────────────────────────────────────────────────────

func (e *Ext) saveBotInstall(org, appID string, got Install) error {
	sealed, err := e.host.Seal(got.Token)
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
		sdk.Page(w, status, title, "<p>"+html.EscapeString(body)+"</p>")
	}
	b, err := e.botNamed(org, appID)
	if err != nil {
		page(http.StatusNotFound, "Not installed", err.Error())
		return
	}
	secret, err := e.host.Unseal(b.ClientSecretSealed)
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
	e.host.Log().Info("slack bot installed", "org", org, "app", appID, "team", got.TeamID)
	page(http.StatusOK, "Bot installed", fmt.Sprintf("%s is in %s. Mention it, DM it, or /invite it to a channel. You can close this tab.", b.Name, got.TeamName))
}
