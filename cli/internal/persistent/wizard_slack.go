package persistent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// The wizard's last pages: how people reach a new persistent agent on Slack. It asks once, and does the
// whole of what was picked from there: connecting the org's workspace, and giving the agent a bot of its
// own, with the one token Slack wants pasted for that. Each approval in Slack opens in the browser, and the
// page waits for it. The Slack extension speaks for persistent agents, so this package calls its routes by
// name rather than importing it.

// slackTokens is where a person makes the configuration token Slack's apps are made with.
const slackTokens = "https://api.slack.com/apps"

// slackWait is how long a page waits for an approval in Slack, and slackEvery how often it looks.
var (
	slackWait  = 5 * time.Minute
	slackEvery = 2 * time.Second
)

// openLink opens a page in the person's browser. A seam for tests.
var openLink = extensions.OpenBrowser

// slackStatus is the org's Slack as `slack/status` says it, as far as the wizard reads it.
type slackStatus struct {
	// Configured says there is an app to install: the org's own, or the server's shared one.
	Configured     bool   `json:"configured"`
	Installed      bool   `json:"installed"`
	InstalledAppID string `json:"installed_app_id"`
	// BotsReady says the server has the org's configuration token, so it can make agents' bots.
	BotsReady bool `json:"bots_ready"`
	// AppID is the org's own Slack app, where it has one: a new token then keeps it.
	AppID string `json:"app_id"`
}

// tokenLost reports the server's answer that Slack no longer takes the org's configuration token
// (slack.TokenLost, which this package cannot import): the org gives it another.
func tokenLost(err error) bool {
	var perr *pool.Error
	return errors.As(err, &perr) && perr.Code == "slack_token"
}

// approval shows where an owner approves a change, on a working page.
func approval(say func(...string)) func(string, pool.Approval) {
	return func(_ string, a pool.Approval) {
		say("An owner has to approve this. The page is open in your browser, or open it yourself:", "  "+a.URL, "It shows the code "+a.Code+".")
		_ = openLink(a.URL)
	}
}

// until waits for done, looking every slackEvery, for as long as slackWait.
func until(ctx context.Context, done func(context.Context) bool) error {
	ctx, cancel := context.WithTimeout(ctx, slackWait)
	defer cancel()
	for !done(ctx) {
		select {
		case <-ctx.Done():
			return errors.New("it was not approved in time")
		case <-time.After(slackEvery):
		}
	}
	return nil
}

// slackSetup is one run of the Slack pages. It keeps what is left to do should it stop part way: the
// command that finishes it, and the approval that was open.
type slackSetup struct {
	w    extensions.Wizard
	c    pool.Client
	name string
	// finish is the commands that do what is still undone, in order; link is the approval in Slack that was
	// waited on, good for 30 minutes.
	finish []string
	link   string
}

// give is the command that gives the agent a bot of its own.
func (s *slackSetup) give() string {
	return fmt.Sprintf("cdrop slack bots create %s --persistent %s", s.name, s.name)
}

// commands sets a few commands out for a note, each on a line of its own to copy.
func commands(lines ...string) string {
	return "  " + strings.Join(lines, "\n  ")
}

// maxAppName is the longest app name Slack accepts (slack.MaxAppName, which this package cannot import).
const maxAppName = 35

// appName is the name suggested for an org's own Slack app: the org's, so it is told apart from any other
// app in the workspace, the server's shared one included. An org whose name makes it too long for Slack
// is offered a plain one.
func appName(org string) string {
	if org == "" {
		return "Drop"
	}
	if name := strings.ToUpper(org[:1]) + org[1:] + " Agents"; len([]rune(name)) <= maxAppName {
		return name
	}
	return "Drop"
}

// appNamed checks a name for the org's app before the token is asked for: the server refuses a long one
// only after the token is pasted.
func appNamed(v string) error {
	if n := len([]rune(strings.TrimSpace(v))); n == 0 || n > maxAppName {
		return fmt.Errorf("a name of at most %d characters is needed", maxAppName)
	}
	return nil
}

