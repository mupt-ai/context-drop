package persistent

import (
	"fmt"
	"slices"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// A persistent agent starts an agent on a machine only where that machine lets it: a started agent runs a
// prompt with the machine's permissions, so its owner says who may, as for any other machine that asks.
// A persistent agent asks as the machine the server hosts it on (Machine), and that is the name a
// machine's list holds. `cdrop agent start-here NAME`, and the page `create` asks on, put it there.

// starter is a persistent agent as a machine's list of who may start agents on it names it.
func starter(name string) string { return pool.StartMachine(Machine(name)) }

// reachesMachine reports whether an agent given machines reaches machine: its starts are asked only of those.
func reachesMachine(machines []string, machine string) bool {
	return machines == nil || slices.Contains(machines, All) || slices.Contains(machines, "mine") || slices.Contains(machines, machine)
}

// startsHere reports whether this machine lets the agent start agents on it, and whether it has a list a
// command can put the agent on.
func startsHere(env extensions.CLI, name string) (lets, installed bool) {
	if env.Starters == nil || env.LetStart == nil {
		return false, false
	}
	who, installed := env.Starters()
	return pool.MayStart(who, "", &pool.Origin{Machine: Machine(name)}), installed
}

// canStartHere reports whether there is anything to ask about an agent with these settings starting
// agents on this machine: it has the tool, it reaches the machine, and the machine has a list that does
// not let it in yet.
func canStartHere(env extensions.CLI, machine, name string, machines, denied []string) bool {
	lets, installed := startsHere(env, name)
	return installed && !lets && !slices.Contains(denied, "start_agent") && reachesMachine(machines, machine)
}

// startsRow says, for `list`, whether this machine lets the agent start agents on it, or "" where that
// is not a question: it has no such tool, or does not reach this machine.
func startsRow(env extensions.CLI, machine string, st Status) string {
	lets, installed := startsHere(env, st.Name)
	if !installed || !slices.Contains(st.Tools, "start_agent") || !reachesMachine(st.Machines, machine) {
		return ""
	}
	if lets {
		return "agents on " + machine + ", which lets it"
	}
	if st.Personal {
		// A machine that lets its owner's machines lets its owner's agent, which only the server can tell.
		return ""
	}
	return fmt.Sprintf("no agents on %s; let it with `cdrop agent start-here %s`", machine, st.Name)
}

// letStartHere puts the agent on this machine's list, or takes it off, and says what came of it.
func letStartHere(env extensions.CLI, machine, name string, on bool) (string, error) {
	if env.LetStart == nil {
		return "", fmt.Errorf("this build cannot change who starts agents here; run `cdrop setup`")
	}
	changed, err := env.LetStart(starter(name), on)
	switch {
	case err != nil:
		return "", err
	case on && changed:
		return fmt.Sprintf("%s may now start and stop agents on %s.", name, machine), nil
	case on:
		return fmt.Sprintf("%s already lets %s start and stop agents on it.", machine, name), nil
	case changed:
		return fmt.Sprintf("%s no longer starts or stops agents on %s.", name, machine), nil
	}
	return fmt.Sprintf("%s was not letting %s start agents on it.", machine, name), nil
}

func startHereCommand(env extensions.CLI) *cobra.Command {
	var off bool
	cmd := &cobra.Command{
		Use:   "start-here NAME",
		Short: "Let a persistent agent start and stop agents on this machine",
		Long: "A persistent agent starts a new coding agent with start_agent, on a machine that lets it. This puts NAME on\n" +
			"this machine's list of who may start agents here (what `cdrop setup` asks as \"Who Can Start Agents Here?\"),\n" +
			"and restarts the daemon with it. Run it on each machine NAME should start agents on; --off takes it back.\n\n" +
			"An agent NAME starts here runs with this machine's permissions, in a new tmux, herdr, or rex pane, started the\n" +
			"way this machine starts agents (`cdrop start`'s defaults). Whoever may message NAME can have it start one.",
		Example: "  cdrop agent start-here ops\n  cdrop agent start-here ops --off",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, m, err := env.Client(cmd)
			if err != nil {
				return err
			}
			var l List
			if err := c.Post(cmd.Context(), "agents/list", struct{}{}, &l); err != nil {
				return err
			}
			i := slices.IndexFunc(l.Agents, func(a Status) bool { return a.Name == args[0] })
			switch {
			case i < 0 && !off:
				return fmt.Errorf("org %s has no persistent agent named %s; `cdrop agent list` shows them", m.Org, args[0])
			case i >= 0 && !off && !reachesMachine(l.Agents[i].Machines, m.Machine):
				return fmt.Errorf("%s was not given %s: give it the machine first with `cdrop agent edit %s --machines …`", args[0], m.Machine, args[0])
			}
			said, err := letStartHere(env, m.Machine, args[0], !off)
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), said)
			if i >= 0 && !off && !slices.Contains(l.Agents[i].Tools, "start_agent") {
				fmt.Fprintf(cmd.ErrOrStderr(), "Its start_agent tool was taken away: give it back with `cdrop agent edit %s --allow start_agent,stop_agent`.\n", args[0])
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&off, "off", false, "stop letting it start agents here")
	return cmd
}

// askStarts asks, on one page, whether the agent being made may start agents on this machine.
func askStarts(w extensions.Wizard, name, machine string) (bool, error) {
	const asked = "Can It Start Agents Here?"
	i, err := w.Choose(asked, fmt.Sprintf("%s can start a new coding agent when the work needs one, on a machine that lets it. "+
		"One it starts on %s runs with this machine's permissions, in a new terminal pane, and whoever may message %s can have it start one. "+
		"Other machines let it with `cdrop agent start-here %s`.", name, machine, name, name),
		[]string{"Yes, on " + machine, "No: it only messages agents that are already running"}, 0)
	if err != nil {
		return false, err
	}
	settled(w, "Starts", map[bool]string{true: "agents on " + machine, false: "no agents"}[i == 0], asked)
	return i == 0, nil
}
