package slack

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// Send posts a message to people on the org's Slack from the CLI. When an agent sends it, replies in
// the thread (or DM) come back to that agent as prompts; wait also prints the first replies here.
func Send(cmd *cobra.Command, env extensions.CLI, target, text, from string, wait bool, timeout time.Duration) error {
	c, _, err := env.Client(cmd)
	if err != nil {
		return err
	}
	out, err := c.Send(cmd.Context(), pool.SendRequest{To: target, Text: text, From: from, Agent: env.Agent(cmd.Context())})
	if err != nil {
		return err
	}
	if len(out.Results) == 0 {
		return errors.New("Slack returned no result")
	}
	ref := out.Results[0].ID
	fmt.Fprintf(cmd.ErrOrStderr(), "sent to %s via slack\n", ref)
	fmt.Fprintln(cmd.OutOrStdout(), ref)
	if !wait {
		return nil
	}
	// Replies are the messages after ours, by Slack's own clock rather than this machine's.
	since := out.Results[0].TS
	if since == "" {
		_, since, _ = strings.Cut(strings.TrimPrefix(ref, "slack:"), "/")
	}
	return waitForReply(cmd, c, ref, since, timeout)
}

// waitEvery is how often waitForReply reads Slack.
var waitEvery = 3 * time.Second

// waitForReply reads a thread (and, for a DM, the DM itself) until a person replies, and prints the replies.
func waitForReply(cmd *cobra.Command, c pool.Client, ref, since string, timeout time.Duration) error {
	targets := []string{ref}
	if ch, _, _ := strings.Cut(strings.TrimPrefix(ref, "slack:"), "/"); strings.HasPrefix(ch, "D") {
		targets = append(targets, "slack:"+ch)
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
	defer cancel()
	for {
		seen := map[string]bool{}
		var replies []pool.SlackMessage
		for _, t := range targets {
			res, err := c.SlackRead(ctx, pool.SlackReadRequest{Target: t, Oldest: since})
			if err != nil {
				continue
			}
			for _, msg := range res.Messages {
				if !msg.Bot && !seen[msg.TS] && after(msg.TS, since) {
					seen[msg.TS] = true
					replies = append(replies, msg)
				}
			}
		}
		if len(replies) > 0 {
			printMessages(cmd, replies)
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out after %s waiting for a reply on %s", timeout, ref)
		case <-time.After(waitEvery):
		}
	}
}

// after reports whether Slack timestamp ts is later than since; an empty since accepts everything.
func after(ts, since string) bool {
	if since == "" {
		return true
	}
	a, errA := strconv.ParseFloat(ts, 64)
	b, errB := strconv.ParseFloat(since, 64)
	if errA != nil || errB != nil {
		return ts > since
	}
	return a > b
}

func printMessages(cmd *cobra.Command, msgs []pool.SlackMessage) {
	w := cmd.OutOrStdout()
	for _, msg := range msgs {
		who := msg.Name
		if who == "" {
			who = msg.User
		}
		if who == "" {
			who = "bot"
		}
		if msg.Bot {
			who += " (app)"
		}
		when := ""
		if f, err := strconv.ParseFloat(msg.TS, 64); err == nil {
			when = " · " + time.Unix(int64(f), 0).Format("Jan 2 15:04")
		}
		thread := ""
		if msg.Replies > 0 {
			thread = fmt.Sprintf(" · %d replies", msg.Replies)
		}
		fmt.Fprintf(w, "── %s%s%s · %s\n%s\n", who, when, thread, msg.Ref, msg.Text)
	}
}

// Command is `cdrop slack`.
func Command(env extensions.CLI) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "slack",
		Short: "Connect the org to Slack so agents can message people",
		Long: "Once the org is connected, `send` reaches people as well as agents: `#channel`, `@person`, or a\n" +
			"`slack:CHANNEL/TS` thread. A reply in a thread an agent started, or in a DM an agent opened, comes back\n" +
			"to that agent as its next prompt. Other channel messages are never pushed; read them with `slack read`.\n" +
			"Start with `cdrop slack setup`, which makes the org its own Slack app and installs it, and finishes\n" +
			"whatever a setup left undone. A persistent agent's own bot is `cdrop agent slack NAME`.",
	}
	cmd.AddCommand(setupCommand(env), statusCommand(env), accessCommand(env), modeCommand(env), readCommand(env), connectCommand(env), disconnectCommand(env))
	// What these did is now part of a command above. They work as they did, for scripts and habits, and
	// are left out of the help: install is what setup does when only that is left, the four on who reaches
	// agents are `access`, manifest is for a server's shared app, and bots are for giving an agent session
	// that is not a persistent agent a bot of its own.
	for _, old := range []*cobra.Command{installCommand(env), allowCommand(env), disallowCommand(env), restrictCommand(env, true), restrictCommand(env, false),
		manifestCommand(env), botsCommand(env)} {
		old.Hidden = true
		cmd.AddCommand(old)
	}
	return cmd
}

