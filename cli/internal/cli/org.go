package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"contextdrop.dev/context-drop/cli/internal/update"
	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/config"
	"contextdrop.dev/context-drop/internal/localhome"
	"contextdrop.dev/context-drop/internal/pool"
	"github.com/spf13/cobra"
)

// membership is this machine's org membership; a seam for tests.
var membership = func() (pool.Membership, error) {
	root, err := localhome.Root()
	if err != nil {
		return pool.Membership{}, err
	}
	return pool.LoadMembership(root)
}

// nameAgents names this machine's agents for what they are doing until ctx ends, with the org server's
// model when it has one; the daemon runs it. A seam for tests, which must not run a real agent's program.
var nameAgents = func(ctx context.Context, log *slog.Logger, m pool.Membership) {
	org := pool.Client{Membership: m}
	agents.Namer{NewEnv: newEnv, Providers: allProviders, Remote: org.Name, Log: log}.Run(ctx)
}

// orphanSweep is how often the daemon looks for agents that outlived the agent they were started for.
const orphanSweep = 30 * time.Second

// endOrphans stops, until ctx ends, the agents started here for an agent here that has since ended, once
// they are idle (agents.Reaper); the daemon runs it. A seam for tests, which must not stop a real agent.
var endOrphans = func(ctx context.Context, log *slog.Logger) {
	reaper := &agents.Reaper{Idle: agents.OrphanIdle}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(orphanSweep):
		}
		if env, err := newEnv(); err != nil || !agents.MayHaveOrphans(ctx, env) {
			continue
		}
		env, _, idx, err := discover(ctx)
		if err != nil {
			continue
		}
		stopped, err := reaper.End(ctx, env, idx)
		for _, o := range stopped {
			log.Info("stopped an agent whose starter has ended", "agent", o.Session.ID, "started_by", o.StartedBy, "how", o.How)
		}
		if err != nil && ctx.Err() == nil {
			log.Warn("could not stop every agent whose starter has ended", "err", err)
		}
	}
}

// joined returns the membership, or ok=false when this machine has not joined an org.
func joined() (pool.Membership, bool, error) {
	m, err := membership()
	if errors.Is(err, pool.ErrNotJoined) {
		return m, false, nil
	}
	return m, err == nil, err
}

// orgID splits an org agent ID when this machine has joined an org. A hire's name (agent-ops) is an
// org target with no session: the server finds the agent that has the name.
func orgID(target string) (m pool.Membership, machine, session string, ok bool, err error) {
	machine, session, ok = pool.SplitID(target)
	if pool.IsAgentAddress(target) {
		machine, ok = target, true
	}
	if !ok {
		return m, "", "", false, nil
	}
	m, isJoined, err := joined()
	if err != nil || !isJoined {
		return m, "", "", false, err
	}
	return m, machine, session, true, nil
}

func newLeaveCommand() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "leave",
		Short: "Remove this machine from the org",
		Long:  "Remove this machine from its org and revoke its credential.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := membership()
			if err != nil {
				return err
			}
			if err := (pool.Client{Membership: m}).Leave(cmd.Context()); err != nil {
				if !force {
					return fmt.Errorf("%w (use --force to forget the org on this machine anyway)", err)
				}
				sayWarning(cmd.ErrOrStderr(), "the server did not confirm: %v", err)
			}
			return forgetOrg(cmd, "Left org "+m.Org+".")
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "forget the org here even if the server cannot be reached")
	return cmd
}

// forgetOrg forgets the org on this machine once it is no longer in it, says done, and stops and removes
// the daemon's service.
func forgetOrg(cmd *cobra.Command, done string) error {
	root, err := localhome.Root()
	if err != nil {
		return err
	}
	if err := os.Remove(pool.MembershipPath(root)); err != nil {
		return err
	}
	fmt.Fprintln(cmd.OutOrStdout(), done)
	if had, err := uninstallService(); err != nil && !errors.Is(err, errNoServiceManager) {
		sayWarning(cmd.ErrOrStderr(), "could not remove the daemon service: %v", err)
	} else if had {
		fmt.Fprintln(cmd.OutOrStdout(), "Stopped and removed the daemon service.")
	}
	return nil
}

