package slack

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// DefaultAppName is the app's name in Slack when the org picks none.
const DefaultAppName = "Context Drop"

// configTokensPage is where a person makes an app configuration token.
const configTokensPage = "https://api.slack.com/apps"

// SetupResult is what `slack setup` gets back: the org's new app and where to install it.
type SetupResult struct {
	AppID string `json:"app_id"`
	Name  string `json:"name"`
	// InstallURL is where a person approves installing the app into the workspace.
	InstallURL string `json:"install_url"`
	// SettingsURL is the app's settings page, where its picture is uploaded.
	SettingsURL string `json:"settings_url"`
}

// handleSetup makes the org its own Slack app from a person's app configuration token, which is used
// for this request only and never stored. The app is created first without events, so its signing
// secret is saved before Slack sends the first signed request to the events URL; then it is pointed at
// the server.
func (e *Ext) handleSetup(w http.ResponseWriter, r *http.Request, c extensions.Caller) {
	if !extensions.MachinesOnly(w, c) {
		return
	}
	var in struct {
		ConfigToken string `json:"config_token"`
		Name        string `json:"name"`
	}
	if !extensions.Decode(w, r, &in) {
		return
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = DefaultAppName
	}
	if n := len([]rune(name)); n > MaxAppName {
		extensions.WriteError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("Slack app names are at most %d characters; %q has %d", MaxAppName, name, n))
		return
	}
	token := strings.TrimSpace(in.ConfigToken)
	if !strings.HasPrefix(token, "xoxe") {
		extensions.WriteError(w, http.StatusBadRequest, "bad_request", "that is not an app configuration token; copy the access token (xoxe.xoxp-…) from "+configTokensPage)
		return
	}
	if !e.host.Approved(w, r, c, Name+".connect", "setup "+name) {
		return
	}
	base := strings.TrimRight(e.host.PublicURL(), "/")
	ctx := r.Context()
	app, err := CreateApp(ctx, e.API, token, Manifest(name, base, ""))
	if err != nil {
		extensions.WriteError(w, http.StatusBadGateway, "slack", setupHint(err, base))
		return
	}
	prev, err := e.saveApp(c.Org, c.Machine, name, app)
	if err != nil {
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	events := base + "/v1/slack/events/" + url.PathEscape(c.Org)
	if err := UpdateApp(ctx, e.API, token, app.ID, Manifest(name, base, events)); err != nil {
		// An app whose events never arrive is no use; keep the org on the app it had.
		if rerr := e.restoreApp(c.Org, app.ID, prev); rerr != nil && !errors.Is(rerr, errNoChange) {
			e.host.Log().Warn("slack app not restored", "org", c.Org, "err", rerr)
		}
		extensions.WriteError(w, http.StatusBadGateway, "slack",
			fmt.Sprintf("made the Slack app %s, but could not send its events to this server (%s); delete it at %s and run setup again",
				app.ID, setupHint(err, base), configTokensPage))
		return
	}
	link, perr := e.installURL(c.Org, c.Machine)
	if perr != nil {
		extensions.Fail(w, perr)
		return
	}
	e.host.Log().Info("slack app created", "org", c.Org, "app", app.ID, "by", c.Machine)
	extensions.WriteJSON(w, http.StatusOK, SetupResult{AppID: app.ID, Name: name, InstallURL: link,
		SettingsURL: "https://api.slack.com/apps/" + url.PathEscape(app.ID) + "/general"})
}

// setupHint explains the Slack errors a person can fix.
func setupHint(err error, base string) string {
	var se *Error
	if !errors.As(err, &se) {
		return err.Error()
	}
	switch se.Code {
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
	var name, token string
	var again, noOpen bool
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Make the org its own Slack app and install it",
		Long: "Creates a Slack app for this org from an app configuration token you generate at\n" +
			"https://api.slack.com/apps, then opens Slack to install it. The token is used once and not kept.\n" +
			"The app is your workspace's own, so you choose its name (--name) and picture.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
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
			if before.AppID != "" && !again {
				return fmt.Errorf("org %s already has its Slack app %q (%s); `context-drop slack install` installs it again, and `slack setup --new` makes another",
					m.Org, before.AppName, before.AppID)
			}
			in := bufio.NewReader(cmd.InOrStdin())
			interactive := token == "" && stdinIsTerminal(cmd)
			if token == "" && !interactive {
				return errors.New("pass the app configuration token with --token, or run this in a terminal")
			}
			if name == "" && interactive {
				fmt.Fprintf(errOut, "Name the app in Slack [%s]: ", DefaultAppName)
				name, _ = in.ReadString('\n')
			}
			if token == "" {
				fmt.Fprintf(errOut, "\nSlack makes apps from a configuration token only you can create:\n"+
					"  1. At %s, under \"Your App Configuration Tokens\", choose Generate Token.\n"+
					"  2. Pick the workspace to connect, then copy the access token (xoxe.xoxp-…).\n", configTokensPage)
				if !noOpen {
					_ = extensions.OpenBrowser(configTokensPage)
				}
				if token, err = readSecret(cmd, in, "Paste the access token: "); err != nil {
					return err
				}
			}
			var made SetupResult
			if err := c.Post(ctx, "slack/setup", map[string]string{"config_token": token, "name": name}, &made); err != nil {
				return err
			}
			fmt.Fprintf(errOut, "\nCreated the Slack app %q. Approve installing it in your browser:\n", made.Name)
			fmt.Fprintln(out, made.InstallURL)
			if !noOpen {
				if err := extensions.OpenBrowser(made.InstallURL); err != nil {
					fmt.Fprintf(errOut, "Open the link above yourself: %v\n", err)
				}
			}
			st, err := waitForInstall(ctx, c, made.AppID, before.InstalledAt)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "Connected org %s to the Slack workspace %s as %q. Anyone there can now answer agents.\n", m.Org, st.Team, made.Name)
			fmt.Fprintf(out, "Give the app a picture (Slack takes it only by hand): %s → Display Information → App icon\n", made.SettingsURL)
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "the app's name in Slack (default \""+DefaultAppName+"\")")
	cmd.Flags().StringVar(&token, "token", "", "an app configuration token from https://api.slack.com/apps (default: asks)")
	cmd.Flags().BoolVar(&again, "new", false, "make a new app even though the org has one")
	cmd.Flags().BoolVar(&noOpen, "no-open", false, "print links without opening a browser")
	return cmd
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
			return Status{}, fmt.Errorf("timed out after %s waiting for the install; run `context-drop slack install` to try again", connectTimeout)
		case <-time.After(connectEvery):
		}
	}
}

func stdinIsTerminal(cmd *cobra.Command) bool {
	f, ok := cmd.InOrStdin().(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

// readSecret reads a line without echoing it when stdin is a terminal.
func readSecret(cmd *cobra.Command, in *bufio.Reader, prompt string) (string, error) {
	fmt.Fprint(cmd.ErrOrStderr(), prompt)
	if f, ok := cmd.InOrStdin().(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		b, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(cmd.ErrOrStderr())
		return strings.TrimSpace(string(b)), err
	}
	s, err := in.ReadString('\n')
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return strings.TrimSpace(s), err
}
