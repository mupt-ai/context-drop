package imessage

import (
	"bufio"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/internal/extensions"
)

// Command is `cdrop imessage`.
func Command(env extensions.CLI) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "imessage",
		Short: "Let people message an agent over iMessage, through the org's Linq line",
		Long: "The org rents an iMessage line (a phone number) from Linq; people message that line, not anyone's own\n" +
			"iMessage. An agent hears only the people an owner allowed for it, once they message the line, and in a\n" +
			"group bound to it, only messages that @mention the line or reply to it. It answers with\n" +
			"`send imessage:CHAT \"...\"` in the conversation it was written to in, never first.",
	}
	group := &cobra.Command{Use: "group", Short: "Bind a group chat to an agent, or unbind it"}
	group.AddCommand(bindCommand(env, "groups", "allow", "Bind a group chat to an agent: it hears messages there that @mention the line or reply to it"),
		bindCommand(env, "groups", "revoke", "Unbind a group chat"))
	cmd.AddCommand(connectCommand(env), statusCommand(env), disconnectCommand(env),
		bindCommand(env, "contacts", "allow", "Allow a person to message an agent"),
		bindCommand(env, "contacts", "revoke", "Stop a person reaching any agent"), group)
	return cmd
}

func connectCommand(env extensions.CLI) *cobra.Command {
	var line string
	cmd := &cobra.Command{
		Use:   "connect --line +15551234567",
		Short: "Connect the org's Linq line",
		Long: "Takes a Linq Partner API token (from $LINQ_API_TOKEN, or a prompt) and one iMessage line on that\n" +
			"account. The server checks the line is the account's and has Linq send it the line's incoming messages.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, m, err := env.Client(cmd)
			if err != nil {
				return err
			}
			token := os.Getenv("LINQ_API_TOKEN")
			if token == "" {
				if token, err = extensions.ReadSecret(cmd, bufio.NewReader(cmd.InOrStdin()), "Linq API token: "); err != nil {
					return err
				}
			}
			var out struct{ Line string }
			if err := c.Post(cmd.Context(), "imessage/connect", ConnectRequest{Token: token, Line: line}, &out); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Org %s is connected to iMessage line %s. Allow people with `cdrop imessage allow`.\n", m.Org, out.Line)
			return nil
		},
	}
	cmd.Flags().StringVar(&line, "line", "", "the Linq line, in international form")
	_ = cmd.MarkFlagRequired("line")
	return cmd
}

func disconnectCommand(env extensions.CLI) *cobra.Command {
	return &cobra.Command{
		Use:   "disconnect",
		Short: "Disconnect the org's line, and forget its contacts and groups",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, m, err := env.Client(cmd)
			if err != nil {
				return err
			}
			if err := c.Post(cmd.Context(), "imessage/disconnect", struct{}{}, nil); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Org %s has no iMessage line now.\n", m.Org)
			return nil
		},
	}
}

func statusCommand(env extensions.CLI) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show the org's line, its contacts, and its groups",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, _, err := env.Client(cmd)
			if err != nil {
				return err
			}
			var st Status
			if err := c.Post(cmd.Context(), "imessage/status", struct{}{}, &st); err != nil {
				return err
			}
			if asJSON {
				return env.JSON(cmd.OutOrStdout(), st)
			}
			printStatus(cmd, st)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func printStatus(cmd *cobra.Command, st Status) {
	w := cmd.OutOrStdout()
	if !st.Connected {
		fmt.Fprintln(w, "No iMessage line. An owner runs `cdrop imessage connect --line +15551234567`.")
		return
	}
	fmt.Fprintf(w, "Line %s, through Linq.\n", st.Line)
	for _, k := range st.Contacts {
		opted := "has not messaged the line yet"
		if k.OptedIn {
			opted = "opted in"
		}
		fmt.Fprintf(w, "  contact %s (%s) → %s, %s\n", k.Name, k.Handle, k.Agent, opted)
	}
	for _, g := range st.Groups {
		fmt.Fprintf(w, "  group %s → %s\n", g.Chat, g.Agent)
	}
	for _, p := range st.Pending {
		fmt.Fprintf(w, "  unbound group %s @mentioned the line %s; bind it with `cdrop imessage group allow %s --agent ID`\n", p.Chat, p.At.Format("Jan 2 15:04"), p.Chat)
	}
}

// bindCommand is `imessage allow|revoke HANDLE` (kind "contacts") or `imessage group allow|revoke CHAT`.
func bindCommand(env extensions.CLI, kind, op, short string) *cobra.Command {
	var in BindRequest
	use := op + " HANDLE"
	if kind == "groups" {
		use = op + " CHAT"
	}
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := env.Client(cmd)
			if err != nil {
				return err
			}
			in.Op = op
			if kind == "groups" {
				in.Chat = strings.TrimPrefix(args[0], Prefix)
			} else {
				in.Handle = args[0]
			}
			if in.Agent == "" && in.Persistent == "" && op == "allow" && env.Agent != nil {
				in.Agent = env.Agent(cmd.Context())
			}
			var st Status
			if err := c.Post(cmd.Context(), "imessage/"+kind, in, &st); err != nil {
				return err
			}
			printStatus(cmd, st)
			return nil
		},
	}
	if op == "allow" {
		cmd.Flags().StringVar(&in.Agent, "agent", "", "the agent, like laptop/cc-1234abcd (default: the agent running this)")
		cmd.Flags().StringVar(&in.Persistent, "persistent", "", "a persistent agent, by name")
		if kind == "contacts" {
			cmd.Flags().StringVar(&in.Name, "name", "", "what the agent calls them, instead of their number")
			_ = cmd.MarkFlagRequired("name")
		}
	}
	return cmd
}
