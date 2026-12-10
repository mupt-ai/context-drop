package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/extensions/github"
	"contextdrop.dev/context-drop/internal/extensions/linear"
	"contextdrop.dev/context-drop/internal/extensions/slack"
	"contextdrop.dev/context-drop/internal/orgserver"
	"contextdrop.dev/context-drop/internal/pool"
)

// extensionCLI is what extensions' commands get from the CLI.
func extensionCLI() extensions.CLI {
	return extensions.CLI{
		Org: orgMembership,
		Server: func() string {
			if m, ok, _ := joined(); ok {
				return m.Server
			}
			return pool.DefaultServer
		},
		Agent:           callerAgent,
		JSON:            writeJSON,
		AskOwner:        askOwner,
		Wizard:          openWizard,
		LetStart:        letStart,
		Starters:        starters,
		StartFolders:    startFolders,
		SetStartFolders: setStartFolders,
		StartArgs:       startArgs,
		SetStartArgs:    setStartArgs,
	}
}

// orgClient is the org client for a command: a change that needs an owner's approval asks for it.
func orgClient(cmd *cobra.Command, m pool.Membership) pool.Client {
	return pool.Client{Membership: m, AskOwner: askOwner(cmd)}
}

// askOwner says that a change waits for an owner, and opens the page where one approves it. The link
// is printed too: on a machine with no browser, or for an owner elsewhere, open it there.
func askOwner(cmd *cobra.Command) func(why string, a pool.Approval) {
	return func(why string, a pool.Approval) {
		if why != "" { // the server's reason starts a sentence here
			why = strings.ToUpper(why[:1]) + why[1:] + ".\n"
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "%sApprove on the console: %s (code %s)\n", why, a.URL, a.Code)
		_ = openBrowser(a.URL)
	}
}

// extensionCommands are `cdrop slack` (declarative), `cdrop linear`, `cdrop github`, and `cdrop extension`.
func extensionCommands() []*cobra.Command {
	env := extensionCLI()
	return []*cobra.Command{newDeclarativeSlackCommand(), linear.Command(env), github.Command(env), newExtensionCommand()}
}

// newDeclarativeSlackCommand renders and runs `cdrop slack` via the server's declarative
// extension command protocol (POST /v1/{org}/extensions/slack/command), replacing the compiled-in
// cobra subcommand tree while falling back to the local Slack manifest for offline `--help`.
func newDeclarativeSlackCommand() *cobra.Command {
	m := slack.ExtensionManifest()
	return &cobra.Command{
		Use:                "slack",
		Short:              "Connect the org to Slack so agents can message people",
		Long:               m.Description,
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
				printExtensionCommandsHelp(cmd.OutOrStdout(), orgserver.ExtensionInfo{
					Name: m.Name, Title: m.Title, Description: m.Description, Commands: m.Commands,
				})
				return nil
			}
			membership, err := orgMembership()
			if err != nil {
				return err
			}
			client := orgClient(cmd, membership)
			ext, ok, err := findExtension(cmd.Context(), client, slack.Name)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("extension %q is not registered on org %s", slack.Name, membership.Org)
			}
			return runDeclarativeExtensionCommand(cmd, client, ext, args)
		},
	}
}

// sendToPeople sends to a person-facing target through the extension that owns it.
func sendToPeople(cmd *cobra.Command, target, text, from string, wait bool, timeout time.Duration) error {
	env := extensionCLI()
	if slack.IsTarget(target) {
		return slack.Send(cmd, env, target, text, from, wait, timeout)
	}
	if wait {
		return fmt.Errorf("--wait works for Slack only; a reply on %s comes back to the sending agent as its next prompt", target)
	}
	c, _, err := env.Client(cmd)
	if err != nil {
		return err
	}
	out, err := c.Send(cmd.Context(), pool.SendRequest{To: target, Text: text, From: from, Agent: env.Agent(cmd.Context())})
	if err != nil {
		return err
	}
	for _, r := range out.Results {
		fmt.Fprintf(cmd.ErrOrStderr(), "sent to %s via %s\n", r.ID, r.Via)
		fmt.Fprintln(cmd.OutOrStdout(), r.ID)
	}
	return nil
}
