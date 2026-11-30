package cli

import (
	"errors"
	"fmt"
	"os"
	"runtime"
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
	agents             agentChoices
}

func (f *machineFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.server, "server", pool.DefaultServer, "the Context Drop server")
	cmd.Flags().StringVar(&f.name, "name", "", "this machine's name in the org (default: from the hostname)")
	f.share.register(cmd)
	cmd.Flags().BoolVar(&f.noDaemon, "no-daemon", false, "don't install the daemon service")
	cmd.Flags().BoolVar(&f.noAgents, "no-agents", false, "don't set up agent harnesses")
	f.agents.register(cmd)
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
		if err := setupAgents(cmd, ui, f.agents); err != nil {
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
	"agents --share or --share-all names (asked at a terminal). Then it asks two things about the harnesses\n" +
	"installed here (Claude Code, Codex, OpenCode, Pi): whether to add Context Drop's tools (MCP), and whether\n" +
	"agents may run `context-drop reply` without asking. It lists each one's changes first. --yes makes them\n" +
	"all without asking, and --no-mcp leaves the tools out."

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
		Use:   "join [INVITE]",
		Short: "Add this machine to an org, and set it up",
		Long: "Add this machine to an org. With no argument, your browser opens: sign in, pick the org (or make\n" +
			"one), and approve the machine there. With an invite (from `context-drop invite`), it joins that org\n" +
			"at once; a server that has no sign-in takes only invites. The machine's credential is saved in\n" +
			"~/.context-drop/org.json; list, read, and send then reach the whole org.\n\n" + setsUpMachine,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := f.machineName()
			if err != nil {
				return err
			}
			var m pool.Membership
			if len(args) == 1 {
				m, err = pool.Join(cmd.Context(), nil, f.server, strings.TrimSpace(args[0]), name)
			} else {
				m, err = joinInBrowser(cmd, f.server, name)
			}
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

// approvalPoll is how often join asks whether the machine was approved; the server lets a request
// stand for 10 minutes.
const approvalPoll = 2 * time.Second

// joinInBrowser asks the server to add this machine, opens the page where a person approves it, and
// waits for their answer.
func joinInBrowser(cmd *cobra.Command, server, name string) (pool.Membership, error) {
	ctx := cmd.Context()
	req, err := pool.StartDevice(ctx, nil, server, pool.DeviceAsk{Machine: name, OS: osName(), Version: version})
	if err != nil {
		var perr *pool.Error
		if (errors.As(err, &perr) && perr.Code == "unsupported") || strings.HasPrefix(err.Error(), "404") {
			return pool.Membership{}, fmt.Errorf("%s has no sign-in, so nobody can approve this machine in a browser. Run `context-drop invite` on a machine in the org and run the command it prints here, or start an org with `context-drop init ORG`", server)
		}
		return pool.Membership{}, err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Approve this machine in your browser: %s (code %s)\n", req.URL, req.Code)
	_ = openBrowser(req.URL) // the link is printed; on a machine with no browser, open it on another
	for {
		m, ok, err := pool.PollDevice(ctx, nil, server, req.Poll)
		if err != nil || ok {
			return m, err
		}
		select {
		case <-ctx.Done():
			return pool.Membership{}, ctx.Err()
		case <-time.After(approvalPoll):
		}
	}
}

func newInviteCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "invite",
		Short: "Print a command that adds another machine to the org",
		Long: "Make an invite to this machine's org and print the command a new machine runs. It adds one machine,\n" +
			"within 24 hours; make another for the next. Anyone who has it can join the org, so send it privately.\n" +
			"An owner sees the invites nobody has used in the console, and can revoke them.",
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
			fmt.Fprintf(cmd.ErrOrStderr(), "On the new machine, install context-drop and run this (works once, until %s):\n", inv.Expires.Local().Format("Jan 2 15:04"))
			fmt.Fprintln(cmd.OutOrStdout(), inv.Command)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the invite as JSON")
	return cmd
}

// osName is what the person approving this machine is told it runs, like "macOS arm64".
func osName() string {
	name := map[string]string{"darwin": "macOS", "linux": "Linux", "windows": "Windows"}[runtime.GOOS]
	if name == "" {
		name = runtime.GOOS
	}
	return name + " " + runtime.GOARCH
}

// openBrowser is a seam for tests.
var openBrowser = extensions.OpenBrowser

func newWebCommand() *cobra.Command {
	var printOnly bool
	cmd := &cobra.Command{
		Use:   "web",
		Short: "Open your org's dashboard in the browser",
		Long: "Open the org's dashboard: every machine and agent, agents' latest messages, the people in the org,\n" +
			"and Slack and Linear. Where people sign in (as on contextdrop.dev), you sign in, and join the org if\n" +
			"you are not in it yet. On a server with no sign-in, the dashboard opens as this machine for 12 hours.\n" +
			"Either way the link works once, and only for a few minutes.",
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
			fmt.Fprintf(cmd.ErrOrStderr(), "Opened the %s dashboard. If nothing opened, use this link in the next couple of minutes:\n", m.Org)
			fmt.Fprintln(cmd.OutOrStdout(), link)
			return nil
		},
	}
	cmd.Flags().BoolVar(&printOnly, "print", false, "print the link instead of opening it")
	return cmd
}
