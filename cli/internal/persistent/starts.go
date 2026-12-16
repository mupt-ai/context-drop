package persistent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/internal/clikit"
	"contextdrop.dev/context-drop/internal/pool"
)

// A persistent agent starts an agent on a machine only where that machine lets it: a started agent runs a
// prompt with the machine's permissions, so its owner says who may, as for any other machine that asks.
// A machine's list names a persistent agent by its full ID, which is that one agent's alone: one made again
// under its name is not let in. `cdrop agent start-here NAME`, and the page `create` asks on, put it there,
// with the folders it starts agents in: the machine's daemon starts one for it nowhere else. A list may also
// name an agent's machine alone (agent-NAME), as lists did before each agent had a session of its own; that
// lets in only the agent its name made (Status.ByName).

// starter is a persistent agent as a machine's list of who may start agents on it names it.
func starter(st Status) string { return st.Agent }

// Grants always name the original machine, even after a rename.
func (st Status) original() string {
	if m, _, ok := pool.SplitID(st.Agent); ok {
		return strings.TrimPrefix(m, pool.AgentPrefix)
	}
	return st.Name
}

// origin is a persistent agent as it asks a machine to start an agent (pool.Origin).
func origin(st Status) *pool.Origin {
	return &pool.Origin{Machine: Machine(st.original()), Agent: st.Agent, ByName: st.ByName}
}

// names reports whether an entry of a machine's list names an agent called name: by its machine, or by
// the full ID of any agent made under the name.
func names(who, name string) bool {
	m, ok := pool.StarterMachine(who)
	if !ok {
		m, _, ok = pool.SplitID(who)
	}
	return ok && m == Machine(name)
}

// here is the machine a command runs on, as far as letting an agent start agents on it goes.
type here struct {
	env     clikit.CLI
	machine string
	// owner is the name of the person who added the machine, "" when nobody did; asked for once.
	owner func() string
}

