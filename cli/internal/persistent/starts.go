package persistent

import (
	"context"
	"fmt"
	"slices"
	"sync"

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

// here is the machine a command runs on, as far as letting an agent start agents on it goes.
type here struct {
	env     extensions.CLI
	machine string
	// owner is the name of the person who added the machine, "" when nobody did; asked for once.
	owner func() string
}

func hereOf(ctx context.Context, env extensions.CLI, c pool.Client) here {
	return here{env: env, machine: c.Machine, owner: sync.OnceValue(func() string {
		list, err := c.Machines(ctx)
		if err != nil {
			return ""
		}
		for _, m := range list {
			if m.Name == c.Machine {
				return m.AddedBy
			}
		}
		return ""
	})}
}

// reaches reports whether an agent given machines reaches this one: its starts are asked only of those.
// person is the name of whoever a personal agent works for, whose machines "mine" and a personal
// agent's default are; "" for the org's agent, whose default is every machine.
func (h here) reaches(machines []string, person string) bool {
	switch {
	case slices.Contains(machines, All), slices.Contains(machines, h.machine), machines == nil && person == "":
		return true
	case machines == nil, slices.Contains(machines, "mine"):
		return person != "" && h.owner() == person
	}
	return false
}

// list is this machine's list of who may start agents on it, and whether it has a daemon installed whose
// list a command can change.
func (h here) list() (who []string, installed bool) {
	if h.env.Starters == nil || h.env.LetStart == nil {
		return nil, false
	}
	return h.env.Starters()
}

// lets reports whether this machine's list lets the agent in, as far as the machine itself can tell: by
// name, or as anyone in the org. A personal agent is also let in by a machine that lets its owner's
// machines, which is the server's to say.
func (h here) lets(name string) bool {
	who, _ := h.list()
	return pool.MayStart(who, "", &pool.Origin{Machine: Machine(name)})
}

// asks reports whether there is anything to ask about a new agent starting agents on this machine: it
// has the tool, it reaches the machine, and the machine has a list that does not let it in yet.
func (h here) asks(in Settings) bool {
	_, installed := h.list()
	return installed && !h.lets(in.Name) && !slices.Contains(in.Deny, "start_agent") && h.reaches(in.Machines, h.maker(in.Personal))
}

// maker is the person a new agent made from this machine works for, if it is personal: whoever added
// the machine.
func (h here) maker(personal bool) string {
	if !personal {
		return ""
	}
	return h.owner()
}

// person is the person an agent works for, "" for the org's.
func person(st Status) string {
	if !st.Personal {
		return ""
	}
	return st.Owner
}

// row says, for `list`, whether this machine lets the agent start agents on it, or "" where that is not
// a question: it has no such tool, or does not reach this machine.
func (h here) row(st Status) string {
	if _, installed := h.list(); !installed || !slices.Contains(st.Tools, "start_agent") || !h.reaches(st.Machines, person(st)) {
		return ""
	}
	who, _ := h.list()
	switch {
	case h.lets(st.Name):
		return "agents on " + h.machine + ", which lets it"
	case st.Personal && slices.Contains(who, pool.StartMine):
		return "agents on " + h.machine + ", which lets its owner's machines and their agent"
	}
	return fmt.Sprintf("no agents on %s; let it with `cdrop agent start-here %s`", h.machine, st.Name)
}

// let puts the agent on this machine's list, or takes it off, and says what came of it. personal says the
// agent works for one person, whom a machine that lets its owner's machines lets in whatever the list names.
func (h here) let(name string, personal, on bool) (string, error) {
	if h.env.LetStart == nil {
		return "", fmt.Errorf("this build cannot change who starts agents here; run `cdrop setup`")
	}
	changed, err := h.env.LetStart(starter(name), on)
	if err != nil {
		return "", err
	}
	if on {
		if changed {
			return fmt.Sprintf("%s may now start and stop agents on %s.", name, h.machine), nil
		}
		return fmt.Sprintf("%s already lets %s start and stop agents on it.", h.machine, name), nil
	}
	// Off the list by name, it may still be let in by what else the list says.
	who, _ := h.list()
	still := ""
	switch {
	case slices.Contains(who, pool.StartOrg):
		still = "anyone in the org"
	case personal && slices.Contains(who, pool.StartMine):
		still = "its owner's machines, and so their own agent,"
	}
	switch {
	case still != "" && changed:
		return fmt.Sprintf("Took %s off the list, but %s lets %s start agents on it, which still lets %s in. Choose who may with `cdrop setup`.", name, h.machine, still, name), nil
	case still != "":
		return fmt.Sprintf("%s lets %s start agents on it, which lets %s in. Choose who may with `cdrop setup`.", h.machine, still, name), nil
	case changed:
		return fmt.Sprintf("%s no longer starts or stops agents on %s.", name, h.machine), nil
	}
	return fmt.Sprintf("%s was not letting %s start agents on it.", h.machine, name), nil
}

// forget takes a removed agent off this machine's list, where it is on it by name: another agent made
// under the name later is not the one this machine let in. It returns what to say, if anything.
func (h here) forget(name string) string {
	who, installed := h.list()
	if !installed || !slices.Contains(who, starter(name)) {
		return ""
	}
	if _, err := h.env.LetStart(starter(name), false); err != nil {
		return fmt.Sprintf("%s still lets an agent named %s start agents on it: %v\nTake it off with `cdrop agent start-here %s --off`.", h.machine, name, err, name)
	}
	return fmt.Sprintf("%s no longer lets %s start agents on it.", h.machine, name)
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
			h := hereOf(cmd.Context(), env, c)
			i := slices.IndexFunc(l.Agents, func(a Status) bool { return a.Name == args[0] })
			switch {
			case i < 0 && !off:
				return fmt.Errorf("org %s has no persistent agent named %s; `cdrop agent list` shows them", m.Org, args[0])
			case i >= 0 && !off && !h.reaches(l.Agents[i].Machines, person(l.Agents[i])):
				return fmt.Errorf("%s was not given %s: give it the machine first with `cdrop agent edit %s --machines …`", args[0], m.Machine, args[0])
			}
			said, err := h.let(args[0], i >= 0 && l.Agents[i].Personal, !off)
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
