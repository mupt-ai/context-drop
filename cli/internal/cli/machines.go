package cli

import (
	"bufio"
	"fmt"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"contextdrop.dev/context-drop/internal/pool"
	"github.com/spf13/cobra"
)

func newMachinesCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "machines",
		Short: "List the org's machines, or remove one",
		Long: "List the machines in this machine's org: whether each is connected, how many agents it shares, whose\n" +
			"messages it accepts (its daemon's --accept; - when it has not said), whether `cdrop start --machine` from\n" +
			"this machine would start an agent on it (its daemon's --allow-start; no when it has not said), who added\n" +
			"it, when it joined, and when it last reported. `machines rm NAME` takes one out of the org.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := orgMembership()
			if err != nil {
				return err
			}
			list, err := (pool.Client{Membership: m}).Machines(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				if list == nil {
					list = []pool.MachineInfo{}
				}
				return writeJSON(cmd.OutOrStdout(), list)
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "MACHINE\tSTATUS\tAGENTS\tACCEPTS\tSTARTS\tADDED BY\tJOINED\tLAST SEEN")
			for _, mc := range list {
				name, status, seen := mc.Name, "offline", "-"
				if mc.Name == m.Machine {
					name += " (this machine)"
				}
				if mc.LastSeen > 0 {
					seen = ago(time.UnixMilli(mc.LastSeen))
				}
				if mc.Online {
					status, seen = "online", "now"
				}
				starts := "no"
				if mc.Startable {
					starts = "yes"
				}
				fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\t%s\t%s\t%s\n", name, status, mc.Agents, firstNonEmptyString(mc.Accept, "-"), starts,
					firstNonEmptyString(mc.AddedBy, mc.AddedByMachine, "-"), joinedOn(mc.JoinedAt), seen)
			}
			return w.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the machines as JSON")
	cmd.AddCommand(newMachinesRemoveCommand())
	return cmd
}

// joinedOn is the day a machine joined, with the year when it was not this one.
func joinedOn(at string) string {
	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return "-"
	}
	t = t.Local()
	if t.Year() != time.Now().Year() {
		return t.Format("Jan 2 2006")
	}
	return t.Format("Jan 2")
}

func newMachinesRemoveCommand() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:     "rm NAME...",
		Aliases: []string{"remove"},
		Short:   "Remove other machines from the org",
		Long: "Take machines out of the org, from any machine in it. A removed machine's credential stops working and\n" +
			"its daemon disconnects, told who removed it; to add it back, run `cdrop leave --force` and then\n" +
			"`cdrop join` on it. To remove this machine, run `cdrop leave` on it instead.\n\n" +
			"Any machine may remove one that accepts messages from the whole org (--accept org), since it could\n" +
			"already prompt that machine's agents. A machine set to --accept mine or none is removed by a machine\n" +
			"the same person added; from any other, an owner of the org has to approve it in the browser, and an\n" +
			"org with no owner refuses. The org's Activity records which machine removed it.\n\n" +
			"It asks first; --yes skips the question, and is needed where there is no terminal to ask at.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := orgMembership()
			if err != nil {
				return err
			}
			var names []string
			for _, name := range args {
				if name == m.Machine {
					return fmt.Errorf("%s is this machine; run `cdrop leave` to remove it", name)
				}
				if !slices.Contains(names, name) {
					names = append(names, name)
				}
			}
			c := orgClient(cmd, m)
			list, err := c.Machines(cmd.Context())
			if err != nil {
				return err
			}
			var unknown []string
			for _, name := range names {
				if !slices.ContainsFunc(list, func(mc pool.MachineInfo) bool { return mc.Name == name }) {
					unknown = append(unknown, name)
				}
			}
			if len(unknown) > 0 {
				return fmt.Errorf("no machine named %s in org %s; `cdrop machines` lists them", series(unknown, "or"), m.Org)
			}
			if !yes {
				if !isInteractive(cmd) {
					return fmt.Errorf("pass --yes to remove %s without being asked", series(names, "and"))
				}
				what := "Its daemon disconnects and it has to join again."
				if len(names) > 1 {
					what = "Their daemons disconnect and they have to join again."
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Remove %s from %s? %s [y/N] ", series(names, "and"), m.Org, what)
				answer, _ := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
				if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
					fmt.Fprintln(cmd.OutOrStdout(), "Nothing was removed.")
					return nil
				}
			}
			failed := 0
			for _, name := range names {
				if err := c.RemoveMachine(cmd.Context(), name); err != nil {
					if len(names) == 1 {
						return err
					}
					fmt.Fprintf(cmd.ErrOrStderr(), "%s was not removed: %v\n", name, err)
					failed++
					continue
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Removed %s from %s.\n", name, m.Org)
			}
			if failed > 0 {
				return fmt.Errorf("%d of %d machines were not removed", failed, len(names))
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "remove without asking")
	return cmd
}

// series joins names as prose: "a", "a and b", "a, b, and c".
func series(names []string, conj string) string {
	switch len(names) {
	case 1:
		return names[0]
	case 2:
		return names[0] + " " + conj + " " + names[1]
	}
	return strings.Join(names[:len(names)-1], ", ") + ", " + conj + " " + names[len(names)-1]
}
