package slack

import (
	"cmp"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

// DefaultAppName is the app's name in Slack when the org picks none.
const DefaultAppName = "Drop"

// configTokensPage is where a person makes an app configuration token.
const configTokensPage = "https://api.slack.com/apps"

// BroughtApp is an app the org already has in Slack, with its credentials, to use instead of making one.
type BroughtApp struct {
	App           string `json:"app_id,omitempty"`
	ClientID      string `json:"client_id,omitempty"`
	ClientSecret  string `json:"client_secret,omitempty"`
	SigningSecret string `json:"signing_secret,omitempty"`
}

var errMissingCredentials = agentapi.Errorf("bad_request", "bringing an app needs its client ID, client secret, and signing secret (its Basic Information page)")

func (b BroughtApp) trimmed() BroughtApp {
	return BroughtApp{App: strings.TrimSpace(b.App), ClientID: strings.TrimSpace(b.ClientID),
		ClientSecret: strings.TrimSpace(b.ClientSecret), SigningSecret: strings.TrimSpace(b.SigningSecret)}
}

func (b BroughtApp) app() App {
	return App{ID: b.App, ClientID: b.ClientID, ClientSecret: b.ClientSecret, SigningSecret: b.SigningSecret}
}

// missing are the form fields for the credentials b lacks, none when no app is brought.
func (b BroughtApp) missing() []sdk.Field {
	if b.App == "" {
		return nil
	}
	var fields []sdk.Field
	if b.ClientID == "" {
		fields = append(fields, sdk.Field{Name: "client_id", Label: "Client ID"})
	}
	if b.ClientSecret == "" {
		fields = append(fields, sdk.Field{Name: "client_secret", Label: "Client Secret", Secret: true})
	}
	if b.SigningSecret == "" {
		fields = append(fields, sdk.Field{Name: "signing_secret", Label: "Signing Secret", Secret: true})
	}
	return fields
}

// filled is b with the answers a person gave to its missing fields.
func (b BroughtApp) filled(answers map[string]string) BroughtApp {
	b.ClientID = cmp.Or(answers["client_id"], b.ClientID)
	b.ClientSecret = cmp.Or(answers["client_secret"], b.ClientSecret)
	b.SigningSecret = cmp.Or(answers["signing_secret"], b.SigningSecret)
	return b.trimmed()
}

// SetupRequest is what `slack setup` sends. Refresh is the refresh token of a configuration token pair,
// which the server keeps (sealed, renewed before it expires) to make the org's apps: its own, and each
// bot's.
type SetupRequest struct {
	Refresh string `json:"refresh_token"`
	Name    string `json:"name,omitempty"`
	New     bool   `json:"new,omitempty"`
	BroughtApp
}

// SetupResult is what `slack setup` gets back: the org's app and where to install it.
type SetupResult struct {
	AppID string `json:"app_id"`
	Name  string `json:"name"`
	// Kept is set when the org kept the app it had, and setup only gave the server a fresh token.
	Kept bool   `json:"kept,omitempty"`
	Team string `json:"team,omitempty"`
	// InstallURL is where a person approves installing the app into the workspace.
	InstallURL string `json:"install_url,omitempty"`
	// SettingsURL is the app's settings page, where its picture is uploaded.
	SettingsURL string `json:"settings_url"`
	// Icon says the app was made with the Dari mark for its picture; without it, it has none yet.
	Icon bool `json:"icon,omitempty"`
}

// handleSetup is the org's one Slack setup. It keeps a person's configuration token, which makes every
// app the org has in Slack, and gives the org its own app: a new one, or one it brings. A new app is
// created first without events, so its signing secret is saved before Slack sends the first signed
// request to the events URL; then it is pointed at the server. An org that has its app already only
// hands over a fresh token, unless it asks for a new app.
func (e *Ext) handleSetup(w http.ResponseWriter, r *http.Request, c sdk.Caller) {
	if !sdk.MachinesOnly(w, c) {
		return
	}
	var in SetupRequest
	if !sdk.Decode(w, r, &in) {
		return
	}
	e.forgetGoneApp(r.Context(), c.Org, true)
	plan, perr := e.planSetup(c.Org, in)
	if perr != nil {
		sdk.Fail(w, perr)
		return
	}
	if !e.host.Approved(w, r, c, Name+".connect", plan.subject) {
		return
	}
	res, perr := e.setUp(r.Context(), c.Org, c.Machine, plan)
	if perr != nil {
		sdk.Fail(w, perr)
		return
	}
	sdk.WriteJSON(w, http.StatusOK, res)
}

// tryRefresh starts at most one check for a key. The console polls again, so never
// queue up a backlog of provider requests when many organizations open it at once.
func (e *Ext) tryRefresh(key string, check func()) {
	e.refreshMu.Lock()
	if e.refreshing[key] || len(e.refreshing) >= 8 {
		e.refreshMu.Unlock()
		return
	}
	if e.refreshing == nil {
		e.refreshing = map[string]bool{}
	}
	e.refreshing[key] = true
	e.refreshMu.Unlock()
	go func() {
		defer func() {
			e.refreshMu.Lock()
			delete(e.refreshing, key)
			e.refreshMu.Unlock()
		}()
		check()
	}()
}

// Summaries report stored connection state, not the result of a live provider
// round trip. Explicit setup/status still call forgetGoneApp themselves.
func (e *Ext) refreshAppSummary(org string, st state) {
	if st.App == nil || st.BotConfig == nil {
		return
	}
	key := org + "/" + st.App.AppID
	if at, ok := e.appChecked.Load(key); ok && time.Since(at.(time.Time)) < AppCheckEvery {
		return
	}
	e.tryRefresh("app/"+key, func() { e.forgetGoneApp(context.Background(), org, false) })
}

// AppCheckEvery is how long an app found in Slack is taken to be there still.
var AppCheckEvery = time.Minute

// forgetGoneApp forgets the org's own app when Slack says it no longer has it (deleted on Slack's page, or
// by a setup that did not finish). Without that the org keeps a link and an app ID
// that lead nowhere, and `slack setup` keeps the app rather than making one. It asks only when the server
// holds a configuration token to ask with, and any other answer, Slack being unreachable included, leaves
// the app as it is. An install of that app goes with it: Slack took its token as it deleted the app. Slack
// is asked again, not trusted from the last answer, when fresh is set: setup acts on what it finds. Members,
// routes and bots stay: they belong to the workspace and to the bots' own apps, which are still there. So
// does who may reach agents, kept as the state's Policy until the org installs again.
func (e *Ext) forgetGoneApp(ctx context.Context, org string, fresh bool) {
	st, err := e.get(org)
	if err != nil || st.App == nil || st.BotConfig == nil {
		return
	}
	app := *st.App
	key := org + "/" + app.AppID
	if at, ok := e.appChecked.Load(key); ok && !fresh && time.Since(at.(time.Time)) < AppCheckEvery {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tok, err := e.configToken(ctx, org)
	if err != nil {
		return
	}
	_, err = ExportApp(ctx, e.API, tok, app.AppID)
	var se *Error
	if !errors.As(err, &se) || (se.Code != "app_not_found" && se.Code != "invalid_app_id") {
		if err == nil {
			e.appChecked.Store(key, time.Now())
		}
		return
	}
	// One change, made only if the org still has this app: a setup that saved another meanwhile keeps it.
	var teams []string
	err = e.update(org, func(st *state) error {
		if st.App == nil || st.App.AppID != app.AppID {
			return errNoChange
		}
		st.App = nil
		st.Installs = slices.DeleteFunc(st.Installs, func(w Workspace) bool {
			if w.AppID != app.AppID {
				return false
			}
			teams = append(teams, w.TeamID)
			st.Policy = &Policy{Restricted: w.Restricted, Mode: w.Mode}
			return true
		})
		return nil
	})
	if err != nil {
		return
	}
	for _, t := range teams {
		_ = e.host.Release(Name, t, org)
	}
	e.host.Log().Warn("slack app gone from slack", "org", org, "app", app.AppID)
}

// setupPlan is a setup request that can be done: what it will do, and what an owner is asked to approve.
type setupPlan struct {
	refresh, name string
	brought       BroughtApp
	// making says a new app comes of it, made or brought, rather than only a fresh token for the app the
	// org has.
	making  bool
	subject string
}

// planSetup checks a setup request against what the org has, before anything is asked of Slack.
func (e *Ext) planSetup(org string, in SetupRequest) (setupPlan, *agentapi.Error) {
	p := setupPlan{refresh: strings.TrimSpace(in.Refresh), name: cmp.Or(strings.TrimSpace(in.Name), DefaultAppName), brought: in.BroughtApp.trimmed(), subject: "setup token"}
	if !strings.HasPrefix(p.refresh, "xoxe-") {
		return p, agentapi.Errorf("bad_request", "that is not a refresh token; copy the refresh token (xoxe-…) of a configuration token from %s", configTokensPage)
	}
	st, err := e.get(org)
	if err != nil {
		return p, agentapi.Errorf("failed", "%v", err)
	}
	p.making = st.App == nil || in.New || p.brought.App != ""
	switch {
	case p.brought.App != "":
		if len(p.brought.missing()) > 0 {
			return p, errMissingCredentials
		}
		p.subject = "setup app " + p.brought.App
	case p.making:
		if n := len([]rune(p.name)); n > MaxAppName {
			return p, agentapi.Errorf("bad_request", "Slack app names are at most %d characters; %q has %d", MaxAppName, p.name, n)
		}
		p.subject = "setup " + p.name
	}
	return p, nil
}

// setUp does a planned setup for an org, as by: it keeps the configuration token, and makes or brings the
// org's app unless the org keeps the one it has.
func (e *Ext) setUp(ctx context.Context, org, by string, p setupPlan) (SetupResult, *agentapi.Error) {
	base := e.publicURL()
	// The app the org keeps is read before the token is spent, which Slack lets happen once: one removed
	// since the plan was made stops the setup with the token still good.
	var kept OrgApp
	if !p.making {
		before, err := e.get(org)
		if err != nil {
			return SetupResult{}, agentapi.Errorf("failed", "%v", err)
		}
		if before.App == nil {
			return SetupResult{}, agentapi.Errorf("failed", "the org's Slack app was removed while this was set up; run setup again to make one")
		}
		kept = *before.App
	}
	token, err := e.keepConfig(ctx, org, by, p.refresh)
	if err != nil {
		return SetupResult{}, agentapi.Errorf("slack", "%s", setupHint(err, base))
	}
	// A state that will not read again now costs the answer its workspace, never the setup.
	team := ""
	if st, err := e.get(org); err == nil && st.BotConfig != nil {
		team = st.BotConfig.TeamID
	}
	if !p.making {
		return SetupResult{AppID: kept.AppID, Name: kept.Name, Kept: true, Team: team,
			SettingsURL: SettingsURL(kept.AppID)}, nil
	}
	name, bring := p.name, p.brought.App
	events := base + "/v1/slack/events/" + url.PathEscape(org)
	var app App
	var manifest map[string]any
	if bring != "" {
		theirs, err := ExportApp(ctx, e.API, token, bring)
		if err != nil {
			return SetupResult{}, agentapi.Errorf("slack", "could not read the app %s (%s); the configuration token must be from someone who can manage it", bring, setupHint(err, base))
		}
		if d, ok := theirs["display_information"].(map[string]any); ok {
			if n, ok := d["name"].(string); ok && n != "" {
				name = n
			}
		}
		app = p.brought.app()
		manifest = Adopt(theirs, Manifest(name, base, events))
	} else {
		if app, err = CreateApp(ctx, e.API, token, Manifest(name, base, "")); err != nil {
			return SetupResult{}, agentapi.Errorf("slack", "%s", setupHint(err, base))
		}
		manifest = Manifest(name, base, events)
	}
	prev, err := e.saveApp(org, by, name, app)
	if err != nil {
		return SetupResult{}, agentapi.Errorf("failed", "%v", err)
	}
	if err := UpdateApp(ctx, e.API, token, app.ID, manifest); err != nil {
		// An app whose events never arrive is no use; keep the org on the app it had.
		if rerr := e.restoreApp(org, app.ID, prev); rerr != nil && !errors.Is(rerr, errNoChange) {
			e.host.Log().Warn("slack app not restored", "org", org, "err", rerr)
		}
		if bring == "" {
			return SetupResult{}, agentapi.Errorf("slack", "made the Slack app %s, but could not send its events to this server (%s); delete it at %s and run setup again",
				app.ID, setupHint(err, base), configTokensPage)
		}
		return SetupResult{}, agentapi.Errorf("slack", "could not send the app %s's events to this server (%s)", app.ID, setupHint(err, base))
	}
	link, perr := e.installURL(org, by)
	if perr != nil {
		return SetupResult{}, perr
	}
	icon := bring == "" && e.giveDefaultIcon(ctx, org, token, app.ID)
	e.host.Log().Info("slack app set up", "org", org, "app", app.ID, "brought", bring != "", "by", by)
	return SetupResult{AppID: app.ID, Name: name, Team: team, InstallURL: link,
		SettingsURL: SettingsURL(app.ID), Icon: icon}, nil
}

// defaultIcon is the picture an app setup makes starts with: the Dari mark, as dari.dev shows it.
//
//go:embed dari.png
var defaultIcon []byte

// giveDefaultIcon gives an app setup has just made the Dari mark, and says whether Slack took it. Only an
// app setup made gets it: one the org brought, an app it keeps, and agents' bots keep their pictures. Slack
// may refuse the server's token (see icon.go); the app is made all the same, and has no picture until it is
// given one with Change Icon in the console or on its page in Slack.
func (e *Ext) giveDefaultIcon(ctx context.Context, org, token, app string) bool {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := SetIcon(ctx, e.API, token, app, defaultIcon, "png"); err != nil {
		e.host.Log().Warn("slack app made without the default icon", "org", org, "app", app, "err", err)
		return false
	}
	return true
}

// SetupForm implements sdk.Former: an owner gives the org its own app from the dashboard, with the
// name and the configuration token's refresh token that Summary's form asks for. Being the owner, they
// need nobody's approval.
func (e *Ext) SetupForm(ctx context.Context, org, by string, values map[string]string) error {
	plan, perr := e.planSetup(org, SetupRequest{Refresh: values["refresh_token"], Name: values["name"]})
	if perr != nil {
		return perr
	}
	if _, perr := e.setUp(ctx, org, by, plan); perr != nil {
		return perr
	}
	return nil
}

// setupHint explains the Slack errors a person can fix.
func setupHint(err error, base string) string {
	var se *Error
	if !errors.As(err, &se) {
		return err.Error()
	}
	switch se.Code {
	case "invalid_refresh_token":
		return "Slack did not take that refresh token. Each works once, and Generate Token makes a new one: get a fresh one at " + configTokensPage
	case "invalid_auth", "token_expired", "token_revoked", "not_authed":
		return fmt.Sprintf("Slack refused the configuration token (%s); generate a fresh one at %s", se.Code, configTokensPage)
	case "invalid_manifest":
		if !strings.HasPrefix(base, "https://") {
			return "Slack reaches the server only over HTTPS, and this server's public URL is " + base + " (set CONTEXT_DROP_BASE_URL)"
		}
	}
	return err.Error()
}
