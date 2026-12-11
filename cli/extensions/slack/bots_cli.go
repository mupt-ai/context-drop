package slack

import (
	"bufio"
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/internal/extensions"
)

// botsCommand is `cdrop slack bots`: agents' own Slack apps.
func botsCommand(env extensions.CLI) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "bots",
		Short: "Give agents their own Slack apps, which people can @mention, DM, and invite",
		Long: "A persistent agent's bot is made, installed, renamed, and removed with `cdrop agent slack NAME`. These\n" +
			"commands are for the rest: a bot for an agent session on someone's machine, and archiving a bot or\n" +
			"pointing it at another agent.\n\n" +
			"Each bot is a Slack app of its own, bound to one agent. The server makes, renames, and deletes bots'\n" +
			"apps with the configuration token `cdrop slack setup` gave it. Each new bot is installed with one\n" +
			"click in Slack (Slack lets only its partners skip that). `create --app` uses an app you already have.",
	}
	do := func(cmd *cobra.Command, req BotsRequest) (BotsResult, error) {
		c, _, err := env.Client(cmd)
		if err != nil {
			return BotsResult{}, err
		}
		var out BotsResult
		err = c.Post(cmd.Context(), "slack/bots", req, &out)
		return out, err
	}
	caller := func(cmd *cobra.Command, agent string) string {
		if agent == "" && env.Agent != nil {
			return env.Agent(cmd.Context())
		}
		return agent
	}
	var noOpen, deleteApp bool
	var agent, persistentName string
	var brought broughtApp

	create := &cobra.Command{
		Use:   "create [NAME]",
		Short: "Make a bot for an agent (default: the agent running this) and install it",
		Long:  "NAME is the bot's name in Slack. For a persistent agent (--persistent) it is the agent's own name unless you give another.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// A persistent agent's bot has its name: nobody should have to say it twice.
			name := persistentName
			if len(args) == 1 {
				name = args[0]
			}
			if name == "" {
				return errors.New("name the bot: `cdrop slack bots create NAME`")
			}
			req := BotsRequest{Op: "create", Name: name, Agent: caller(cmd, agent), Persistent: persistentName}
			if err := brought.fill(cmd, &req.App, &req.ClientID, &req.ClientSecret, &req.SigningSecret); err != nil {
				return err
			}
			out, err := do(cmd, req)
			if err != nil {
				return err
			}
			b := out.Bots[0]
			fmt.Fprintf(cmd.ErrOrStderr(), "Made the Slack app %q (%s) for %s.\n", b.Name, b.AppID, orNone(b.Agent))
			if b.Managed != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "Managed install: %s\n", b.Managed)
			}
			if !b.Installed {
				fmt.Fprintln(cmd.ErrOrStderr(), "Approve installing it in Slack (the link expires in 30 minutes):")
				extensions.ShowLink(cmd, b.InstallURL, !noOpen)
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Give it a picture at %s → Display Information → App icon\n", b.SettingsURL)
			return nil
		},
	}
	create.Flags().StringVar(&agent, "agent", "", "the agent it speaks for: machine/session, or a session here")
	create.Flags().StringVar(&persistentName, "persistent", "", "a persistent agent it speaks for (see cdrop agent), instead of an agent session")
	create.Flags().BoolVar(&noOpen, "no-open", false, "print the install link without opening it")
	brought.flags(create)

	install := &cobra.Command{
		Use:   "install NAME",
		Short: "Install a bot in Slack again",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out, err := do(cmd, BotsRequest{Op: "install", Name: args[0]})
			if err != nil {
				return err
			}
			extensions.ShowLink(cmd, out.Bots[0].InstallURL, !noOpen)
			return nil
		},
	}
	install.Flags().BoolVar(&noOpen, "no-open", false, "print the link without opening it")

	simple := func(use, short, op string, n int, done string) *cobra.Command {
		c := &cobra.Command{
			Use:   use,
			Short: short,
			Args:  cobra.ExactArgs(n),
			RunE: func(cmd *cobra.Command, args []string) error {
				req := BotsRequest{Op: op, Name: args[0]}
				if n > 1 {
					req.NewName = args[1]
				}
				if op == "restart" {
					req.Agent, req.Persistent = caller(cmd, agent), persistentName
				}
				if _, err := do(cmd, req); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), done+"\n", args[0])
				return nil
			},
		}
		return c
	}
	restart := simple("restart NAME", "Bring a bot back, bound to an agent (default: the agent running this)", "restart", 1, "Restarted %s.")
	restart.Flags().StringVar(&agent, "agent", "", "the agent it speaks for: machine/session, or a session here")
	restart.Flags().StringVar(&persistentName, "persistent", "", "a persistent agent it speaks for")

	list := &cobra.Command{
		Use:   "list",
		Short: "The org's bots",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out, err := do(cmd, BotsRequest{Op: "list"})
			if err != nil {
				return err
			}
			if !out.Enabled {
				fmt.Fprintln(cmd.OutOrStdout(), "Agents get their own Slack bots only with the org's own Slack app: run `cdrop slack setup`, which makes it and shows where to get the token Slack asks for.")
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "NAME\tAPP\tAGENT\tSTATE")
			for _, b := range out.Bots {
				state := "installed"
				switch {
				case b.Archived:
					state = "archived"
				case !b.Installed:
					state = "not installed"
				case b.Outdated:
					state = "approve again: cdrop slack bots install " + b.Name
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", b.Name, b.AppID, orNone(b.Agent), state)
			}
			return tw.Flush()
		},
	}

	del := &cobra.Command{
		Use:   "delete NAME",
		Short: "Delete a bot and its Slack app (an app you brought is only disconnected, unless --delete-app)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := do(cmd, BotsRequest{Op: "delete", Name: args[0], DeleteApp: deleteApp}); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Deleted %s.\n", args[0])
			return nil
		},
	}
	del.Flags().BoolVar(&deleteApp, "delete-app", false, "also delete an app you brought from Slack")

	cmd.AddCommand(create, list, install, restart, del,
		simple("rename NAME NEW", "Rename a bot in Slack", "rename", 2, "Renamed %s."),
		simple("archive NAME", "Stop a bot delivering, keeping its app", "archive", 1, "Archived %s."))
	return cmd
}