// shareFlags choose which of this machine's agents the org can reach, and whose messages they take.
// With none of dirs, all, and none, a machine keeps what it shares now; a new one shares only the agents
// added with `cdrop share`. The daemon takes all and accept as flags. The folders (dirs) are
// setup's to choose and are kept in shared.json, where the daemon reads them on every scan.
type shareFlags struct {
	dirs     []string
	all      bool
	none     bool // only added agents: what a new machine does, said out loud to undo --share and --share-all
	accept   string
	readOnly bool // the older name for --accept none
	// allowStart is who may start new agents here: pool.StartOrg, pool.StartMine, machine names, and
	// people's IDs. Empty, or "nobody", is nobody.
	allowStart []string
}

func (f *shareFlags) register(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&f.all, "share-all", false, "share every agent on this machine")
	cmd.Flags().StringVar(&f.accept, "accept", pool.AcceptOrg, "who may message shared agents: org (anyone in the org), mine (machines added by whoever added this one), or none")
	cmd.Flags().BoolVar(&f.readOnly, "read-only", false, "the same as --accept none")
	_ = cmd.Flags().MarkHidden("read-only")
	cmd.Flags().StringSliceVar(&f.allowStart, "allow-start", nil, "who may start new agents here, and stop the shared ones: org, mine (your machines), machine names, or people's IDs (u_…, from `machines --json`); nobody by default")
}

// set reports whether the flags say what to share.
func (f shareFlags) set() bool { return len(f.dirs) > 0 || f.all || f.none }

// acceptance is whose messages the shared agents take.
func (f shareFlags) acceptance() string {
	if f.readOnly {
		return pool.AcceptNone
	}
	return firstNonEmptyString(f.accept, pool.AcceptOrg)
}

func (f shareFlags) check() error {
	if (len(f.dirs) > 0 && f.all) || (f.none && (f.all || len(f.dirs) > 0)) {
		return fmt.Errorf("use one of --share, --share-all, and --share-none")
	}
	if !pool.ValidAccept(f.acceptance()) {
		return fmt.Errorf("--accept %q: use org, mine, or none", f.accept)
	}
	if f.readOnly && f.accept != pool.AcceptOrg && f.accept != pool.AcceptNone {
		return fmt.Errorf("--read-only is --accept none; use one of them")
	}
	for _, who := range f.allowStart {
		switch {
		case who == pool.StartNobody && len(f.allowStart) > 1:
			return fmt.Errorf("--allow-start nobody goes alone")
		case who != pool.StartNobody && !pool.ValidStarter(who):
			return fmt.Errorf("--allow-start %q: use org, mine, a machine's name (machine:NAME for one named like these), or a person's ID (u_…)", who)
		}
	}
	return nil
}

// starters is who may start new agents here, with "nobody" left out.
func (f shareFlags) starters() []string {
	var out []string
	for _, who := range f.allowStart {
		if who != pool.StartNobody && !slices.Contains(out, who) {
			out = append(out, who)
		}
	}
	return out
}

// startersPhrase says who may start agents here, like "your machines and devbox". names are people's
// names by their IDs, where known.
func startersPhrase(who []string, names map[string]string) string {
	var parts []string
	for _, w := range who {
		switch {
		case w == pool.StartOrg:
			return "anyone in the org"
		case w == pool.StartMine:
			parts = append(parts, "your machines")
		case names[w] != "":
			parts = append(parts, names[w])
		default:
			if name, ok := pool.StarterMachine(w); ok {
				w = name
			}
			parts = append(parts, w)
		}
	}
	switch len(parts) {
	case 0:
		return "nobody"
	case 1:
		return parts[0]
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}

// daemonArgs are the daemon's flags for these choices. Unless it shares every agent, the daemon takes
// no share flag: the added agents and the shared folders are in shared.json.
func (f shareFlags) daemonArgs() ([]string, error) {
	if err := f.check(); err != nil {
		return nil, err
	}
	var args []string
	if f.all {
		args = append(args, "--share-all")
	}
	if a := f.acceptance(); a != pool.AcceptOrg {
		args = append(args, "--accept", a)
	}
	if who := f.starters(); len(who) > 0 {
		args = append(args, "--allow-start", strings.Join(who, ","))
	}
	return args, nil
}

// shareFromArgs reads the daemon's arguments back into the choices they came from.
func shareFromArgs(args []string) shareFlags {
	f := shareFlags{accept: pool.AcceptOrg}
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--share-all":
			f.all = true
		case args[i] == "--read-only":
			f.accept = pool.AcceptNone
		case args[i] == "--allow-start" && i+1 < len(args):
			i++
			f.allowStart = strings.Split(args[i], ",")
		case args[i] == "--accept" && i+1 < len(args):
			i++
			f.accept = args[i]
		}
	}
	f.none = !f.all
	return f
}

