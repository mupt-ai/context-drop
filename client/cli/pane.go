package cli

import (
	"fmt"

	"contextdrop.dev/context-drop/client/agents"
	"contextdrop.dev/context-drop/core/pool"
	"github.com/spf13/cobra"
)

// A bare ID acts as the local owner. Every qualified ID, even this machine's, acts as an org caller.
func paneClient(id string) (*pool.Client, error) {
	if pool.ValidSessionID(id) {
		return nil, nil
	}
	machine, _, ok := pool.SplitID(id)
	if !ok || pool.IsAgentMachine(machine) {
		return nil, fmt.Errorf("name a live coding agent by its exact session ID or machine/session ID")
	}
	m, err := orgMembership()
	if err != nil {
		return nil, err
	}
	return &pool.Client{Membership: m}, nil
}

func newKeysCommand() *cobra.Command {
	return &cobra.Command{
		Use: "keys <id> <key>", Short: "Press one control key in an agent's terminal", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			in := pool.KeysRequest{ID: args[0], Key: args[1]}
			if err := agents.ValidatePaneKey(in.Key); err != nil {
				return err
			}
			client, err := paneClient(in.ID)
			if err != nil {
				return err
			}
			if client != nil {
				err = client.Keys(cmd.Context(), in)
			} else {
				err = (pool.Machine{NewEnv: newEnv, Providers: allProviders}).Keys(cmd.Context(), pool.LocalKeys{KeysRequest: in})
			}
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Sent %s to %s.\n", in.Key, in.ID)
			return err
		},
	}
}