func orNone(s string) string {
	if s == "" {
		return "(no agent)"
	}
	return s
}

// broughtApp is an app someone already has, given with --app, and its credentials, which are asked
// for when not given.
type broughtApp struct{ app, clientID, clientSecret, signingSecret string }

func (b *broughtApp) flags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&b.app, "app", "", "use a Slack app you already have (its app ID, A…) instead of making one")
	cmd.Flags().StringVar(&b.clientID, "client-id", "", "with --app: its client ID (default: asks)")
	cmd.Flags().StringVar(&b.clientSecret, "client-secret", "", "with --app: its client secret (default: asks)")
	cmd.Flags().StringVar(&b.signingSecret, "signing-secret", "", "with --app: its signing secret (default: asks)")
}

// fill sets the request's app fields, asking for what is missing. Slack has no API that returns an
// existing app's secrets, so they come from the app's Basic Information page.
func (b *broughtApp) fill(cmd *cobra.Command, app, clientID, clientSecret, signingSecret *string) error {
	if b.app == "" {
		return nil
	}
	*app = strings.TrimSpace(b.app)
	*clientID, *clientSecret, *signingSecret = b.clientID, b.clientSecret, b.signingSecret
	if *clientID != "" && *clientSecret != "" && *signingSecret != "" {
		return nil
	}
	if !extensions.StdinIsTerminal(cmd) {
		return errors.New("with --app, pass --client-id, --client-secret, and --signing-secret, or run this in a terminal")
	}
	in := bufio.NewReader(cmd.InOrStdin())
	fmt.Fprintf(cmd.ErrOrStderr(), "From https://api.slack.com/apps/%s/general (App Credentials):\n", *app)
	var err error
	if *clientID == "" {
		fmt.Fprint(cmd.ErrOrStderr(), "Client ID: ")
		line, _ := in.ReadString('\n')
		*clientID = strings.TrimSpace(line)
	}
	if *clientSecret == "" {
		if *clientSecret, err = extensions.ReadSecret(cmd, in, "Client secret: "); err != nil {
			return err
		}
	}
	if *signingSecret == "" {
		if *signingSecret, err = extensions.ReadSecret(cmd, in, "Signing secret: "); err != nil {
			return err
		}
	}
	return nil
}
