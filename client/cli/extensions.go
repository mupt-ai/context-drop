package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/core/pool"
)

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
	m, err := orgMembership()
	if err != nil {
		return err
	}
	out, err := orgClient(cmd, m).Send(cmd.Context(), pool.SendRequest{To: target, Text: text, From: from, Agent: callerAgent(cmd.Context())})
	if err != nil {
		return err
	}
	for _, r := range out.Results {
		switch {
		case r.Error != nil:
			fmt.Fprintf(cmd.ErrOrStderr(), "not sent to %s: %s\n", r.ID, r.Error.Message)
		case r.Reason != "":
			sayDone(cmd.ErrOrStderr(), "saved for %s: %s", target, r.Reason)
		default:
			sayDone(cmd.ErrOrStderr(), "sent to %s via %s", r.ID, r.Via)
		}
		fmt.Fprintln(cmd.OutOrStdout(), r.ID)
	}
	return nil
}
