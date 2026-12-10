package slack

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// `cdrop slack setup` at a terminal, with something left to ask: the same pages `cdrop setup` and
// `cdrop agent create` ask on, one question each, in place of prompts printed down the screen. A setup
// whose flags say everything asks nothing, and prints what it did.

// openLink opens a page in the person's browser. A seam for tests.
var openLink = extensions.OpenBrowser

// tokenPage is what the configuration token's page says: where the token is made, and which of its two
// halves to paste. opened says the page was opened in the browser.
func tokenPage(opened bool) string {
	where := "At https://api.slack.com/apps"
	if opened {
		where = "At api.slack.com/apps, which is open in your browser"
	}
	return "Slack lets an app be made only with a token from your workspace. " + where +
		", choose Generate Token under Your App Configuration Tokens, pick your workspace, and paste the Refresh Token here. " +
		"The server keeps it sealed, renews it itself, and makes the org's app and each agent's bot with it."
}

func given(what string) func(string) error {
	return func(v string) error {
		if strings.TrimSpace(v) == "" {
			return errors.New(what + " is needed")
		}
		return nil
	}
}

// setupPages asks for what `slack setup` was not given, does the setup, and waits for the app to be
// approved in Slack. req holds what the flags gave; keep says the org keeps the app it has, and this only
// gives the server a fresh token.
func setupPages(cmd *cobra.Command, w extensions.Wizard, c pool.Client, m pool.Membership, before Status, req SetupRequest, keep, open bool) error {
	defer w.Close()
	var err error
	switch {
	case req.App != "":
		// Slack has no API that returns an existing app's secrets: they come from its Basic Information page.
		from := fmt.Sprintf("From the app's Basic Information page, under App Credentials: https://api.slack.com/apps/%s/general", req.App)
		if req.ClientID == "" {
			if req.ClientID, err = w.Ask("Client ID", from, "", given("the client ID")); err != nil {
				return err
			}
		}
		if req.ClientSecret == "" {
			if req.ClientSecret, err = w.Secret("Client Secret", from, given("the client secret")); err != nil {
				return err
			}
		}
		if req.SigningSecret == "" {
			if req.SigningSecret, err = w.Secret("Signing Secret", from, given("the signing secret")); err != nil {
				return err
			}
		}
		w.Forget("Client ID", "Client Secret", "Signing Secret")
		w.Done("App", req.App+", which you have")
	case keep:
		w.Done("App", before.AppName+", which the org keeps")
	default:
		const named = "Name the Org's Slack App"
		if req.Name == "" {
			if req.Name, err = w.Ask(named, "What people see the org's app as in Slack. Each agent's bot has a name of its own.", DefaultAppName, func(v string) error {
				if n := len([]rune(strings.TrimSpace(v))); n == 0 || n > MaxAppName {
					return fmt.Errorf("a name of at most %d characters is needed", MaxAppName)
				}
				return nil
			}); err != nil {
				return err
			}
		}
		req.Name = strings.TrimSpace(req.Name)
		w.Forget(named)
		w.Done("App", req.Name)
	}
	if req.Refresh == "" {
		if open {
			_ = openLink(configTokensPage)
		}
		const token = "Slack Configuration Token"
		if req.Refresh, err = w.Secret(token, tokenPage(open), func(v string) error {
			switch v = strings.TrimSpace(v); {
			case v == "":
				return errors.New("the refresh token is needed")
			case !strings.HasPrefix(v, "xoxe-"):
				return errors.New("that is not the Refresh Token, which starts with xoxe- and is under the access token")
			}
			return nil
		}); err != nil {
			return err
		}
		req.Refresh = strings.TrimSpace(req.Refresh)
		w.Forget(token)
	}
	title := "Making the Org's Slack App"
	switch {
	case keep:
		title = "Giving the Server the Token"
	case req.App != "":
		title = "Connecting the App"
	}
	var made SetupResult
	var st Status
	link := ""
	err = w.Work(title, func(ctx context.Context, say func(...string)) error {
		c := c
		c.AskOwner = func(_ string, a pool.Approval) {
			say("An owner has to approve this. The page is open in your browser, or open it yourself:", "  "+a.URL, "It shows the code "+a.Code+".")
			if open {
				_ = openLink(a.URL)
			}
		}
		if err := c.Post(ctx, "slack/setup", req, &made); err != nil {
			return err
		}
		// An app the org keeps may never have been approved in its workspace: that is what is left.
		installed := before.Installed && before.InstalledAppID == made.AppID
		switch {
		case made.Kept && installed:
			return nil
		case made.Kept:
			var again struct{ URL string }
			if err := c.Post(ctx, "slack/install", struct{}{}, &again); err != nil {
				return err
			}
			link = again.URL
		default:
			link = made.InstallURL
		}
		say("Approve the app in Slack. The page is open in your browser, or open it yourself:", "  "+link)
		if open {
			_ = openLink(link)
		}
		var err error
		if st, err = waitForInstall(ctx, c, made.AppID, before.InstalledAt); err != nil {
			return err
		}
		link = ""
		return nil
	})
	switch {
	case err != nil && link != "":
		// The app is made and waits to be approved: say how to finish, whatever stopped the wait.
		w.Note("\nThe app is made, and not installed yet. Approve it in Slack (the link is good for 30 minutes):\n  " + link + "\nOr get a new link with:\n  cdrop slack setup")
		if errors.Is(err, extensions.ErrAborted) {
			return nil
		}
		return err
	case err != nil:
		return err
	case made.Kept:
		w.Note(fmt.Sprintf("\nSlack is set up for org %s: its app %q, and a configuration token the server renews.", m.Org, made.Name))
		if st.Installed {
			w.Note(fmt.Sprintf("It is on the Slack workspace %s now. Anyone there can answer agents.", st.Team))
		}
		return nil
	}
	w.Note(fmt.Sprintf("\nOrg %s is on the Slack workspace %s as %q. Anyone there can now answer agents.", m.Org, st.Team, made.Name))
	if req.App == "" && !made.Icon {
		w.Note("Give the app a picture with Change Icon on the console's Slack page, or under Display Information:\n  " + made.SettingsURL)
	}
	w.Note("Give a persistent agent a bot of its own with:\n  cdrop agent slack NAME")
	return nil
}
