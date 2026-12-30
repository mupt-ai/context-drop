package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/core/agentapi"
)

// orgClient is the org client for a command: a change that needs an owner's approval asks for it.
func orgClient(cmd *cobra.Command, m agentapi.Membership) agentapi.Client {
	return agentapi.Client{Membership: m, AskOwner: askOwner(cmd)}
}

// askOwner says that a change waits for an owner, and opens the page where one approves it. The link
// is printed too: on a machine with no browser, or for an owner elsewhere, open it there.
func askOwner(cmd *cobra.Command) func(why string, a agentapi.Approval) {
	return func(why string, a agentapi.Approval) {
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
	return []*cobra.Command{newPluginCommand(), newExtensionCommand()}
}
