package slack

import (
	"bufio"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/extension"
	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// DefaultAppName is the app's name in Slack when the org picks none.
const DefaultAppName = "Drop"

// configTokensPage is where a person makes an app configuration token.
const configTokensPage = "https://api.slack.com/apps"

// SetupRequest is what `slack setup` sends. Refresh is the refresh token of a configuration token pair,
// which the server keeps (sealed, renewed before it expires) to make the org's apps: its own, and each
// bot's. App, with its credentials, is an app the org already has, to use instead of making one.
type SetupRequest struct {
	Refresh string `json:"refresh_token"`
	// ConfigToken is what older CLIs sent; the server needs the refresh token now.
	ConfigToken   string `json:"config_token,omitempty"`
	Name          string `json:"name,omitempty"`
	New           bool   `json:"new,omitempty"`
	App           string `json:"app_id,omitempty"`
	ClientID      string `json:"client_id,omitempty"`
	ClientSecret  string `json:"client_secret,omitempty"`
	SigningSecret string `json:"signing_secret,omitempty"`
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
func (e *Ext) handleSetup(w http.ResponseWriter, r *http.Request, c extension.Caller) {
	if !extension.MachinesOnly(w, c) {
		return
	}
	var in SetupRequest
	if !extension.Decode(w, r, &in) {
		return
	}
	e.forgetGoneApp(r.Context(), c.Org, true)
	plan, perr := e.planSetup(c.Org, in)
	if perr != nil {
		extension.Fail(w, perr)
		return
	}
	if !e.shost.Approved(w, r, c, Name+".connect", plan.subject) {
		return
	}
	res, perr := e.setUp(r.Context(), c.Org, c.Machine, plan)
	if perr != nil {
		extension.Fail(w, perr)
		return
	}
	extension.WriteJSON(w, http.StatusOK, res)
}

// appChecked is when each org's app was last found in Slack, so the dashboard and status do not ask Slack
// each time they are read.
var appChecked sync.Map // org + "/" + app ID -> time.Time

// AppCheckEvery is how long an app found in Slack is taken to be there still.
var AppCheckEvery = time.Minute

// forgetGoneApp forgets the org's own app when Slack says it no longer has it (deleted on Slack's page, or
// by a setup that did not finish), and returns its name. Without that the org keeps a link and an app ID
// that lead nowhere, and `slack setup` keeps the app rather than making one. It asks only when the server
// holds a configuration token to ask with, and any other answer, Slack being unreachable included, leaves
// the app as it is. An install of that app goes with it: Slack took its token as it deleted the app. Slack
// is asked again, not trusted from the last answer, when fresh is set: setup acts on what it finds. Members,
// routes and bots stay: they belong to the workspace and to the bots' own apps, which are still there. So
// does who may reach agents, kept as the state's Policy until the org installs again.
func (e *Ext) forgetGoneApp(ctx context.Context, org string, fresh bool) string {
	st, err := e.get(org)
	if err != nil || st.App == nil || st.BotConfig == nil {
		return ""
	}
	app := *st.App
	key := org + "/" + app.AppID
	if at, ok := appChecked.Load(key); ok && !fresh && time.Since(at.(time.Time)) < AppCheckEvery {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tok, err := e.configToken(ctx, org)
	if err != nil {
		return ""
	}
	_, err = ExportApp(ctx, e.API, tok, app.AppID)
	var se *Error
	if !errors.As(err, &se) || (se.Code != "app_not_found" && se.Code != "invalid_app_id") {
		if err == nil {
			appChecked.Store(key, time.Now())
		}
		return ""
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
		return ""
	}
	for _, t := range teams {
		_ = e.host.Release(Name, t, org)
	}
	e.log().Warn("slack app gone from slack", "org", org, "app", app.AppID)
	return app.Name
}

// setupPlan is a setup request that can be done: what it will do, and what an owner is asked to approve.
type setupPlan struct {
	refresh, name, bring string
	// making says a new app comes of it, made or brought, rather than only a fresh token for the app the
	// org has.
	making  bool
	in      SetupRequest
	subject string
}

// planSetup checks a setup request against what the org has, before anything is asked of Slack.
func (e *Ext) planSetup(org string, in SetupRequest) (setupPlan, *pool.Error) {
	p := setupPlan{refresh: strings.TrimSpace(in.Refresh), name: strings.TrimSpace(in.Name), bring: strings.TrimSpace(in.App), in: in, subject: "setup token"}
	if p.refresh == "" && in.ConfigToken != "" {
		return p, pool.Errorf("bad_request", "setup needs the configuration token's refresh token now; update cdrop (`cdrop update`) and run it again")
	}
	if !strings.HasPrefix(p.refresh, "xoxe-") {
		return p, pool.Errorf("bad_request", "that is not a refresh token; copy the refresh token (xoxe-…) of a configuration token from %s", configTokensPage)
	}
	st, err := e.get(org)
	if err != nil {
		return p, pool.Errorf("failed", "%v", err)
	}
	if p.name == "" {
		p.name = DefaultAppName
	}
	p.making = st.App == nil || in.New || p.bring != ""
	switch {
	case p.bring != "":
		if in.ClientID == "" || in.ClientSecret == "" || in.SigningSecret == "" {
			return p, pool.Errorf("bad_request", "bringing an app needs its client ID, client secret, and signing secret (its Basic Information page)")
		}
		p.subject = "setup app " + p.bring
	case p.making:
		if n := len([]rune(p.name)); n > MaxAppName {
			return p, pool.Errorf("bad_request", "Slack app names are at most %d characters; %q has %d", MaxAppName, p.name, n)
		}
		p.subject = "setup " + p.name
	}
	return p, nil
}

// setUp does a planned setup for an org, as by: it keeps the configuration token, and makes or brings the
// org's app unless the org keeps the one it has.
func (e *Ext) setUp(ctx context.Context, org, by string, p setupPlan) (SetupResult, *pool.Error) {
	base := strings.TrimRight(e.publicURL(), "/")
	// The app the org keeps is read before the token is spent, which Slack lets happen once: one removed
	// since the plan was made stops the setup with the token still good.
	var kept OrgApp
	if !p.making {
		before, err := e.get(org)
		if err != nil {
			return SetupResult{}, pool.Errorf("failed", "%v", err)
		}
		if before.App == nil {
			return SetupResult{}, pool.Errorf("failed", "the org's Slack app was removed while this was set up; run setup again to make one")
		}
		kept = *before.App
	}
	token, err := e.keepConfig(ctx, org, by, p.refresh)
	if err != nil {
		return SetupResult{}, pool.Errorf("slack", "%s", setupHint(err, base))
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
	name, bring := p.name, p.bring
	events := base + "/v1/slack/events/" + url.PathEscape(org)
	var app App
	var manifest map[string]any
	if bring != "" {
		theirs, err := ExportApp(ctx, e.API, token, bring)
		if err != nil {
			return SetupResult{}, pool.Errorf("slack", "could not read the app %s (%s); the configuration token must be from someone who can manage it", bring, setupHint(err, base))
		}
		if d, ok := theirs["display_information"].(map[string]any); ok {
			if n, ok := d["name"].(string); ok && n != "" {
				name = n
			}
		}
		app = App{ID: bring, ClientID: strings.TrimSpace(p.in.ClientID), ClientSecret: strings.TrimSpace(p.in.ClientSecret), SigningSecret: strings.TrimSpace(p.in.SigningSecret)}
		manifest = Adopt(theirs, Manifest(name, base, events))
	} else {
		if app, err = CreateApp(ctx, e.API, token, Manifest(name, base, "")); err != nil {
			return SetupResult{}, pool.Errorf("slack", "%s", setupHint(err, base))
		}
		manifest = Manifest(name, base, events)
	}
	prev, err := e.saveApp(org, by, name, app)
	if err != nil {
		return SetupResult{}, pool.Errorf("failed", "%v", err)
	}
	if err := UpdateApp(ctx, e.API, token, app.ID, manifest); err != nil {
		// An app whose events never arrive is no use; keep the org on the app it had.
		if rerr := e.restoreApp(org, app.ID, prev); rerr != nil && !errors.Is(rerr, errNoChange) {
			e.log().Warn("slack app not restored", "org", org, "err", rerr)
		}
		if bring == "" {
			return SetupResult{}, pool.Errorf("slack", "made the Slack app %s, but could not send its events to this server (%s); delete it at %s and run setup again",
				app.ID, setupHint(err, base), configTokensPage)
		}
		return SetupResult{}, pool.Errorf("slack", "could not send the app %s's events to this server (%s)", app.ID, setupHint(err, base))
	}
	link, perr := e.installURL(org, by)
	if perr != nil {
		return SetupResult{}, perr
	}
	icon := bring == "" && e.giveDefaultIcon(ctx, org, token, app.ID)
	e.log().Info("slack app set up", "org", org, "app", app.ID, "brought", bring != "", "by", by)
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
		e.log().Warn("slack app made without the default icon", "org", org, "app", app, "err", err)
		return false
	}
	return true
}

// SetupForm implements extension.Former: an owner gives the org its own app from the dashboard, with the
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

func setupCommand(env extensions.CLI) *cobra.Command {
	var name, refresh, oldToken string
	var again, noOpen bool
	var brought broughtApp
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Connect the org to Slack, or finish connecting it",
		Long: "The org's one Slack setup. You generate an app configuration token at https://api.slack.com/apps and\n" +
			"paste its refresh token; the server keeps it (sealed, renewed before it expires) and makes every Slack\n" +
			"app the org has with it: the org's own app, which this makes (--name) or takes from one you already\n" +
			"have (--app), and each persistent agent's bot (`cdrop agent slack`). Then it opens Slack to install the app.\n\n" +
			"Run again, it does what is left: it installs an app that was made and never approved, and otherwise takes\n" +
			"a fresh token for the app the org keeps, as when the server says Slack no longer takes the one it has.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if oldToken != "" {
				return errors.New("setup takes the configuration token's refresh token now: pass it with --refresh")
			}
			c, m, err := env.Client(cmd)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			out, errOut := cmd.OutOrStdout(), cmd.ErrOrStderr()
			var before Status
			if err := c.Post(ctx, "slack/status", struct{}{}, &before); err != nil {
				return err
			}
			keep := before.AppID != "" && !again && brought.app == ""
			uninstalled := !before.Installed || before.InstalledAppID != before.AppID
			if keep && before.BotsReady && uninstalled && refresh == "" {
				// The app is made and the server has its token: approving it in Slack is all that is left.
				return installApp(cmd, c, m, before, !noOpen)
			}
			// With something left to ask and a terminal to ask on, it asks on pages.
			asks := refresh == "" || (brought.app != "" && (brought.clientID == "" || brought.clientSecret == "" || brought.signingSecret == ""))
			if env.Wizard != nil && asks {
				if w := env.Wizard(cmd, "Slack for "+m.Org); w != nil {
					req := SetupRequest{Refresh: refresh, Name: name, New: again, App: strings.TrimSpace(brought.app),
						ClientID: brought.clientID, ClientSecret: brought.clientSecret, SigningSecret: brought.signingSecret}
					return setupPages(cmd, w, c, m, before, req, keep, !noOpen)
				}
			}
			in := bufio.NewReader(cmd.InOrStdin())
			interactive := refresh == "" && extensions.StdinIsTerminal(cmd)
			if refresh == "" && !interactive {
				return errors.New("pass the configuration token's refresh token with --refresh, or run this in a terminal")
			}
			if keep {
				fmt.Fprintf(errOut, "Org %s keeps its Slack app %q; this gives the server a fresh configuration token.\n", m.Org, before.AppName)
			} else if name == "" && brought.app == "" && interactive {
				fmt.Fprintf(errOut, "Name the app in Slack [%s]: ", DefaultAppName)
				name, _ = in.ReadString('\n')
			}
			if refresh == "" {
				fmt.Fprintf(errOut, "\nSlack makes apps from a configuration token only you can create:\n"+
					"  1. At %s, under \"Your App Configuration Tokens\", choose Generate Token.\n"+
					"  2. Pick the workspace to connect, then copy the Refresh Token (xoxe-…).\n"+
					"The server keeps it to make and remove the org's Slack apps, and renews it itself.\n", configTokensPage)
				if !noOpen {
					_ = extensions.OpenBrowser(configTokensPage)
				}
				if refresh, err = extensions.ReadSecret(cmd, in, "Paste the refresh token: "); err != nil {
					return err
				}
			}
			req := SetupRequest{Refresh: refresh, Name: name, New: again}
			if err := brought.fill(cmd, &req.App, &req.ClientID, &req.ClientSecret, &req.SigningSecret); err != nil {
				return err
			}
			var made SetupResult
			if err := c.Post(ctx, "slack/setup", req, &made); err != nil {
				return err
			}
			if made.Kept {
				fmt.Fprintf(out, "Slack is set up for org %s: its app %q, and a configuration token the server renews.\n", m.Org, made.Name)
				if !before.Installed || before.InstalledAppID != made.AppID {
					return installApp(cmd, c, m, before, !noOpen)
				}
				return nil
			}
			verb := "Created"
			if req.App != "" {
				verb = "Connected"
			}
			fmt.Fprintf(errOut, "\n%s the Slack app %q. Approve installing it in your browser:\n", verb, made.Name)
			extensions.ShowLink(cmd, made.InstallURL, !noOpen)
			st, err := waitForInstall(ctx, c, made.AppID, before.InstalledAt)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "Connected org %s to the Slack workspace %s as %q. Anyone there can now answer agents.\n", m.Org, st.Team, made.Name)
			if req.App == "" && !made.Icon {
				fmt.Fprintf(out, "Give the app a picture with Change Icon on the console's Slack page, or at %s → Display Information → App icon\n", made.SettingsURL)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "the app's name in Slack (default \""+DefaultAppName+"\")")
	cmd.Flags().StringVar(&refresh, "refresh", "", "the refresh token of a configuration token from https://api.slack.com/apps (default: asks)")
	cmd.Flags().StringVar(&oldToken, "token", "", "")
	_ = cmd.Flags().MarkHidden("token")
	cmd.Flags().BoolVar(&again, "new", false, "make a new app even though the org has one")
	cmd.Flags().BoolVar(&noOpen, "no-open", false, "print links without opening a browser")
	brought.flags(cmd)
	return cmd
}

// installApp has the org's app approved in its workspace: it opens Slack's page for that, and waits.
func installApp(cmd *cobra.Command, c pool.Client, m pool.Membership, before Status, open bool) error {
	var link struct{ URL string }
	if err := c.Post(cmd.Context(), "slack/install", struct{}{}, &link); err != nil {
		return err
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "Approve installing the org's Slack app %q in your browser (the link expires in 30 minutes):\n", before.AppName)
	extensions.ShowLink(cmd, link.URL, open)
	st, err := waitForInstall(cmd.Context(), c, before.AppID, before.InstalledAt)
	if err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Connected org %s to the Slack workspace %s as %q. Anyone there can now answer agents.\n", m.Org, st.Team, before.AppName)
	return nil
}

// waitForInstall waits until the org's app is installed later than since.
func waitForInstall(ctx context.Context, c pool.Client, appID string, since time.Time) (Status, error) {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	for {
		var st Status
		if err := c.Post(ctx, "slack/status", struct{}{}, &st); err == nil && st.Installed && st.InstalledAppID == appID && st.InstalledAt.After(since) {
			return st, nil
		}
		select {
		case <-ctx.Done():
			return Status{}, fmt.Errorf("timed out after %s waiting for the install; run `cdrop slack setup` to try again", connectTimeout)
		case <-time.After(connectEvery):
		}
	}
}
