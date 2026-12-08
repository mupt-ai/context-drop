package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/config"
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
			"it, when it joined, and when it last reported. `machines rm NAME` takes one out of the org, and\n" +
			"`machines sessions [NAME]` lists the multiplexer sessions `cdrop start --session` can name on one.",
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
	cmd.AddCommand(newMachinesRemoveCommand(), newMachinesSessionsCommand())
	return cmd
}

func newMachinesSessionsCommand() *cobra.Command {
	var in string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "sessions [MACHINE]",
		Short: "List the multiplexer sessions an agent can be started in",
		Long: "List the sessions of the multiplexer a machine starts agents in (tmux or rex sessions, herdr workspaces):\n" +
			"the places `cdrop start --session` opens a new window in. They are not agent sessions, which `cdrop list`\n" +
			"shows. With no MACHINE it is this one. Another machine answers only if it lets this one start agents on\n" +
			"it (its --allow-start), and lists the multiplexer its own launch_in names.\n\n" +
			"--in names another multiplexer than the one agents start in. It also says where an agent opens when\n" +
			"`cdrop start` names no session.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			res, machine, err := machineSessions(cmd.Context(), args, in)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			return writeSessions(cmd.OutOrStdout(), machine, res)
		},
	}
	cmd.Flags().StringVar(&in, "in", "", "the multiplexer whose sessions to list: tmux, herdr, or rex (default: the one agents start in)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the multiplexer and its sessions as JSON")
	return cmd
}

// writeSessions prints a machine's sessions and how a start reaches them. A start opens an agent there
// with nothing more said only when it is where the machine starts agents: sessions listed with --in, or on
// a machine that starts Claude Code and Codex in an app, take --in.
func writeSessions(out io.Writer, machine string, res pool.SessionsResult) error {
	word, start, with := agents.SessionWord(res.Mux), "cdrop start", "With no --session"
	head := fmt.Sprintf("%s starts agents in %s", machine, res.Mux)
	if app := agents.LaunchApp(res.StartsIn); app != "" {
		label := agents.AppLabel(app)
		if app == agents.MuxDesktop {
			label = "their desktop apps"
		}
		head = fmt.Sprintf("%s starts claude and codex in %s, with no sessions to name, and other agents in %s", machine, label, res.Mux)
		start, with = "cdrop start --in "+res.Mux, "With --in "+res.Mux+" and no --session"
	} else if res.StartsIn != "" && res.StartsIn != res.Mux {
		head = fmt.Sprintf("%s starts agents in %s; with --in %s they open in %s", machine, res.StartsIn, res.Mux, res.Mux)
		start, with = "cdrop start --in "+res.Mux, "With --in "+res.Mux+" and no --session"
	}
	if len(res.Sessions) == 0 {
		fmt.Fprintf(out, "%s, which has no %ss yet.\n", head, word)
	} else {
		fmt.Fprintf(out, "%s. Its %ss:\n", head, word)
		w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		for _, s := range res.Sessions {
			fmt.Fprintf(w, "  %s\t%s\n", firstNonEmptyString(s.Name, "-"), s.ID)
		}
		if err := w.Flush(); err != nil {
			return err
		}
		fmt.Fprintf(out, "`%s --session NAME` opens the agent in a new window of one; an ID names one whose name repeats.\n", start)
	}
	_, err := fmt.Fprintf(out, "%s, `%s` opens it in %s.\n", with, start, agents.DefaultPlace(res.Mux))
	return err
}

// machineSessions lists the sessions of the multiplexer a machine starts agents in: this machine's from
// here, as `cdrop start` would find them, and another's through the org. It returns the machine's name.
func machineSessions(ctx context.Context, args []string, in string) (pool.SessionsResult, string, error) {
	local := pool.Machine{Name: "this machine"}
	if m, err := orgMembership(); err == nil {
		local.Name = m.Machine
		if len(args) == 1 && args[0] != m.Machine {
			res, err := (pool.Client{Membership: m}).Sessions(ctx, pool.SessionsRequest{Machine: args[0], In: in})
			if errors.Is(err, pool.ErrUnsupported) {
				return res, args[0], fmt.Errorf("the org's server runs a cdrop that cannot list a machine's sessions: update it")
			}
			return res, args[0], err
		}
	} else if len(args) == 1 {
		return pool.SessionsResult{}, args[0], err
	}
	cfg, err := config.LoadCLIConfig()
	if err != nil {
		return pool.SessionsResult{}, local.Name, err
	}
	local.NewEnv, local.LaunchIn = newEnv, cfg.LaunchIn
	res, err := local.Sessions(ctx, pool.LocalSessions{In: in})
	return res, local.Name, err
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