// installedShare is what the installed daemon shares, or ok=false when no service is installed here.
func installedShare() (f shareFlags, ok bool) {
	args, ok, err := serviceArgs()
	if err != nil || !ok {
		return shareFlags{accept: pool.AcceptOrg}, false
	}
	return shareFromArgs(args), true
}

// acceptPhrases say whose messages each choice takes.
var acceptPhrases = map[string]string{
	pool.AcceptOrg:  "messages from anyone in the org",
	pool.AcceptMine: "messages only from its owner's machines",
	pool.AcceptNone: "no messages",
}

// sharing says what the org can reach, like "only agents you add".
func (f shareFlags) sharing() string {
	switch {
	case f.all:
		return "every agent"
	case len(f.dirs) > 0:
		var dirs []string
		for _, d := range f.dirs {
			if abs, err := expandDir(d); err == nil {
				d = shortPath(abs)
			}
			dirs = append(dirs, d)
		}
		return "agents in " + strings.Join(dirs, ", ")
	}
	return "only agents you add"
}

func (f shareFlags) describe() string {
	d := "sharing " + f.sharing() + ", taking " + acceptPhrases[f.acceptance()]
	if who := f.starters(); len(who) > 0 {
		d += ", letting " + startersPhrase(who, nil) + " start agents"
	}
	return d
}

// setServiceLocale gives the daemon a UTF-8 locale when it has none, as under launchd and systemd. Without one
// tmux writes "_" for each tab in what it prints, and no agent is found in its panes.
func setServiceLocale(getenv func(string) string, setenv func(string, string) error) {
	for _, name := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		if getenv(name) != "" {
			return
		}
	}
	_ = setenv("LC_CTYPE", "C.UTF-8")
}