// accessCommand is `cdrop slack access`: who in the workspace reaches agents.
func accessCommand(env extensions.CLI) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "access",
		Short: "Show or choose who in the Slack workspace reaches agents",
		Long: "Anyone in the connected workspace reaches agents unless the org is restricted: then only linked people do.\n" +
			"A person is linked by `access allow`, or links themselves with `cdrop slack connect`. PERSON is a Slack\n" +
			"handle, display name, email, or user ID.",
		Example: "  cdrop slack access                  # who reaches agents now\n" +
			"  cdrop slack access restricted       # only linked people\n" +
			"  cdrop slack access open             # anyone in the workspace (the default)\n" +
			"  cdrop slack access allow @ada @bob  # link people\n" +
			"  cdrop slack access remove @bob      # unlink one",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, m, err := env.Client(cmd)
			if err != nil {
				return err
			}
			var st struct {
				Installed  bool        `json:"installed"`
				Restricted bool        `json:"restricted"`
				Members    []memberRow `json:"members"`
			}
			if err := c.Post(cmd.Context(), "slack/status", struct{}{}, &st); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if !st.Installed {
				fmt.Fprintf(out, "Org %s is not connected to Slack; `cdrop slack status` says what is left.\n", m.Org)
				return nil
			}
			return showAccess(out, st.Restricted, st.Members)
		},
	}
	sub := func(c *cobra.Command, use, short string) *cobra.Command {
		c.Use, c.Short, c.Long, c.Hidden = use, short, "", false
		return c
	}
	cmd.AddCommand(
		sub(restrictCommand(env, false), "open", "Let anyone in the Slack workspace reach agents (the default)"),
		sub(restrictCommand(env, true), "restricted", "Let only linked people reach agents"),
		sub(allowCommand(env), "allow @PERSON...", "Link people, so their Slack messages reach agents"),
		sub(disallowCommand(env), "remove @PERSON...", "Unlink people, so their Slack messages stop reaching agents"))
	return cmd
}

// showAccess says who reaches agents: everyone or the linked, and who is linked.
func showAccess(out io.Writer, restricted bool, linked []memberRow) error {
	if restricted {
		fmt.Fprintln(out, "Only linked people can reach agents (`cdrop slack access open` opens it to the whole workspace).")
	} else {
		fmt.Fprintln(out, "Anyone in the workspace can reach agents (`cdrop slack access restricted` limits it to linked people).")
	}
	if len(linked) == 0 {
		if restricted {
			fmt.Fprintln(out, "Nobody is linked yet, so no one can answer agents. Run `cdrop slack access allow @person`.")
		}
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "\nPERSON\tSLACK ID\tADDED BY\tADDED")
	for _, p := range linked {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", p.Name, p.UserID, p.AddedBy, p.AddedAt.Format("Jan 2 2006"))
	}
	return w.Flush()
}

func installCommand(env extensions.CLI) *cobra.Command {
	return &cobra.Command{
		Use:   "install",
		Short: "Install the org's Slack app in its workspace",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, m, err := env.Client(cmd)
			if err != nil {
				return err
			}
			var out struct{ URL string }
			if err := c.Post(cmd.Context(), "slack/install", struct{}{}, &out); err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Connecting org %s to Slack in your browser (the link expires in 30 minutes):\n", m.Org)
			extensions.ShowLink(cmd, out.URL, true)
			return nil
		},
	}
}

type memberRow struct {
	UserID  string    `json:"user_id"`
	Name    string    `json:"name"`
	AddedBy string    `json:"added_by"`
	AddedAt time.Time `json:"added_at"`
}