// approve opens an install link and waits until Slack has the app.
func (s *slackSetup) approve(ctx context.Context, say func(...string), what, link string, installed func(context.Context) bool) error {
	s.link = link
	say("Approve "+what+" in Slack. The page is open in your browser, or open it yourself:", "  "+link)
	_ = openLink(link)
	if err := until(ctx, installed); err != nil {
		return err
	}
	s.link = ""
	return nil
}

// connect installs the app the org has in its workspace: its own, or the server's shared one.
func (s *slackSetup) connect() error {
	s.finish = []string{"cdrop slack install"}
	return s.w.Work("Connecting Slack", func(ctx context.Context, say func(...string)) error {
		c := s.c
		c.AskOwner = approval(say)
		var out struct {
			URL string `json:"url"`
		}
		if err := c.Post(ctx, "slack/install", struct{}{}, &out); err != nil {
			return err
		}
		return s.approve(ctx, say, "the app", out.URL, func(ctx context.Context) bool {
			var st slackStatus
			return c.Post(ctx, "slack/status", struct{}{}, &st) == nil && st.Installed
		})
	})
}

// ownApp gives the org its own Slack app, which agents' bots are made with: it asks for the token Slack
// makes apps with, and has the app installed. An org that has its app keeps it, and only the token is
// asked for; lost says the server had one that Slack no longer takes.
func (s *slackSetup) ownApp(keeps, lost bool) error {
	s.finish = []string{"cdrop slack setup", s.give()}
	const named = "Name the Org's Slack App"
	name, title := "", "Giving the Server the Token"
	if !keeps {
		var err error
		if name, err = s.w.Ask(named, "What people see the org's app as in Slack. Each agent's bot has a name of its own.", appName(s.c.Org), appNamed); err != nil {
			return err
		}
		title = "Making the Org's Slack App"
	}
	_ = openLink(slackTokens)
	const token = "Slack Configuration Token"
	about := "Slack lets an app be made only with a token from your workspace, so a bot of its own takes one, once for the org. "
	if lost {
		about = "Slack no longer takes the token the server had for the org, so it needs a new one to make this bot. The org's app and its other bots are as they were. "
	}
	refresh, err := s.w.Secret(token,
		about+
			"At api.slack.com/apps, which is open in your browser, choose Generate Token under Your App Configuration Tokens, pick your workspace, and paste the Refresh Token here. "+
			"The server keeps it sealed and renews it itself.",
		func(v string) error {
			switch v = strings.TrimSpace(v); {
			case v == "":
				return errors.New("the refresh token is needed")
			case !strings.HasPrefix(v, "xoxe-"):
				return errors.New("that is not the Refresh Token, which starts with xoxe- and is under the access token")
			}
			return nil
		})
	if err != nil {
		return err
	}
	s.w.Forget(named, token)
	return s.w.Work(title, func(ctx context.Context, say func(...string)) error {
		c := s.c
		c.AskOwner = approval(say)
		var made struct {
			AppID      string `json:"app_id"`
			Kept       bool   `json:"kept"`
			InstallURL string `json:"install_url"`
		}
		if err := c.Post(ctx, "slack/setup", map[string]string{"refresh_token": strings.TrimSpace(refresh), "name": strings.TrimSpace(name)}, &made); err != nil {
			return err
		}
		// The app is made: what is left is installing it, and the bot.
		s.finish = []string{"cdrop slack install", s.give()}
		if made.Kept || made.InstallURL == "" {
			return nil
		}
		return s.approve(ctx, say, "the org's app", made.InstallURL, func(ctx context.Context) bool {
			var st slackStatus
			return c.Post(ctx, "slack/status", struct{}{}, &st) == nil && st.Installed && st.InstalledAppID == made.AppID
		})
	})
}

// ownBot makes the agent's own Slack bot, named for it, and has it installed.
func (s *slackSetup) ownBot() error {
	s.finish = []string{s.give()}
	return s.w.Work("Making @"+s.name+" on Slack", func(ctx context.Context, say func(...string)) error {
		c := s.c
		var out struct{ Bots []bot }
		if err := c.Post(ctx, "slack/bots", map[string]string{"op": "create", "name": s.name, "persistent": s.name}, &out); err != nil {
			return err
		}
		if len(out.Bots) == 0 {
			return errors.New("the server made no bot")
		}
		b := out.Bots[0]
		// The bot is made: making it again is refused, so what is left is installing it.
		s.finish = []string{"cdrop slack bots install " + b.Name}
		if b.Installed {
			return nil
		}
		return s.approve(ctx, say, "@"+b.Name, b.InstallURL, func(ctx context.Context) bool {
			var now struct{ Bots []bot }
			if c.Post(ctx, "slack/bots", map[string]string{"op": "list"}, &now) != nil {
				return false
			}
			for _, have := range now.Bots {
				if have.AppID == b.AppID && have.Installed {
					return true
				}
			}
			return false
		})
	})
}