func newDaemonCommand() *cobra.Command {
	var share shareFlags
	cmd := &cobra.Command{
		Use: "daemon [--share-all] [--accept org|mine|none] [--allow-start WHO,...]",
		// The service `setup` installs runs this, and `leave` removes it: people rarely type it. The
		// name stays, since every installed service file has it.
		Hidden: true,
		Short:  "Keep this machine connected to the org",
		Long: "Connect to the org's server, report this machine's shared agents every few seconds, and answer read and\n" +
			"send for them. Runs until interrupted, reconnecting when the connection drops. `daemon install` runs it\n" +
			"in the background instead, starting at login.\n\n" +
			"The org reaches only the agents this machine shares, and anyone in it can read a shared agent's\n" +
			"transcript. By default those are the agents and folders you add with `cdrop share`, which the\n" +
			"daemon picks up as you add them. --share-all shares every agent here.\n\n" +
			"A message becomes the agent's next prompt, which it may act on with its permissions, so --accept chooses\n" +
			"who may send one: org (the default) takes messages from anyone in the org, including people via\n" +
			"extensions and mods; mine takes them only from this machine and the machines added by whoever added\n" +
			"it; none takes none. This machine decides, so nobody else in the org can change it.\n\n" +
			"--allow-start says who may start new agents here with `cdrop start AGENT --machine THIS`: org\n" +
			"(any machine in the org), mine (this machine's owner's machines), a machine's name, or a person's ID\n" +
			"(u_…, any machine they added), comma-separated or repeated. A machine named org, mine, or nobody is\n" +
			"machine:NAME. Nobody may by default, whatever --accept says. Agents start in a multiplexer, and the\n" +
			"daemon shares each one. Whoever may start agents here also picks the command line that starts them\n" +
			"(start --command), not only the agent: that is any program, run as you, about as much as an agent\n" +
			"started with a prompt and --trust could do.",
		// A bad flag or argument ends the process before RunE, so the log is trimmed on those paths too:
		// that is the crash loop it is for.
		Args: func(cmd *cobra.Command, args []string) error {
			trimDaemonLog(os.Stderr)
			return cobra.NoArgs(cmd, args)
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			setServiceLocale(os.Getenv, os.Setenv)
			if err := share.check(); err != nil {
				return err
			}
			m, err := membership()
			if err != nil {
				return err
			}
			root, err := localhome.Root()
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			log := slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), nil))
			migrateOnStart(log)
			accept := share.acceptance()
			switch {
			case share.all:
				log.Info("sharing every agent on this machine", "accept", accept)
			default:
				log.Info("sharing added agents and agents in shared folders (cdrop share)", "accept", accept)
			}
			// One scan at a time, shared by the daemon's reports and the requests it answers.
			machine := pool.Machine{Name: m.Machine, NewEnv: newEnv, Providers: allProviders, Home: root, Scans: &pool.Scans{Reuse: daemonScanEvery / 2}}
			if who := share.starters(); len(who) > 0 {
				log.Info("letting others start agents here", "who", strings.Join(who, ","))
				// The daemon keeps the machine connected whatever the config says: one it cannot read leaves
				// agents started from elsewhere to the defaults, and says so in the log.
				if cfg, err := config.LoadCLIConfig(); err != nil {
					log.Warn("agents started from other machines use the defaults", "err", err)
				} else {
					// An app that cannot take a start opens it in a multiplexer instead (Machine.Start).
					machine.LaunchIn = strings.ToLower(cfg.LaunchIn)
					machine.LaunchCommand = cfg.LaunchCommand
					machine.LaunchCommands = cfg.LaunchCommands
				}
			}
			local := pool.Shared{Local: machine, All: share.all, Folders: pool.AddedFolders(root), Added: pool.AddedIDs(root), Machine: m.Machine, Accept: accept, AllowStart: share.starters(), StartIn: pool.StartFolders(root), StartArgs: pool.StartArgs(root)}
			// run ends with ctx, or when a new release is installed and the daemon restarts onto it.
			run, restart := context.WithCancel(ctx)
			defer restart()
			var answering atomic.Int64
			var updated <-chan update.Update
			if auto, err := daemonAutoUpdate(root, log); err != nil {
				log.Info("automatic updates are off", "err", err)
			} else {
				updated = watchForUpdate(run, restart, auto, &answering, log)
			}
			// The namer lives as long as the daemon's connection: a machine removed from the org names nothing.
			naming, stopNaming := context.WithCancel(run)
			go nameAgents(naming, log, m)
			go endOrphans(run, log)
			err = pool.Daemon{Membership: m, Local: local, Accept: accept, AllowStart: share.starters(), Log: log, Answering: &answering, ScanEvery: daemonScanEvery}.Run(run)
			stopNaming()
			if errors.Is(err, pool.ErrRevoked) {
				// The service manager restarts a daemon that exits, which would only be refused again: say
				// so once, and wait to be stopped.
				log.Error(err.Error())
				<-run.Done()
				err = nil
			}
			select {
			case up := <-updated:
				if ctx.Err() == nil {
					return restartInto(up.Path, log)
				}
			default:
			}
			return err
		},
	}
	share.register(cmd)
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		trimDaemonLog(os.Stderr)
		return err
	})
	cmd.AddCommand(newDaemonInstallCommand(), newDaemonUninstallCommand(), newDaemonStatusCommand())
	return cmd
}

func newDaemonInstallCommand() *cobra.Command {
	var share shareFlags
	cmd := &cobra.Command{
		Use:   "install [--share-all] [--accept org|mine|none] [--allow-start WHO,...]",
		Short: "Run the daemon in the background, starting at login",
		Long: "Install the daemon as a launchd agent (macOS, ~/Library/LaunchAgents/" + launchdLabel + ".plist) or a\n" +
			"systemd user service (Linux, " + systemdUnit + "), with these flags, and start it. Installing again replaces\n" +
			"it. The service runs this binary with this shell's PATH.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if _, err := membership(); err != nil {
				return err
			}
			args, err := share.daemonArgs()
			if err != nil {
				return err
			}
			logs, err := installService(args)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "The daemon runs in the background and starts at login (%s).\nLogs: %s\n", share.describe(), logs)
			if goos == "linux" {
				fmt.Fprintln(cmd.OutOrStdout(), "On a server you don't stay logged in to, run `loginctl enable-linger` so it keeps running.")
			}
			return nil
		},
	}
	share.register(cmd)
	return cmd
}

func newDaemonUninstallCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "uninstall",
		Short: "Stop the background daemon and remove its service",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			had, err := uninstallService()
			if err != nil {
				return err
			}
			if !had {
				fmt.Fprintln(cmd.OutOrStdout(), "The daemon is not installed as a service.")
				return nil
			}
			fmt.Fprintln(cmd.OutOrStdout(), "Stopped the daemon and removed its service.")
			return nil
		},
	}
}

func newDaemonStatusCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show whether the background daemon is installed and running",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, ok, err := readService()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if !ok {
				fmt.Fprintln(out, "The daemon is not installed as a service; run `cdrop setup`.")
				return nil
			}
			state := "installed but not running"
			if st.Running {
				state = "running"
				if st.PID > 0 {
					state += fmt.Sprintf(" (pid %d)", st.PID)
				}
			}
			fmt.Fprintf(out, "The daemon is %s, from %s.\n", state, shortPath(st.Path))
			if st.Running {
				return nil
			}
			if e, ok := lastDaemonError(); ok {
				fmt.Fprintf(out, "It last stopped with: %s\n", e.Msg)
				if where, err := daemonLog(); err == nil && goos == "darwin" {
					when := ago(e.At) + " ago"
					if when == "now ago" {
						when = "just now"
					}
					fmt.Fprintf(out, "(from %s, %s)\n", shortPath(where), when)
				}
				if fix := daemonErrorFix(e.Msg); fix != "" {
					fmt.Fprintln(out, fix)
				}
			}
			return nil
		},
	}
}

// expandDir makes a shared directory absolute, expanding ~, and checks that it is one.
func expandDir(d string) (string, error) {
	path := d
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := userHome()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, strings.TrimPrefix(path, "~"))
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("--share %s: %w", d, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("--share %s: not a directory", d)
	}
	return abs, nil
}

// orgFlags are the selector flags list and send take once a machine has joined an org.
type orgFlags struct {
	machine, cwd string
	local        bool
}

func (f *orgFlags) register(cmd *cobra.Command, verb string) {
	cmd.Flags().StringVar(&f.machine, "machine", "", verb+" agents on this machine of the org")
	cmd.Flags().StringVar(&f.cwd, "cwd", "", verb+" agents working in this directory or below it")
	cmd.Flags().BoolVar(&f.local, "local", false, "only this machine's sessions, with the local IDs (as before joining an org)")
}

func (f orgFlags) set() bool { return f.machine != "" || f.cwd != "" }

// selector builds the org selector, refusing filters only local mode has.
func (f orgFlags) selector(filter sessionFilter) (pool.Selector, error) {
	if filter.byPlace() {
		return pool.Selector{}, fmt.Errorf("--in, --session, --window, and --pane work with --local only for now")
	}
	sel := pool.Selector{Machine: f.machine, Kind: strings.ToLower(filter.agent)}
	if f.cwd != "" {
		abs, err := filepath.Abs(f.cwd)
		if err != nil {
			return sel, err
		}
		sel.Cwd = abs
	}
	return sel, nil
}

// here is this machine, for the calls that reach its own sessions without the server.
func here(m pool.Membership) pool.Machine {
	return pool.Machine{Name: m.Machine, NewEnv: newEnv, Providers: allProviders}
}

// mine is this machine's sessions, when sel can select them. What this machine cannot find out about
// itself leaves the org's list as it is.
func mine(ctx context.Context, m pool.Membership, sel pool.Selector) []pool.Agent {
	if sel.Machine != "" && sel.Machine != m.Machine {
		return nil
	}
	list, _ := here(m).Agents(ctx)
	return list
}

// orgAgents lists the org's agents, with every session on this machine among them.
func orgAgents(ctx context.Context, m pool.Membership, sel pool.Selector) ([]pool.Listed, error) {
	shared, err := (pool.Client{Membership: m}).List(ctx, sel)
	if err != nil {
		return nil, err
	}
	return pool.WithHere(shared, sel, m.Machine, mine(ctx, m, sel)), nil
}