func statusCommand(env extensions.CLI) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show the org's Slack workspace and the people linked to it",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, m, err := env.Client(cmd)
			if err != nil {
				return err
			}
			var st struct {
				Configured     bool        `json:"configured"`
				AppID          string      `json:"app_id,omitempty"`
				AppName        string      `json:"app_name,omitempty"`
				InstalledAppID string      `json:"installed_app_id,omitempty"`
				Installed      bool        `json:"installed"`
				Team           string      `json:"team"`
				TeamID         string      `json:"team_id"`
				BotUserID      string      `json:"bot_user_id"`
				Restricted     bool        `json:"restricted"`
				Mode           string      `json:"mode"`
				Classifier     bool        `json:"classifier"`
				Members        []memberRow `json:"members"`
			}
			if err := c.Post(cmd.Context(), "slack/status", struct{}{}, &st); err != nil {
				return err
			}
			if asJSON {
				return env.JSON(cmd.OutOrStdout(), st)
			}
			out := cmd.OutOrStdout()
			switch {
			case !st.Configured:
				fmt.Fprintf(out, "Org %s has no Slack app yet. Run `cdrop slack setup`.\n", m.Org)
				return nil
			case !st.Installed:
				// With no app of its own, the app there is to install is the server's shared one, which setup
				// would replace.
				how := "cdrop slack setup"
				if st.AppID == "" {
					how = "cdrop slack install"
				}
				fmt.Fprintf(out, "Org %s is not connected to Slack. Run `%s`.\n", m.Org, how)
				return nil
			}
			fmt.Fprintf(out, "Org %s is connected to Slack workspace %s (%s).\n", m.Org, st.Team, st.TeamID)
			if st.AppID != "" && st.InstalledAppID != st.AppID {
				fmt.Fprintf(out, "Its app %q (%s) is not installed yet; run `cdrop slack setup`.\n", st.AppName, st.AppID)
			} else if st.AppID != "" {
				fmt.Fprintf(out, "Its app is %q (%s); give it a picture at https://api.slack.com/apps/%s/general.\n", st.AppName, st.AppID, st.AppID)
			}
			fmt.Fprintln(out, modeLine(st.Mode, st.Classifier))
			return showAccess(out, st.Restricted, st.Members)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func members(cmd *cobra.Command, env extensions.CLI, op, user string) (memberRow, error) {
	var out memberRow
	c, _, err := env.Client(cmd)
	if err != nil {
		return out, err
	}
	return out, c.Post(cmd.Context(), "slack/members", map[string]string{"op": op, "user": user}, &out)
}

func allowCommand(env extensions.CLI) *cobra.Command {
	return &cobra.Command{
		Use:   "allow @PERSON...",
		Short: "Let a person's Slack messages reach agents",
		Long: "Link people so they can answer agents: their DMs and thread replies reach the agents waiting on them.\n" +
			"PERSON is a Slack handle, display name, email, or user ID. Messages from people who are not linked never reach an agent.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, who := range args {
				p, err := members(cmd, env, "add", who)
				if err != nil {
					return fmt.Errorf("%s: %w", who, err)
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "linked %s (%s)\n", p.Name, p.UserID)
			}
			return nil
		},
	}
}

func restrictCommand(env extensions.CLI, on bool) *cobra.Command {
	use, short := "unrestrict", "Let anyone in the Slack workspace reach agents (the default)"
	if on {
		use, short = "restrict", "Let only linked people reach agents"
	}
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, m, err := env.Client(cmd)
			if err != nil {
				return err
			}
			if err := c.Post(cmd.Context(), "slack/restrict", map[string]bool{"restricted": on}, nil); err != nil {
				return err
			}
			if on {
				fmt.Fprintf(cmd.ErrOrStderr(), "Org %s: only linked people reach agents now.\n", m.Org)
			} else {
				fmt.Fprintf(cmd.ErrOrStderr(), "Org %s: anyone in the Slack workspace can reach agents.\n", m.Org)
			}
			return nil
		},
	}
}

func modeLine(mode string, classifier bool) string {
	switch mode {
	case ModeAuto:
		if !classifier {
			return "Messages to agents are in auto mode, but the server has no OPENAI_API_KEY, so every one is queued (`slack mode`)."
		}
		return "Questions to agents are answered right away by a copy of the agent; anything else is queued for the agent. Persistent agents without a bot of their own hear what is their business in the channels they were given (`slack mode`)."
	}
	return "Messages to agents are queued as their next prompt (`slack mode` can answer questions right away instead)."
}

