package cli

import (
	"fmt"
	"os"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/localhome"
	"contextdrop.dev/context-drop/internal/pool"
	"github.com/spf13/cobra"
)

// machineFlags are what init and join share: where the org is, this machine's name in it, and how to
// set the machine up once it is in.
type machineFlags struct {
	server, name       string
	share              shareFlags
	noDaemon, noAgents bool
	yes                bool
}

func (f *machineFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.server, "server", pool.DefaultServer, "the Context Drop server")
	cmd.Flags().StringVar(&f.name, "name", "", "this machine's name in the org (default: from the hostname)")
	f.share.register(cmd)
	cmd.Flags().BoolVar(&f.noDaemon, "no-daemon", false, "don't install the daemon service")
	cmd.Flags().BoolVar(&f.noAgents, "no-agents", false, "don't set up agent harnesses")
	cmd.Flags().BoolVarP(&f.yes, "yes", "y", false, "set up agent harnesses without asking")
}

// machineName checks this machine can join an org and returns its name there.
func (f *machineFlags) machineName() (string, error) {
	if m, isJoined, err := joined(); err != nil {
		return "", err
	} else if isJoined {
		return "", fmt.Errorf("this machine is already in org %s as %s; run `context-drop leave` first", m.Org, m.Machine)
	}
	if err := f.share.check(); err != nil {
		return "", err
	}
	name := f.name
	if name == "" {
		host, err := os.Hostname()
		if err != nil {
			return "", err
		}
		name = pool.MachineName(host)
	}
	if !pool.ValidMachineName(name) {
		return "", fmt.Errorf("--name %q: use lowercase letters, digits, and dashes", name)
	}
	return name, nil
}

// settle saves the membership, then sets up the daemon and the agent harnesses.
func (f *machineFlags) settle(cmd *cobra.Command, m pool.Membership) error {
	root, err := localhome.Ensure()
	if err != nil {
		return err
	}
	if err := pool.SaveMembership(root, m); err != nil {
		return err
	}
	var ui setupUI
	if isInteractive(cmd) {
		ui = newPrompter(cmd)
	}
	var failed []string
	if !f.noDaemon {
		if err := joinDaemon(cmd, ui, f.share); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "The daemon is not set up: %v\n", err)
			failed = append(failed, "the daemon")
		}
	}
	if !f.noAgents {
		if err := setupAgents(cmd, ui, f.yes); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "Agents are not set up: %v\n", err)
			failed = append(failed, "agents")
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("this machine is in org %s, but %s failed to set up (see above)", m.Org, strings.Join(failed, " and "))
	}
	return nil
}

const setsUpMachine = "Then it sets up this machine: the daemon runs in the background and starts at login, sharing the\n" +
	"agents --share or --share-all names (asked at a terminal), and each installed harness (Claude Code,\n" +
	"Codex, OpenCode, Pi) gets the context-drop MCP server and permission to run `context-drop reply`.\n" +
	"It shows the harness changes and asks first, unless --yes."

func newInitCommand() *cobra.Command {
	var f machineFlags
	var adminToken string
	cmd := &cobra.Command{
		Use:   "init ORG",
		Short: "Start an org with this machine in it",
		Long: "Create org ORG on the server with this machine as its first member. Invite the rest with\n" +
			"`context-drop invite`. On a server without open sign-up, pass its --admin-token.\n\n" + setsUpMachine,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := f.machineName()
			if err != nil {
				return err
			}
			m, err := pool.Signup(cmd.Context(), nil, f.server, strings.TrimSpace(args[0]), name, firstNonEmptyString(adminToken, getenv("CONTEXT_DROP_ADMIN_TOKEN")))
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Started org %s with this machine (%s).\n", m.Org, m.Machine)
			if err := f.settle(cmd, m); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "Add teammates' machines with `context-drop invite`.")
			return nil
		},
	}
	f.register(cmd)
	cmd.Flags().StringVar(&adminToken, "admin-token", "", "the server's admin token, if it has no open sign-up (default $CONTEXT_DROP_ADMIN_TOKEN)")
	return cmd
}

func newJoinCommand() *cobra.Command {
	var f machineFlags
	cmd := &cobra.Command{
		Use:   "join INVITE",
		Short: "Add this machine to an org with an invite, and set it up",
		Long: "Join the org an invite (from `context-drop invite`) is for. The machine's credential is saved in\n" +
			"~/.context-drop/org.json; list, read, and send then reach the whole org.\n\n" + setsUpMachine,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := f.machineName()
			if err != nil {
				return err
			}
			m, err := pool.Join(cmd.Context(), nil, f.server, strings.TrimSpace(args[0]), name)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Joined org %s as %s.\n", m.Org, m.Machine)
			return f.settle(cmd, m)
		},
	}
	f.register(cmd)
	return cmd
}

func newInviteCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "invite",
		Short: "Print a command that adds another machine to your org",
		Long: "Make an invite to this machine's org and print the command a new machine runs. It works for any\n" +
			"number of machines for 7 days. Anyone who has it can join the org, so send it privately.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := membership()
			if err != nil {
				return err
			}
			inv, err := (pool.Client{Membership: m}).Invite(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), inv)
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "On the new machine, install context-drop and run this (works until %s):\n", inv.Expires.Local().Format("Jan 2"))
			fmt.Fprintln(cmd.OutOrStdout(), inv.Command)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the invite as JSON")
	return cmd
}

// openBrowser is a seam for tests.
var openBrowser = extensions.OpenBrowser

func newWebCommand() *cobra.Command {
	var printOnly bool
	cmd := &cobra.Command{
		Use:   "web",
		Short: "Open your org's dashboard in the browser",
		Long: "Open the org's dashboard, signed in as this machine for 12 hours: every machine and agent, agents'\n" +
			"latest messages, invites, and Slack and Linear. The link works once, within 2 minutes.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := membership()
			if err != nil {
				return err
			}
			link, err := (pool.Client{Membership: m}).WebLogin(cmd.Context())
			if err != nil {
				return err
			}
			if printOnly {
				fmt.Fprintln(cmd.OutOrStdout(), link)
				return nil
			}
			if err := openBrowser(link); err != nil {
				fmt.Fprintln(cmd.OutOrStdout(), link)
				return nil
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Opened the %s dashboard. If nothing opened, this link works once in the next %s:\n", m.Org, 2*time.Minute)
			fmt.Fprintln(cmd.OutOrStdout(), link)
			return nil
		},
	}
	cmd.Flags().BoolVar(&printOnly, "print", false, "print the link instead of opening it")
	return cmd
}