func hereOf(ctx context.Context, env clikit.CLI, c pool.Client) here {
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

// lets reports whether this machine's list lets the agent in: by name, as anyone in the org, or, for a
// personal agent, as its owner's, where the machine lets its owner's machines and is that person's.
func (h here) lets(st Status, person string) bool {
	who, _ := h.list()
	return pool.MayStart(who, "", origin(st)) || h.letsOwners(person)
}

// letsOwners reports whether the machine lets its owner's machines start agents and belongs to person,
// which lets that person's agent in whatever names the list holds.
func (h here) letsOwners(person string) bool {
	who, _ := h.list()
	return person != "" && slices.Contains(who, pool.StartMine) && h.owner() == person
}

// folders are the folders the agent starts agents in here: the ones named for it, or with none named the
// ones the machine shares.
func (h here) folders(st Status) (named, shared []string) {
	if h.env.StartFolders == nil {
		return nil, nil
	}
	named, shared = h.env.StartFolders(starter(st))
	if len(named) == 0 && st.ByName {
		named, _ = h.env.StartFolders(pool.StartMachine(Machine(st.original())))
	}
	return named, shared
}

// asks reports whether there is anything to ask about a new agent starting agents on this machine: it
// has the tool, it reaches the machine, and the machine has a list that does not let it in yet.
func (h here) asks(in Settings) bool {
	_, installed := h.list()
	maker := h.maker(in.Personal)
	// A new agent has no ID yet: only the machine's own words for who may start agents let it in.
	return installed && !h.lets(Status{Name: in.Name}, maker) && !slices.Contains(in.Deny, "start_agent") && h.reaches(in.Machines, maker)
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

// anywhere is the folder that lets an agent start agents in any folder.
const anywhere = "/"

// within says the folders an agent starts agents in, like "in ~/code/app and below".
func within(dirs []string) string {
	if slices.Contains(dirs, anywhere) {
		return "in any folder"
	}
	short := make([]string, len(dirs))
	home, _ := os.UserHomeDir()
	for i, d := range dirs {
		short[i] = d
		if rest, ok := strings.CutPrefix(d, home); ok && home != "" && (rest == "" || strings.HasPrefix(rest, "/")) {
			short[i] = "~" + rest
		}
	}
	return "in " + strings.Join(short, ", ") + " and below"
}

// folders turns what a person typed into the folders it names: absolute, and there.
func folders(typed []string) ([]string, error) {
	var out []string
	for _, d := range typed {
		d = strings.TrimSpace(d)
		if home, err := os.UserHomeDir(); err == nil && (d == "~" || strings.HasPrefix(d, "~/")) {
			d = filepath.Join(home, d[1:])
		}
		abs, err := filepath.Abs(d)
		if err != nil {
			return nil, err
		}
		if info, err := os.Stat(abs); err != nil || !info.IsDir() {
			return nil, fmt.Errorf("%s is not a folder on this machine", d)
		}
		if !slices.Contains(out, abs) {
			out = append(out, abs)
		}
	}
	return out, nil
}

// row says, for `list`, whether this machine lets the agent start agents on it and where, or "" where
// that is not a question: it has no such tool, or does not reach this machine.
func (h here) row(st Status) string {
	if _, installed := h.list(); !installed || !slices.Contains(st.Tools, "start_agent") || !h.reaches(st.Machines, person(st)) {
		return ""
	}
	if !h.lets(st, person(st)) {
		return fmt.Sprintf("no agents on %s; let it with `cdrop agent start-here %s`", h.machine, st.Name)
	}
	switch named, shared := h.folders(st); {
	case len(named) > 0:
		return "agents on " + h.machine + ", " + within(named)
	case len(shared) > 0:
		return "agents on " + h.machine + ", in the folders it shares: " + strings.TrimPrefix(within(shared), "in ")
	}
	return fmt.Sprintf("no agents on %s yet: it is let in, but in no folder. Name one with `cdrop agent start-here %s DIR`", h.machine, st.Name)
}

// let puts the agent on this machine's list, with the folders it starts agents in, and says what came of
// it. dirs nil keeps the folders it has, and with none of those, or shared by the machine, is refused.
func (h here) let(st Status, dirs []string) (string, error) {
	name := st.Name
	if h.env.LetStart == nil || h.env.SetStartFolders == nil {
		return "", fmt.Errorf("this build cannot change who starts agents here; run `cdrop setup`")
	}
	named, shared := h.folders(st)
	switch {
	case dirs != nil:
		named = dirs
	case len(named) == 0 && len(shared) == 0:
		return "", fmt.Errorf("name the folders it starts agents in: `cdrop agent start-here %s DIR`, or --anywhere", name)
	}
	// The folders first: an agent on the list with none named falls back to the folders the machine shares.
	if dirs == nil {
		dirs = named // carried over from its machine's name, for the agent its name made
	}
	if dirs != nil {
		if err := h.env.SetStartFolders(starter(st), dirs); err != nil {
			return "", err
		}
	}
	// So are the arguments its machine's name was let give, for the agent its name made.
	if st.ByName && h.env.StartArgs != nil && h.env.SetStartArgs != nil && h.env.StartArgs(pool.StartMachine(Machine(st.original()))) {
		if err := h.env.SetStartArgs(starter(st), true); err != nil {
			return "", err
		}
	}
	if _, err := h.env.LetStart(starter(st), true); err != nil {
		return "", err
	}
	where := within(named)
	if len(named) == 0 {
		where = "in the folders it shares: " + strings.TrimPrefix(within(shared), "in ")
	}
	return fmt.Sprintf("%s may start and stop agents on %s, %s.", name, h.machine, where), nil
}

// drop takes every agent called name off this machine's list, by its machine or by the full ID of any made
// under the name, with their folders, and says what came of it: what else the list says may still let it in.
// person is whom a personal agent works for.
func (h here) drop(name, person, retiredID string) (string, error) {
	if h.env.LetStart == nil || h.env.SetStartFolders == nil {
		return "", fmt.Errorf("this build cannot change who starts agents here; run `cdrop setup`")
	}
	listed, _ := h.list()
	changed := false
	targets := []string{pool.StartMachine(Machine(name))}
	for _, w := range listed {
		if names(w, name) {
			targets = append(targets, w)
		}
	}
	if retiredID != "" {
		// Another agent may now run on that machine. Never remove its full-ID grant.
		targets = append(targets, retiredID)
		if machine, _, ok := pool.SplitID(retiredID); ok {
			targets = append(targets, pool.StartMachine(machine))
		}
	}
	for _, w := range targets {
		did, err := h.env.LetStart(w, false)
		if err != nil {
			return "", err
		}
		if err := h.env.SetStartFolders(w, nil); err != nil {
			return "", err
		}
		if h.env.SetStartArgs != nil {
			if err := h.env.SetStartArgs(w, false); err != nil {
				return "", err
			}
		}
		changed = changed || did
	}
	who, _ := h.list()
	still := ""
	switch {
	case slices.Contains(who, pool.StartOrg):
		still = "anyone in the org"
	case h.letsOwners(person):
		still = "its owner's machines, and so their own agent,"
	}
	switch {
	case still != "" && changed:
		return fmt.Sprintf("Took %s off the list, but %s lets %s start agents on it, which still lets %s in, in the folders it shares. Choose who may with `cdrop setup`.", name, h.machine, still, name), nil
	case still != "":
		return fmt.Sprintf("%s lets %s start agents on it, which lets %s in, in the folders it shares. Choose who may with `cdrop setup`.", h.machine, still, name), nil
	case changed:
		return fmt.Sprintf("%s no longer starts or stops agents on %s.", name, h.machine), nil
	}
	return fmt.Sprintf("%s was not letting %s start agents on it.", h.machine, name), nil
}

// forget takes a removed agent off this machine's list, where it is on it by name, with its folders:
// another agent made under the name later is not the one this machine let in. It returns what to say, if
// anything.
func (h here) forget(name string) string {
	who, installed := h.list()
	if !installed || !slices.ContainsFunc(who, func(w string) bool { return names(w, name) }) {
		return ""
	}
	if _, err := h.drop(name, "", ""); err != nil {
		return fmt.Sprintf("%s still lets an agent named %s start agents on it: %v\nTake it off with `cdrop agent start-here %s --off`.", h.machine, name, err, name)
	}
	return fmt.Sprintf("%s no longer lets %s start agents on it.", h.machine, name)
}

// args lets the agent give the agents it starts here arguments of their own, or with on false stops it,
// and says so.
func (h here) args(st Status, on bool) (string, error) {
	name := st.Name
	if h.env.SetStartArgs == nil {
		return "", fmt.Errorf("this build cannot change what agents started here are given; update cdrop")
	}
	if err := h.env.SetStartArgs(starter(st), on); err != nil {
		return "", err
	}
	// Taken back, it is taken back by its machine's name too, which lets the agent its name made.
	if !on {
		if err := h.env.SetStartArgs(pool.StartMachine(Machine(st.original())), false); err != nil {
			return "", err
		}
	}
	if on {
		return fmt.Sprintf("%s may give the agents it starts on %s arguments of their own, and launcher flags beyond a local model's.", name, h.machine), nil
	}
	return fmt.Sprintf("%s starts agents on %s with no arguments of its own: a launcher, and its local-model flag, at most.", name, h.machine), nil
}

func startHereCommand(env clikit.CLI) *cobra.Command {
	var off, everywhere, allowArgs, noArgs bool
	cmd := &cobra.Command{
		Use:   "start-here NAME [DIR...]",
		Short: "Let a persistent agent start and stop agents on this machine, in the folders you name",
		Long: "A persistent agent starts a new coding agent with start_agent, on a machine that lets it, in a folder that\n" +
			"machine gave it. This puts NAME on this machine's list of who may start agents here (what `cdrop setup` asks as\n" +
			"\"Who Can Start Agents Here?\"), and names the folders: each DIR, and the folders below it. With no DIR it keeps\n" +
			"the folders NAME has here, and gives one that has none the folder you run this in. --anywhere gives it every\n" +
			"folder. Run it on each machine NAME should start agents on; --off takes it back.\n\n" +
			"An agent NAME starts here runs as you, in a new tmux, herdr, or rex pane, started the way this machine starts\n" +
			"agents (`cdrop start`'s defaults), and without asking for permission: nobody is at that terminal, so Claude\n" +
			"Code and Codex are started with their flag for it unless your launch command already chooses. Whoever may\n" +
			"message NAME can have it start one.\n\n" +
			"NAME may start one through a launcher (`dari pi --local` or `dari pi --private`, on this machine's local\n" +
			"model), but never with a command line of its own. Arguments for the agent, or launcher flags past the local\n" +
			"model's, it gives only with --args: they run as you, and can reach past the folders named here (another\n" +
			"directory, sandbox, or model). An agent started on a local model takes no other arguments even then.\n" +
			"One let in another way, by a machine that lets anyone in the org, starts agents in the folders the machine\n" +
			"shares (`cdrop share DIR`) until it is given folders of its own.",
		Example: "  cdrop agent start-here ops                    # in this folder\n" +
			"  cdrop agent start-here ops ~/code/app ~/code/api\n" +
			"  cdrop agent start-here ops --anywhere\n" +
			"  cdrop agent start-here ops --args              # and let it pass arguments\n" +
			"  cdrop agent start-here ops --off",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, m, err := env.Client(cmd)
			if err != nil {
				return err
			}
			name, typed := args[0], args[1:]
			if off && (everywhere || len(typed) > 0) || everywhere && len(typed) > 0 {
				return fmt.Errorf("use one of folders, --anywhere, and --off")
			}
			if allowArgs && noArgs || off && (allowArgs || noArgs) {
				return fmt.Errorf("use one of --args, --no-args, and --off")
			}
			var l List
			query := map[string]string{}
			if off {
				query["revoke"] = name
			}
			if err := c.Post(cmd.Context(), "agents/list", query, &l); err != nil {
				return err
			}
			h := hereOf(cmd.Context(), env, c)
			i := slices.IndexFunc(l.Agents, func(a Status) bool { return a.Name == name || slices.Contains(a.Names, name) })
			if off {
				who := ""
				if i >= 0 {
					who = person(l.Agents[i])
					name = l.Agents[i].original()
				}
				said, err := h.drop(name, who, l.RetiredID)
				if err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), said)
				return nil
			}
			switch {
			case i < 0:
				return fmt.Errorf("org %s has no persistent agent named %s; `cdrop agent list` shows them", m.Org, name)
			case !h.reaches(l.Agents[i].Machines, person(l.Agents[i])):
				return fmt.Errorf("%s was not given %s: give it the machine first with `cdrop agent edit %s --machines …`", name, m.Machine, name)
			}
			var dirs []string
			switch named, _ := h.folders(l.Agents[i]); {
			case everywhere:
				dirs = []string{anywhere}
			case len(typed) > 0:
				if dirs, err = folders(typed); err != nil {
					return err
				}
			case len(named) == 0:
				// The folder this is run in: "here" is the machine, and where on it.
				if dirs, err = folders([]string{"."}); err != nil {
					return err
				}
			}
			said, err := h.let(l.Agents[i], dirs)
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), said)
			if allowArgs || noArgs {
				said, err := h.args(l.Agents[i], allowArgs)
				if err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), said)
			}
			if !slices.Contains(l.Agents[i].Tools, "start_agent") {
				fmt.Fprintf(cmd.ErrOrStderr(), "Its start_agent tool was taken away: give it back with `cdrop agent edit %s --allow start_agent,stop_agent`.\n", name)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&everywhere, "anywhere", false, "let it start agents in any folder on this machine")
	cmd.Flags().BoolVar(&off, "off", false, "stop letting it start agents here")
	cmd.Flags().BoolVar(&allowArgs, "args", false, "let it give the agents it starts here arguments of their own")
	cmd.Flags().BoolVar(&noArgs, "no-args", false, "stop it giving the agents it starts here arguments of their own")
	return cmd
}

