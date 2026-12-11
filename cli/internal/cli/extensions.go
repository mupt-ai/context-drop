package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// extensionCLI is what commands get from the CLI.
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

// extensionCommands returns the extension management CLI command; individual extensions' own
// commands come dynamically from the org server's extension manifests.
func extensionCommands() []*cobra.Command {
	return []*cobra.Command{newExtensionCommand()}
}

// sendToPeople sends to a person-facing target through the extension that owns it on the org server.
func sendToPeople(cmd *cobra.Command, target, text, from string) error {
	env := extensionCLI()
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