// orgList prints the agents `list` shows across the org. The server picks them, so a large org sends
// only those; a server older than that sends every agent, and they are picked here the same way.
func orgList(cmd *cobra.Command, m pool.Membership, q pool.ListQuery, asJSON bool) error {
	q.Here, q.Limit = mine(cmd.Context(), m, q.Selector), pool.ListCap
	client := pool.Client{Membership: m}
	page, err := client.ListView(cmd.Context(), q)
	if errors.Is(err, pool.ErrUnsupported) {
		var shared []pool.Listed
		if shared, err = client.List(cmd.Context(), q.Selector); err == nil {
			page = q.Page(pool.WithHere(shared, q.Selector, m.Machine, q.Here))
		}
	}
	if err != nil {
		return err
	}
	if page.Matched > pool.ListCap {
		return errListTooLong(page.Matched)
	}
	// An older server ignores Statuses and Owner, so they are applied here too.
	list, hidden := slices.DeleteFunc(page.Agents, func(a pool.Listed) bool { return !q.Keeps(a) }), page.Hidden
	if asJSON {
		sayHidden(cmd.ErrOrStderr(), hidden, "idle or offline")
		return writeJSON(cmd.OutOrStdout(), list)
	}
	if len(list) == 0 {
		if hidden > 0 {
			fmt.Fprintf(cmd.OutOrStdout(), "No agents in org %s are working or blocked.\n", m.Org)
		} else {
			fmt.Fprintf(cmd.OutOrStdout(), "No agents in org %s.\n", m.Org)
		}
		sayHidden(cmd.ErrOrStderr(), hidden, "idle or offline")
		return nil
	}
	hereOnly := 0
	for _, a := range list {
		if a.HereOnly {
			hereOnly++
		}
	}
	columns := []string{"ID", "AGENT", "STATUS", "ACTIVE", "CWD", "NAME", "WHERE"}
	hasOwner := slices.ContainsFunc(list, func(a pool.Listed) bool { return a.Owner != nil })
	if hasOwner {
		columns = append(columns, "OWNER")
	}
	hasStarter := slices.ContainsFunc(list, func(a pool.Listed) bool { return a.StartedBy != "" })
	if hasStarter {
		columns = append(columns, "STARTED BY")
	}
	if hereOnly > 0 {
		columns = append(columns, "NETWORK")
	}
	t := newTable(cmd.OutOrStdout(), columns...)
	for _, a := range list {
		id := a.Address()
		if a.Role != pool.RoleMain {
			id = "└ " + id
		}
		active, _ := time.Parse(time.RFC3339Nano, a.LastActive)
		cwd := a.Cwd
		if a.Machine == m.Machine {
			cwd = shortPath(cwd)
		}
		row := []string{id, a.Kind, a.Status, ago(active), cwd,
			truncateRunes(strings.Join(strings.Fields(a.Name), " "), 70), firstNonEmptyString(a.LocationLabel, "-")}
		if hasOwner {
			owner := "-"
			if a.Owner != nil {
				owner = truncateRunes(a.Owner.Name, 30)
				if a.Owner.ID != "" {
					owner += " (" + a.Owner.ID + ")"
				}
			}
			row = append(row, owner)
		}
		if hasStarter {
			row = append(row, a.StarterLabel())
		}
		if hereOnly > 0 {
			row = append(row, map[bool]string{false: "org", true: "here only"}[a.HereOnly])
		}
		t.row(row...)
	}
	if err := t.flush(); err != nil {
		return err
	}
	sayHidden(cmd.ErrOrStderr(), hidden, "idle or offline")
	if hereOnly > 0 {
		fmt.Fprintf(cmd.ErrOrStderr(), "%d on this machine are here only: commands run here reach them, the rest of %s does not. `cdrop share` adds them.\n", hereOnly, m.Org)
	}
	return nil
}

// orgRead reads an org agent: this machine's directly, others through the server.
func orgRead(ctx context.Context, m pool.Membership, machine, session string, opts pool.ReadOptions) (pool.ReadResult, error) {
	if machine == m.Machine {
		return here(m).Read(ctx, pool.LocalRead{ID: session, ReadOptions: opts})
	}
	id := machine
	if session != "" {
		id += "/" + session
	}
	return (pool.Client{Membership: m}).Read(ctx, id, opts)
}

// onThisMachine reports whether an agent ID names a session on this machine, and which: the org's ID
// for it (<this machine>/<session>), or the bare session ID that `list --local` and the briefing show.
func onThisMachine(m pool.Membership, id string) (session string, ok bool) {
	machine, session, isOrg := pool.SplitID(id)
	switch {
	case pool.IsAgentAddress(id):
		return "", false
	case !isOrg:
		return id, id != "" && !pool.IsPeopleTarget(id)
	case machine == m.Machine:
		return session, true
	}
	return "", false
}

