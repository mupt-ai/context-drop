package cli

import (
	"fmt"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/pool"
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

func newPeekCommand() *cobra.Command {
	var lines int
	cmd := &cobra.Command{
		Use: "peek <id> [--lines N]", Short: "Read the last lines of an agent's terminal", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if lines < 1 || lines > agents.MaxPeekLines {
				return fmt.Errorf("lines must be between 1 and %d", agents.MaxPeekLines)
			}
			in := pool.PeekRequest{ID: args[0], Lines: pool.PeekLines(lines)}
			client, err := paneClient(in.ID)
			if err != nil {
				return err
			}
			if err := taskCommand(cmd, args); err != nil {
				return err
			}
			var out pool.PeekResult
			if client != nil {
				out, err = client.Peek(cmd.Context(), in)
			} else {
				out, err = (pool.Machine{NewEnv: newEnv, Providers: allProviders}).Peek(cmd.Context(), in)
			}
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), out.Screen)
			return err
		},
	}
	cmd.Flags().IntVar(&lines, "lines", agents.DefaultPeekLines, "number of screen lines (1 to 200)")
	return cmd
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
			if err := taskCommand(cmd, args); err != nil {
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
