package persistent

import (
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/internal/extensions"
)

// slackCommand is `cdrop agent slack NAME`: a persistent agent's own Slack bot, from the one command.
// The bot is the Slack extension's (`cdrop slack bots`), which speaks for persistent agents; this is the
// part of it a persistent agent needs, under the agent's name.
func slackCommand(env extensions.CLI) *cobra.Command {
	var as, rename string
	var remove, noOpen bool
	cmd := &cobra.Command{
		Use:   "slack NAME",
		Short: "Give a persistent agent its own Slack bot, or finish, rename, or remove the one it has",
		Long: "People reach a persistent agent on Slack by @mentioning or DMing its own bot, which has its name.\n" +
			"`cdrop agent create` makes the bot; this does it for an agent that has none, and does what is left for\n" +
			"one whose bot was made and never approved in Slack: it opens the page to approve it. --rename changes\n" +
			"the bot's name in Slack, and --remove deletes the bot, leaving the agent.\n\n" +
			"A bot is a Slack app of its own, which the server makes with the token `cdrop slack setup` took.",
		Example: "  cdrop agent slack ops                 # give ops its bot, @ops, or finish installing it\n" +
			"  cdrop agent slack ops --as Operations # with another name in Slack\n" +
			"  cdrop agent slack ops --rename Ops2\n" +
			"  cdrop agent slack ops --remove",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if remove && (rename != "" || as != "") || rename != "" && as != "" {
				return fmt.Errorf("use one of --as, --rename, and --remove")
			}
			c, m, err := env.Client(cmd)
			if err != nil {
				return err
			}
			ctx, out := cmd.Context(), cmd.OutOrStdout()
			var l List
			if err := c.Post(ctx, "agents/list", struct{}{}, &l); err != nil {
				return err
			}
			at := slices.IndexFunc(l.Agents, func(a Status) bool { return a.Name == name })
			if at < 0 {
				return fmt.Errorf("org %s has no persistent agent named %s; `cdrop agent list` shows them", m.Org, name)
			}
			var have struct{ Bots []bot }
			if err := c.Post(ctx, "slack/bots", map[string]string{"op": "list"}, &have); err != nil {
				return err
			}
			agent := l.Agents[at].Agent
			i := slices.IndexFunc(have.Bots, func(b bot) bool { return b.Agent == agent })
			// An agent has one bot from here; `cdrop slack bots` can have given it more.
			var all []string
			for _, b := range have.Bots {
				if b.Agent == agent {
					all = append(all, b.Name)
				}
			}
			if len(all) > 1 && !remove {
				return fmt.Errorf("%s has %d Slack bots (@%s): `cdrop slack bots` renames, installs, or deletes one by its name, and `cdrop agent slack %s --remove` deletes them all",
					name, len(all), strings.Join(all, ", @"), name)
			}
			switch {
			case remove && i < 0:
				fmt.Fprintf(out, "%s has no Slack bot.\n", name)
				return nil
			case remove:
				// Every bot it has: one left would go on taking what people say to it.
				for _, bot := range all {
					if err := c.Post(ctx, "slack/bots", map[string]string{"op": "delete", "name": bot}, nil); err != nil {
						return fmt.Errorf("%s still has its Slack bot @%s: %w", name, bot, err)
					}
					fmt.Fprintf(out, "Deleted %s's Slack bot @%s.\n", name, bot)
				}
				return nil
			case as != "" && i >= 0:
				return fmt.Errorf("%s has a Slack bot, @%s; `cdrop agent slack %s --rename %q` renames it", name, have.Bots[i].Name, name, as)
			case rename != "" && i < 0:
				return fmt.Errorf("%s has no Slack bot to rename; `cdrop agent slack %s --as %q` makes one", name, name, rename)
			case rename != "":
				if err := c.Post(ctx, "slack/bots", map[string]string{"op": "rename", "name": have.Bots[i].Name, "new_name": rename}, nil); err != nil {
					return err
				}
				fmt.Fprintf(out, "%s's Slack bot is now @%s.\n", name, rename)
				return nil
			}
			var b bot
			if i >= 0 {
				// Made already: what is left, if anything, is bringing it back from being archived, which
				// stops it delivering, and approving it in Slack.
				if b = have.Bots[i]; b.Archived {
					if err := c.Post(ctx, "slack/bots", map[string]string{"op": "restart", "name": b.Name, "persistent": name}, nil); err != nil {
						return err
					}
					fmt.Fprintf(out, "@%s was archived, and delivers to %s again.\n", b.Name, name)
				}
				if b.Installed && !b.Outdated {
					fmt.Fprintf(out, "%s is on Slack as @%s: people @mention or DM it.\n", name, b.Name)
					return nil
				}
				var again struct{ Bots []bot }
				if err := c.Post(ctx, "slack/bots", map[string]string{"op": "install", "name": b.Name}, &again); err != nil {
					return err
				}
				if b = again.Bots[0]; b.Installed {
					fmt.Fprintf(cmd.ErrOrStderr(), "Approve @%s again in Slack, so it can open the images people send %s (the link expires in 30 minutes):\n", b.Name, name)
					extensions.ShowLink(cmd, b.InstallURL, !noOpen)
					return nil
				}
			} else {
				var made struct{ Bots []bot }
				if err := c.Post(ctx, "slack/bots", map[string]string{"op": "create", "name": firstOf(as, name), "persistent": name}, &made); err != nil {
					if tokenLost(err) {
						return fmt.Errorf("%w. Then run `cdrop agent slack %s` again", err, name)
					}
					return err
				}
				if len(made.Bots) == 0 {
					return fmt.Errorf("the server made no bot")
				}
				if b = made.Bots[0]; b.Installed {
					fmt.Fprintf(out, "%s is on Slack as @%s: people @mention or DM it.\n", name, b.Name)
					return nil
				}
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Approve @%s in Slack (the link expires in 30 minutes):\n", b.Name)
			extensions.ShowLink(cmd, b.InstallURL, !noOpen)
			return nil
		},
	}
	cmd.Flags().StringVar(&as, "as", "", "the bot's name in Slack, for a new bot (default: the agent's name)")
	cmd.Flags().StringVar(&rename, "rename", "", "rename the bot it has in Slack")
	cmd.Flags().BoolVar(&remove, "remove", false, "delete its Slack bot, leaving the agent")
	cmd.Flags().BoolVar(&noOpen, "no-open", false, "print the link without opening it")
	return cmd
}
