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
	"syscall"
	"text/tabwriter"
	"time"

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

// joined returns the membership, or ok=false when this machine has not joined an org.
func joined() (pool.Membership, bool, error) {
	m, err := membership()
	if errors.Is(err, pool.ErrNotJoined) {
		return m, false, nil
	}
	return m, err == nil, err
}

// orgID splits an org agent ID when this machine has joined an org.
func orgID(target string) (m pool.Membership, machine, session string, ok bool, err error) {
	machine, session, ok = pool.SplitID(target)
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
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: the server did not confirm: %v\n", err)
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
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not remove the daemon service: %v\n", err)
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
	cmd.Flags().StringSliceVar(&f.allowStart, "allow-start", nil, "who may start new agents here: org, mine (your machines), machine names, or people's IDs (u_…, from `machines --json`); nobody by default")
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
			"who may send one: org (the default) takes messages from anyone in the org, including people replying on\n" +
			"Slack or Linear and mods; mine takes them only from this machine and the machines added by whoever added\n" +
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
			machine := pool.Machine{Name: m.Machine, NewEnv: newEnv, Providers: allProviders, Home: root}
			if who := share.starters(); len(who) > 0 {
				log.Info("letting others start agents here", "who", strings.Join(who, ","))
				// The daemon keeps the machine connected whatever the config says: one it cannot read leaves
				// agents started from elsewhere to the defaults, and says so in the log.
				if cfg, err := config.LoadCLIConfig(); err != nil {
					log.Warn("agents started from other machines use the defaults", "err", err)
				} else {
					// An app needs a person to send the first message; remote starts use a multiplexer.
					if agents.LaunchApp(cfg.LaunchIn) == "" {
						machine.LaunchIn = strings.ToLower(cfg.LaunchIn)
					}
					machine.LaunchCommand = cfg.LaunchCommand
					machine.LaunchCommands = cfg.LaunchCommands
				}
			}
			local := pool.Shared{Local: machine, All: share.all, Folders: pool.AddedFolders(root), Added: pool.AddedIDs(root), Machine: m.Machine, Accept: accept, AllowStart: share.starters()}
			// The namer lives as long as the daemon's connection: a machine removed from the org names nothing.
			naming, stopNaming := context.WithCancel(ctx)
			go nameAgents(naming, log, m)
			err = pool.Daemon{Membership: m, Local: local, Accept: accept, Log: log}.Run(ctx)
			stopNaming()
			if !errors.Is(err, pool.ErrRevoked) {
				return err
			}
			// The service manager restarts a daemon that exits, which would only be refused again: say so
			// once, and wait to be stopped.
			log.Error(err.Error())
			<-ctx.Done()
			return nil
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

// orgAgent is an agent as `list` shows it on a machine in an org.
type orgAgent struct {
	pool.Agent
	// HereOnly is set for a session on this machine that the org cannot reach: the machine does not
	// share it, or its daemon is not connected. Commands run on this machine reach it all the same.
	HereOnly bool `json:"here_only,omitempty"`
}

// here is this machine, for the calls that reach its own sessions without the server.
func here(m pool.Membership) pool.Machine {
	return pool.Machine{Name: m.Machine, NewEnv: newEnv, Providers: allProviders}
}

// orgAgents lists the org's agents, with every session on this machine among them. The server knows
// only what each machine's daemon shares, and an agent here works beside the rest of this machine's
// sessions whether the org sees them or not.
func orgAgents(ctx context.Context, m pool.Membership, sel pool.Selector) ([]orgAgent, error) {
	shared, err := (pool.Client{Membership: m}).List(ctx, sel)
	if err != nil {
		return nil, err
	}
	return withHere(ctx, m, sel, shared), nil
}

// withHere adds this machine's sessions to the org's agents: those the org does not have, and those it
// has as offline. shared must hold every agent of this machine the org has that sel selects.
func withHere(ctx context.Context, m pool.Membership, sel pool.Selector, shared []pool.Agent) []orgAgent {
	list := make([]orgAgent, len(shared))
	at := map[string]int{}
	for i, a := range shared {
		list[i], at[a.ID] = orgAgent{Agent: a}, i
	}
	if sel.Machine != "" && sel.Machine != m.Machine {
		return list
	}
	// What this machine cannot find out about itself leaves the org's list as it is.
	mine, _ := here(m).Agents(ctx)
	for _, a := range mine {
		if !sel.Matches(a) {
			continue
		}
		if i, ok := at[a.ID]; !ok {
			list = append(list, orgAgent{Agent: a, HereOnly: true})
		} else if list[i].Status == pool.StatusOffline {
			list[i] = orgAgent{Agent: a, HereOnly: true}
		}
	}
	return list
}

// orgList prints the agents `list` shows across the org. The server picks the other machines' agents,
// so a large org sends only those; a server older than that sends them all, and they are picked here.
func orgList(cmd *cobra.Command, m pool.Membership, q pool.ListQuery, asJSON bool) error {
	q.Limit = pool.ListCap
	page, err := (pool.Client{Membership: m}).ListView(cmd.Context(), q)
	if errors.Is(err, pool.ErrUnsupported) {
		page.Agents, err = (pool.Client{Membership: m}).List(cmd.Context(), q.Selector)
	}
	if err != nil {
		return err
	}
	if page.Matched > pool.ListCap {
		return errListTooLong(page.Matched)
	}
	list := withHere(cmd.Context(), m, q.Selector, page.Agents)
	if q.TopLevel {
		kept := list[:0]
		for _, a := range list {
			if a.Role == pool.RoleMain {
				kept = append(kept, a)
			}
		}
		list = kept
	}
	list, hidden := pool.Arrange(q.View, list, func(a orgAgent) pool.Row { return pool.AgentRow(a.Agent) })
	hidden += page.Hidden
	if len(list) > pool.ListCap {
		return errListTooLong(len(list))
	}
	if asJSON {
		if list == nil {
			list = []orgAgent{}
		}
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
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
	header := "ID\tAGENT\tSTATUS\tACTIVE\tCWD\tNAME\tWHERE"
	if hereOnly > 0 {
		header += "\tNETWORK"
	}
	fmt.Fprintln(w, header)
	for _, a := range list {
		id := a.ID
		if a.Role != pool.RoleMain {
			id = "└ " + id
		}
		active, _ := time.Parse(time.RFC3339Nano, a.LastActive)
		cwd := a.Cwd
		if a.Machine == m.Machine {
			cwd = shortPath(cwd)
		}
		row := fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%s\t%s", id, a.Kind, a.Status, ago(active), cwd,
			truncateRunes(strings.Join(strings.Fields(a.Name), " "), 70), firstNonEmptyString(a.LocationLabel, "-"))
		if hereOnly > 0 {
			row += "\t" + map[bool]string{false: "org", true: "here only"}[a.HereOnly]
		}
		fmt.Fprintln(w, row)
	}
	if err := w.Flush(); err != nil {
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
	return (pool.Client{Membership: m}).Read(ctx, machine+"/"+session, opts)
}

// onThisMachine reports whether an agent ID names a session on this machine, and which: the org's ID
// for it (<this machine>/<session>), or the bare session ID that `list --local` and the briefing show.
func onThisMachine(m pool.Membership, id string) (session string, ok bool) {
	machine, session, isOrg := pool.SplitID(id)
	switch {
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
	got, err := agents.Send(ctx, env, providers, idx, target, text, opts)
	if selfErr == nil {
		reportSent(ctx, me, "send", text, "", []sentTo{{session: target, via: got.Delivery, at: at, err: err}})
	}
	if err != nil {
		return pool.SendResult{}, err
	}
	return pool.SendResult{ID: m.Machine + "/" + target.ID, Delivered: true, Via: got.Delivery}, nil
}

// localAsk answers a question about a session on this machine from its transcript, the same way.
func localAsk(ctx context.Context, session, question, from string) (string, error) {
	env, providers, idx, err := discover(ctx)
	if err != nil {
		return "", err
	}
	s, err := idx.Resolve(session)
	if err != nil {
		return "", err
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

// printEntries prints a transcript: each prompt and reply in full, and each run of tool calls between them
// as its last few calls, one line each.
func printEntries(w io.Writer, entries []pool.Entry) {
	if len(entries) == 0 {
		fmt.Fprintln(w, "(no messages)")
		return
	}
	entries = pool.CollapseTools(entries, pool.ToolsShown)
	for i := 0; i < len(entries); {
		if i > 0 {
			fmt.Fprintln(w)
		}
		e := entries[i]
		if e.Type == "tool" {
			j := i
			for j < len(entries) && entries[j].Type == "tool" {
				j++
			}
			printTools(w, entries[i:j])
			i = j
			continue
		}
		switch e.Type {
		case "compacted":
			fmt.Fprintf(w, "── compacted (%s)%s\nThe conversation was compacted; what came before was summarized.\n", e.Trigger, entryStamp(e))
		default:
			fmt.Fprintf(w, "── %s%s\n%s\n", e.Type, entryStamp(e), e.Text)
		}
		i++
	}
}

// printTools prints a collapsed run of tool calls: how many there were, then the last few.
func printTools(w io.Writer, tools []pool.Entry) {
	calls := "1 tool call"
	if n := len(tools) + tools[0].Earlier; n > 1 {
		calls = fmt.Sprintf("%d tool calls", n)
	}
	start := tools[0]
	if start.Since != "" {
		start.Time = start.Since
	}
	fmt.Fprintf(w, "── %s%s\n", calls, entryStamp(start))
	if tools[0].Earlier > 0 {
		fmt.Fprintf(w, "  … %d earlier\n", tools[0].Earlier)
	}
	for _, e := range tools {
		line := "  " + e.Name
		if t, ok := entryTime(e); ok {
			line = "  " + t.Format("15:04") + " " + e.Name
		}
		if e.Input != "" {
			line += ": " + e.Input
		}
		switch {
		case e.Failed && e.Result != "":
			line += "  ✗ " + e.Result
		case e.Failed:
			line += "  ✗ failed"
		case e.Result != "":
			line += "  → " + e.Result
		}
		fmt.Fprintln(w, line)
	}
}

// entryStamp is " · " and the entry's local date and time, or "" when it has none.
func entryStamp(e pool.Entry) string {
	if t, ok := entryTime(e); ok {
		return " · " + t.Format("Jan 2 15:04")
	}
	return ""
}

func entryTime(e pool.Entry) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, e.Time)
	if err != nil {
		return time.Time{}, false
	}
	return t.Local(), true
}

// printReadHeader names the agent being read and what it is doing.
func printReadHeader(w io.Writer, id, kind, status, cwd string) {
	parts := []string{id, kind}
	if status != "" && status != agents.StatusUnknown {
		parts = append(parts, status)
	}
	if cwd != "" {
		parts = append(parts, shortPath(cwd))
	}
	fmt.Fprintf(w, "%s\n\n", strings.Join(parts, " · "))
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
			fmt.Fprintf(cmd.ErrOrStderr(), "failed to send to %s: %s\n", r.ID, r.Error.Message)
			failed++
			continue
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "sent to %s via %s\n", r.ID, r.Via)
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d agents did not get the message", failed, len(out.Results))
	}
	return nil
}

// callerAgent is the ID of the agent session running this command, or "" when
// a person runs it.
func callerAgent(ctx context.Context) string {
	env, _, idx, err := discover(ctx)
	if err != nil {
		return ""
	}
	me, err := agents.Self(ctx, env, idx, selfPID())
	if err != nil {
		return ""
	}
	return me.ID
}

// orgWaitEvery is how often orgWaitReply reads the agent.
var orgWaitEvery = 2 * time.Second

// orgSendWait sends to one org agent, then reads it until it has answered and
// settled, and prints the answer.
func orgSendWait(cmd *cobra.Command, m pool.Membership, id, text, from, agent string, timeout time.Duration) error {
	c := pool.Client{Membership: m}
	before, err := c.Read(cmd.Context(), id, pool.ReadOptions{Last: 1})
	if err != nil {
		return err
	}
	if err := orgSend(cmd, m, pool.Selector{ID: id}, text, from, agent); err != nil {
		return err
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