// localSend delivers text to a session on this machine as the agent this command runs under, if it
// runs under one, and tells the org's console, as `send` does.
func localSend(ctx context.Context, m pool.Membership, session, text string) (pool.SendResult, error) {
	env, providers, idx, err := discover(ctx)
	if err != nil {
		return pool.SendResult{}, err
	}
	target, err := idx.Resolve(session)
	if err != nil {
		return pool.SendResult{}, err
	}
	var opts agents.SendOptions
	me, selfErr := agents.Self(ctx, env, idx, selfPID())
	if selfErr == nil {
		opts.ReplyTo = me.ID
	}
	at := time.Now()
	got, _, err := agents.Send(ctx, env, providers, idx, target, text, opts)
	if selfErr == nil {
		reportSent(ctx, me, "send", text, "", []sentTo{{session: target, via: got.Delivery, at: at, err: err}})
	}
	if err != nil {
		return pool.SendResult{}, err
	}
	return pool.SendResult{ID: m.Machine + "/" + target.ID, Delivered: true, Via: got.Delivery}, nil
}

// localAsk answers a question about a session on this machine from its transcript, the same way.
// notAnAgent is what ask says of a target no agent here has, which may be meant for a person: a person is asked
// with send, by their ID.
func notAnAgent(target string, err error) error {
	if errors.Is(err, agents.ErrNotFound) && pool.MayBePerson(target) {
		return fmt.Errorf("no agent here is called %q. If that is a person, send them the question by their ID from `cdrop people`: ask is for agents, and a person's answer comes back to the agent that sent it", target)
	}
	return err
}

// notAPersonID is what send says of a target no agent here has that is no person's ID either, such as a name: a
// person is reached by their ID only, so a name is never guessed at.
func notAPersonID(target string, err error) error {
	if errors.Is(err, agents.ErrNotFound) && pool.MayBePerson(target) {
		return fmt.Errorf("no agent here is called %q. A person is reached by their ID, like u_1a2b3c, never by their name: `cdrop people` lists them", target)
	}
	return err
}

func localAsk(ctx context.Context, session, question, from string) (string, error) {
	env, providers, idx, err := discover(ctx)
	if err != nil {
		return "", err
	}
	s, err := idx.Resolve(session)
	if err != nil {
		return "", notAnAgent(session, err)
	}
	opts := agents.SendOptions{From: from}
	me, selfErr := agents.Self(ctx, env, idx, selfPID())
	if selfErr == nil {
		opts.ReplyTo = me.ID
	}
	answer, err := agents.Ask(ctx, env, providers, s, question, opts)
	if selfErr == nil {
		reportSent(ctx, me, "ask", question, answer, []sentTo{{session: s, err: err}})
	}
	return answer, err
}

// printEntries prints a transcript in this machine's time zone.
func printEntries(w io.Writer, entries []pool.Entry) {
	pool.WriteStyledEntries(w, entries, time.Local, entryStyle(w))
}

// printReadHeader names the agent being read and what it is doing.
func printReadHeader(w io.Writer, id, kind, status, cwd string) {
	p := paintFor(w)
	parts := []string{p.bold(id), kind}
	if status != "" && status != agents.StatusUnknown {
		parts = append(parts, p.status(status))
	}
	if cwd != "" {
		parts = append(parts, p.dim(shortPath(cwd)))
	}
	head := strings.Join(parts, p.dim(" · "))
	if p {
		head = p.accent("◆") + " " + head
	}
	fmt.Fprintf(w, "%s\n\n", head)
}

// orgSend sends to the selected org agents and reports each result.
func orgSend(cmd *cobra.Command, m pool.Membership, target pool.Selector, text, from, agent string) error {
	out, err := (pool.Client{Membership: m}).Send(cmd.Context(), pool.SendRequest{Target: target, Text: text, From: from, Agent: agent})
	if err != nil {
		return err
	}
	failed := 0
	for _, r := range out.Results {
		if r.Error != nil {
			sayFailed(cmd.ErrOrStderr(), "failed to send to %s: %s", r.ID, r.Error.Message)
			failed++
			continue
		}
		sayDone(cmd.ErrOrStderr(), "sent to %s via %s", r.ID, r.Via)
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d agents did not get the message", failed, len(out.Results))
	}
	return nil
}