// askStarts asks whether the agent being made may start agents on this machine, and in which folders. It
// returns the folders, nil for a no.
func askStarts(w clikit.Wizard, name, machine string) ([]string, error) {
	const asked, where, which = "Can It Start Agents Here?", "Where Can It Start Them?", "Which Folder?"
	i, err := w.Choose(asked, fmt.Sprintf("%s can start a new coding agent when the work needs one, on a machine that lets it. "+
		"One it starts on %s runs as you in a new terminal pane, without asking for permission, since nobody is there to answer, and whoever may message %s can have it start one. "+
		"Other machines let it with `cdrop agent start-here %s`.", name, machine, name, name),
		[]string{"Yes, on " + machine, "No: it only messages agents that are already running"}, 0)
	if err != nil {
		return nil, err
	}
	if i != 0 {
		settled(w, "Starts", "no agents", asked)
		return nil, nil
	}
	options, answers := []string{}, [][]string{}
	if here, err := folders([]string{"."}); err == nil {
		options, answers = append(options, "This folder: "+strings.TrimSuffix(strings.TrimPrefix(within(here), "in "), " and below")), append(answers, here)
	}
	options, answers = append(options, "Another folder"), append(answers, nil)
	options, answers = append(options, "Anywhere on "+machine), append(answers, []string{anywhere})
	i, err = w.Choose(where, name+" starts agents in this folder and the ones below it, and nowhere else on "+machine+". `cdrop agent start-here "+name+" DIR…` names others later.", options, 0)
	if err != nil {
		return nil, err
	}
	dirs := answers[i]
	if dirs == nil {
		typed, err := w.Ask(which, "A path on this machine, absolute or from ~.", "", func(v string) error {
			_, err := folders([]string{v})
			return err
		})
		if err != nil {
			return nil, err
		}
		if dirs, err = folders([]string{typed}); err != nil {
			return nil, err
		}
	}
	settled(w, "Starts", "agents on "+machine+", "+within(dirs), asked, where, which)
	return dirs, nil
}

// startHereNow lets a new agent start agents on this machine in the folder the command is run in, as
// `create --start-here` says.
func startHereNow(h here, st Status) error {
	dirs, err := folders([]string{"."})
	if err != nil {
		return err
	}
	_, err = h.let(st, dirs)
	return err
}