// slackPages asks how people reach the agent on Slack, and sets that up. The agent is made by now, so
// nothing here fails the command: what was not finished is left as a note saying how to finish it.
func slackPages(ctx context.Context, w extensions.Wizard, c pool.Client, name string) {
	var st slackStatus
	if c.Post(ctx, "slack/status", struct{}{}, &st) != nil {
		return // a server with no Slack
	}
	s := &slackSetup{w: w, c: c, name: name}
	const (
		asApp = iota
		connect
		bot
		later
	)
	type option struct {
		label string
		kind  int
	}
	own := option{"Its own bot, @" + name, bot}
	if !st.BotsReady {
		own.label += "  (takes a token from Slack, once for the org)"
	}
	var options []option
	switch {
	case st.BotsReady && st.Installed:
		options = []option{own, {"As the org's app, which is connected", asApp}}
	case st.BotsReady:
		options = []option{own}
	case st.Installed:
		options = []option{{"As the org's app, which is connected", asApp}, own}
	case st.Configured:
		options = []option{{"As the org's app: connect Slack with one click", connect}, own}
	default:
		options = []option{own}
	}
	options = append(options, option{"Not on Slack for now", later})
	labels := make([]string, len(options))
	for i, o := range options {
		labels[i] = o.label
	}
	const asked = "How Do People Reach It on Slack?"
	kind := later // leaving the page is not for now
	if i, err := w.Choose(asked, "They DM it or @mention it, and it answers there.", labels, 0); err == nil {
		kind = options[i].kind
	}
	answers := "On Slack, people DM the org's app or @mention it, and " + name + " answers."
	ownLater := "For a bot of its own, @" + name + ":\n" + commands("cdrop slack setup", s.give())
	var err error
	switch kind {
	case asApp:
		settled(w, "Slack", "as the org's app", asked)
		w.Note("\n" + answers)
	case later:
		settled(w, "Slack", "not for now", asked)
		// A bot of its own takes the org's own app, which `slack setup` makes; the shared app answers for it
		// meanwhile, once the org is on it.
		switch {
		case st.BotsReady:
			w.Note("\nTo give it a bot of its own, @" + name + ":\n" + commands(s.give()))
		case st.Installed:
			w.Note("\n" + answers + "\n" + ownLater)
		case st.Configured:
			w.Note("\nTo put it on Slack, answering as the org's app:\n" + commands("cdrop slack install") + "\n" + ownLater)
		default:
			w.Note("\nTo put it on Slack, with a bot of its own:\n" + commands("cdrop slack setup", s.give()))
		}
	case connect:
		settled(w, "Slack", "as the org's app", asked)
		if err = s.connect(); err == nil {
			w.Note("\nSlack is connected. " + answers[len("On Slack, "):])
		}
	case bot:
		settled(w, "Slack", "its own bot, @"+name, asked)
		if !st.BotsReady {
			err = s.ownApp(st.AppID != "", false)
		}
		if err == nil {
			err = s.ownBot()
		}
		if tokenLost(err) {
			// The token the server had is no use to Slack any more: a new one, and the bot again.
			if err = s.ownApp(st.AppID != "", true); err == nil {
				err = s.ownBot()
			}
		}
		if err == nil {
			w.Note("\nOn Slack, people @mention or DM @" + name + ".")
		}
	}
	if err != nil {
		reason := why(err)
		if errors.Is(err, extensions.ErrAborted) {
			reason = "you left before it was done"
		}
		note := "\nSlack is not finished: " + reason + ".\n" + name + " is made all the same. To finish Slack:\n" + commands(s.finish...)
		if s.link != "" {
			note += "\nThe approval that was open, good for 30 minutes:\n  " + s.link
		}
		w.Note(note)
	}
}