// callerAgent is the ID of the agent session running this command, or "" when
// a person runs it.
func callerAgent(ctx context.Context) string { return callerStarter(ctx).ID }

// callerStarter is the agent session running this command, as the agent a start is for; none when a
// person runs it.
func callerStarter(ctx context.Context) agents.Starter {
	env, err := newEnv()
	if err != nil {
		return agents.Starter{}
	}
	idx := agents.Discover(ctx, env, agents.SelfProviders(ctx, env, allProviders(), selfPID()))
	me, err := agents.Self(ctx, env, idx, selfPID())
	if err != nil {
		return agents.Starter{}
	}
	return agents.Starter{ID: me.ID, PID: me.PID}
}

// daemonScanEvery is how often the daemon looks at this machine's agents; zero is pool's default. Tests
// shorten it.
var daemonScanEvery time.Duration

// orgWaitEvery is how often orgWaitReply reads the agent.
var orgWaitEvery = 2 * time.Second

// orgSendWait sends to one org agent, then reads it until it has answered and
// settled, and prints the answer.
func orgSendWait(cmd *cobra.Command, m pool.Membership, id, text, from, agent string, timeout time.Duration) error {
	c := pool.Client{Membership: m}
	before, err := c.Read(cmd.Context(), id, pool.ReadOptions{Last: 1})
	// An agent this machine may not read, such as someone's personal hire, still takes its
	// messages by its own rules: the message is sent, and its answer not waited for.
	var perr *pool.Error
	unread := errors.As(err, &perr) && perr.Code == "forbidden"
	if err != nil && !unread {
		return err
	}
	if err := orgSend(cmd, m, pool.Selector{ID: id}, text, from, agent); err != nil {
		return err
	}
	if unread {
		fmt.Fprintf(cmd.ErrOrStderr(), "%s is not yours to read, so its answer is not shown\n", id)
		return nil
	}
	return orgWaitReply(cmd, c, id, text, before.Cursor, 0, timeout, cmd.OutOrStdout())
}

// orgWaitReply reads an org agent, from after the cursor (empty: from its start), until it has answered
// text and settled, and prints the answer to w. prior is how many entries held text before it was sent.
func orgWaitReply(cmd *cobra.Command, c pool.Client, id, text, after string, prior int, timeout time.Duration, w io.Writer) error {
	ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
	defer cancel()
	unchanged, last := 0, -1
	for {
		res, err := c.Read(ctx, id, pool.ReadOptions{All: true, After: after})
		var perr *pool.Error
		if errors.As(err, &perr) && perr.Code == "not_found" {
			return fmt.Errorf("%s is no longer live", id)
		}
		if err == nil {
			if len(res.Entries) == last {
				unchanged++
			} else {
				unchanged, last = 0, len(res.Entries)
			}
			status := res.Agent.Status
			settled := status == "idle" || status == "blocked" || (status == "unknown" && unchanged >= 3)
			if reply, ok := pool.ReplyAfter(res.Entries, text, prior); ok && settled {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s is %s\n", id, status)
				printEntries(w, reply)
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out after %s waiting for %s to answer", timeout, id)
		case <-time.After(orgWaitEvery):
		}
	}
}

// sendOnce sends one org agent a message that is delivered once, however often it is sent with this key.
func sendOnce(cmd *cobra.Command, target, text, from, key string) error {
	m, _, _, isOrg, err := orgID(target)
	if err != nil {
		return err
	}
	if !isOrg {
		return fmt.Errorf("--idempotency-key takes an agent's org ID (<machine>/<session>): the org's server is what remembers the key")
	}
	out, err := (pool.Client{Membership: m}).Send(cmd.Context(), pool.SendRequest{Target: pool.Selector{ID: target}, Text: text, From: from, Agent: callerAgent(cmd.Context()), IdempotencyKey: key})
	if err != nil {
		return err
	}
	if !out.Idempotent {
		sayWarning(cmd.ErrOrStderr(), "the org's server is too old to know --idempotency-key: the message was sent, and sending it again would deliver it twice")
	}
	for _, r := range out.Results {
		if out.Duplicate {
			sayDone(cmd.ErrOrStderr(), "already sent to %s", r.ID)
		} else {
			sayDone(cmd.ErrOrStderr(), "sent to %s via %s", r.ID, r.Via)
		}
		fmt.Fprintln(cmd.OutOrStdout(), r.ID)
	}
	return nil
}