func modeCommand(env extensions.CLI) *cobra.Command {
	return &cobra.Command{
		Use:   "mode send|auto",
		Short: "Choose whether people's Slack messages are queued for agents or answered right away",
		Long: "Choose what a person's Slack message to an agent (a DM or a thread reply) becomes:\n\n" +
			"  send  queued as the agent's next prompt (the default)\n" +
			"  auto  a small model decides per message: a question is answered right away by a copy of the\n" +
			"        agent, as `cdrop ask` does, and the agent itself never sees it; anything else is sent.\n" +
			"        A persistent agent with a prompt and no bot of its own also hears, through the org's app,\n" +
			"        what nobody addressed in the channels it was given, when the model finds it is the agent's\n" +
			"        business by its prompt. One with its own bot hears that wherever its bot was invited, in\n" +
			"        either mode.\n" +
			"        Needs OPENAI_API_KEY on the server; without it every message is sent, and channels are only read.",
		Args:      cobra.ExactArgs(1),
		ValidArgs: []string{ModeSend, ModeAuto},
		RunE: func(cmd *cobra.Command, args []string) error {
			if !ValidMode(args[0]) {
				return fmt.Errorf("mode %q is not send or auto", args[0])
			}
			c, m, err := env.Client(cmd)
			if err != nil {
				return err
			}
			var res struct {
				Classifier bool `json:"classifier"`
			}
			if err := c.Post(cmd.Context(), "slack/mode", map[string]string{"mode": args[0]}, &res); err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Org %s: %s\n", m.Org, modeLine(args[0], res.Classifier))
			return nil
		},
	}
}

func disallowCommand(env extensions.CLI) *cobra.Command {
	return &cobra.Command{
		Use:   "disallow @PERSON...",
		Short: "Stop a person's Slack messages from reaching agents",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, who := range args {
				p, err := members(cmd, env, "remove", who)
				if err != nil {
					return fmt.Errorf("%s: %w", who, err)
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "unlinked %s (%s)\n", p.Name, p.UserID)
			}
			return nil
		},
	}
}

func readCommand(env extensions.CLI) *cobra.Command {
	var limit int
	var oldest string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "read TARGET",
		Short: "Read a channel, DM, or thread, oldest first",
		Long:  "TARGET is #channel, @person (their DM with the app), or slack:CHANNEL/TS for a thread.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := env.Client(cmd)
			if err != nil {
				return err
			}
			res, err := c.SlackRead(cmd.Context(), pool.SlackReadRequest{Target: args[0], Limit: limit, Oldest: oldest})
			if err != nil {
				return err
			}
			if asJSON {
				return env.JSON(cmd.OutOrStdout(), res)
			}
			printMessages(cmd, res.Messages)
			return nil
		},
	}
	cmd.Flags().IntVarP(&limit, "limit", "n", 20, "at most this many messages (up to 200)")
	cmd.Flags().StringVar(&oldest, "oldest", "", "only messages after this Slack timestamp")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func disconnectCommand(env extensions.CLI) *cobra.Command {
	var app bool
	cmd := &cobra.Command{
		Use:     "disconnect",
		Aliases: []string{"uninstall"}, // its name before
		Short:   "Disconnect the org from Slack and forget its linked people",
		Long: "Disconnects the org from Slack. The org keeps its own app, so `slack setup` puts it back; --app forgets\n" +
			"the app too, so `slack setup` makes or brings another. Delete the app in Slack yourself. Agents' bots stay.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, m, err := env.Client(cmd)
			if err != nil {
				return err
			}
			if err := c.Post(cmd.Context(), "slack/uninstall", map[string]bool{"app": app}, nil); err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Org %s is disconnected from Slack. Remove the app in Slack too to revoke its token.\n", m.Org)
			return nil
		},
	}
	cmd.Flags().BoolVar(&app, "app", false, "also forget the org's own app")
	return cmd
}

func manifestCommand(env extensions.CLI) *cobra.Command {
	var server, name string
	cmd := &cobra.Command{
		Use:   "manifest",
		Short: "Print the manifest of a Slack app shared by every org on a server",
		Long: "Most orgs don't need this: `slack setup` makes the org its own app. A server operator who wants one app\n" +
			"for every org creates it at https://api.slack.com/apps → Create New App → From a manifest, then gives the\n" +
			"server its client ID, client secret, and signing secret (see https://docs.contextdrop.dev/slack).",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if server == "" {
				server = env.Server()
			}
			server = strings.TrimRight(server, "/")
			return env.JSON(cmd.OutOrStdout(), Manifest(name, server, server+"/v1/slack/events"))
		},
	}
	cmd.Flags().StringVar(&server, "server", "", "the server's public URL (default: this machine's org server)")
	cmd.Flags().StringVar(&name, "name", DefaultAppName, "the app's name in Slack")
	return cmd
}
