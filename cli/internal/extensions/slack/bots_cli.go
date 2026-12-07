package slack

import (
	"bufio"
	"errors"
	"fmt"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/internal/extensions"
)

// botsCommand is `cdrop slack bots`: agents' own Slack apps.
func botsCommand(env extensions.CLI) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "bots",
		Short: "Give agents their own Slack apps, which people can @mention, DM, and invite",
		Long: "Each bot is a Slack app of its own, bound to one agent. `enable` hands the server a configuration\n" +
			"token pair once; it makes, renames, and deletes bots' apps with it, renewing it before it expires.\n" +
			"Each new bot is installed with one click in Slack (Slack lets only its partners skip that).",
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
	var noOpen bool
	var agent, chiefName, token, refresh string

	enable := &cobra.Command{
		Use:   "enable",
		Short: "Let the server make bots, from a configuration token pair",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			in := bufio.NewReader(cmd.InOrStdin())
			var err error
			if token == "" || refresh == "" {
				if !extensions.StdinIsTerminal(cmd) {
					return errors.New("pass --token and --refresh, or run this in a terminal")
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "At %s, under \"Your App Configuration Tokens\", choose Generate Token for the org's workspace.\n", configTokensPage)
				if !noOpen {
					_ = extensions.OpenBrowser(configTokensPage)
				}
				if token, err = extensions.ReadSecret(cmd, in, "Access token (xoxe.xoxp-…): "); err != nil {
					return err
				}
				if refresh, err = extensions.ReadSecret(cmd, in, "Refresh token (xoxe-…): "); err != nil {
					return err
				}
			}
			out, err := do(cmd, BotsRequest{Op: "enable", Token: token, Refresh: refresh})
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Bots are enabled for workspace %s. `cdrop slack bots create NAME` makes one.\n", out.Team)
			return nil
		},
	}
	enable.Flags().StringVar(&token, "token", "", "the configuration access token (default: asks)")
	enable.Flags().StringVar(&refresh, "refresh", "", "its refresh token (default: asks)")
	enable.Flags().BoolVar(&noOpen, "no-open", false, "don't open a browser")

	create := &cobra.Command{
		Use:   "create NAME",
		Short: "Make a bot for an agent (default: the agent running this) and install it",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out, err := do(cmd, BotsRequest{Op: "create", Name: args[0], Agent: caller(cmd, agent), Chief: chiefName})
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
	create.Flags().StringVar(&chiefName, "chief", "", "a chief of staff it speaks for, instead of an agent session")
	create.Flags().BoolVar(&noOpen, "no-open", false, "print the install link without opening it")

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
					req.Agent, req.Chief = caller(cmd, agent), chiefName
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
	restart.Flags().StringVar(&chiefName, "chief", "", "a chief of staff it speaks for")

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
				fmt.Fprintln(cmd.OutOrStdout(), "Bots are not enabled; run `cdrop slack bots enable`.")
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
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", b.Name, b.AppID, orNone(b.Agent), state)
			}
			return tw.Flush()
		},
	}

	cmd.AddCommand(enable, create, list, install, restart,
		simple("rename NAME NEW", "Rename a bot in Slack", "rename", 2, "Renamed %s."),
		simple("archive NAME", "Stop a bot delivering, keeping its app", "archive", 1, "Archived %s."),
		simple("delete NAME", "Delete a bot and its Slack app", "delete", 1, "Deleted %s and its Slack app."))
	return cmd
}

func orNone(s string) string {
	if s == "" {
		return "(no agent)"
	}
	return s
}
