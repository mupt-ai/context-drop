package cli

import (
	"context"
	"fmt"
	"os"
	"strings"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/agents"
	"github.com/spf13/cobra"
)

func newWhoamiCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "whoami",
		Short: "Print the ID of the agent this runs in, or this machine's name",
		Long: "Print, on one line, who runs this command as the org reaches it: MACHINE/SESSION when an agent's\n" +
			"session runs it (laptop/cc-1a2b3c4d), and MACHINE alone outside one. MACHINE is this machine's name in\n" +
			"its org, or, before it joins one, the name setup would give it.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			id, err := whoami(cmd.Context())
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), id)
			return err
		},
	}
}

// whoami is MACHINE/SESSION for the agent session this command runs under, or MACHINE outside one.
func whoami(ctx context.Context) (string, error) {
	machine, err := machineName()
	if err != nil {
		return "", err
	}
	env, _, idx, err := discover(ctx)
	if err != nil {
		return "", err
	}
	me, err := agents.SelfCandidates(ctx, env, idx, selfPID())
	switch {
	case err != nil:
		return "", err
	case len(me) == 0:
		return machine, nil
	case len(me) > 1:
		ids := make([]string, len(me))
		for i, s := range me {
			ids[i] = machine + "/" + s.ID
		}
		return "", fmt.Errorf("this runs under a process that serves several sessions (%s), so it cannot tell which is yours", strings.Join(ids, ", "))
	}
	return machine + "/" + me[0].ID, nil
}

// machineName is this machine's name in its org, or the name setup would give it before it joins one.
func machineName() (string, error) {
	m, isJoined, err := joined()
	if err != nil {
		return "", err
	}
	if isJoined {
		return m.Machine, nil
	}
	host, err := os.Hostname()
	if err != nil {
		return "", err
	}
	return agentapi.MachineName(host), nil
}
