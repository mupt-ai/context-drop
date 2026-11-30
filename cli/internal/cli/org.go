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
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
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

func newJoinCommand() *cobra.Command {
	var server, name string
	var share shareFlags
	var noDaemon, noAgents, yes bool
	cmd := &cobra.Command{
		Use:   "join TOKEN [--share DIR... | --share-all] [--yes]",
		Short: "Add this machine to an org and set it up: the daemon, and every agent harness",
		Long: "Exchange an org's join token for a credential for this machine, saved in ~/.context-drop/org.json. Once\n" +
			"joined, list, read, and send work across the org, with agent IDs like <machine>/<session>.\n\n" +
			"Then join sets up the machine:\n" +
			"  - the daemon, as a launchd agent (macOS) or systemd user service (Linux) that starts at login, sharing\n" +
			"    the agents --share or --share-all names (asked at a terminal); see `context-drop daemon install`.\n" +
			"  - each installed harness (Claude Code, Codex, OpenCode, Pi): the context-drop MCP server, and\n" +
			"    permission to run `context-drop reply` so agents answer people without asking; see\n" +
			"    `context-drop setup agents`. It shows the changes and asks first, unless --yes.\n" +
			"--no-daemon and --no-agents skip either part.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if m, isJoined, err := joined(); err != nil {
				return err
			} else if isJoined {
				return fmt.Errorf("this machine already joined org %s as %s; run `context-drop leave` first", m.Org, m.Machine)
			}
			if err := share.check(); err != nil {
				return err
			}
			if name == "" {
				host, err := os.Hostname()
				if err != nil {
					return err
				}
				name = pool.MachineName(host)
			}
			if !pool.ValidMachineName(name) {
				return fmt.Errorf("--name %q: use lowercase letters, digits, and dashes", name)
			}
			m, err := pool.Join(cmd.Context(), nil, server, strings.TrimSpace(args[0]), name)
			if err != nil {
				return err
			}
			root, err := localhome.Ensure()
			if err != nil {
				return err
			}
			if err := pool.SaveMembership(root, m); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Joined org %s as %s.\n", m.Org, m.Machine)
			interactive := isInteractive(cmd)
			var ui setupUI
			if interactive {
				ui = newPrompter(cmd)
			}
			var failed []string
			if !noDaemon {
				if err := joinDaemon(cmd, ui, share); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "The daemon is not set up: %v\n", err)
					failed = append(failed, "the daemon")
				}
			}
			if !noAgents {
				if err := setupAgents(cmd, ui, yes); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "Agents are not set up: %v\n", err)
					failed = append(failed, "agents")
				}
			}
			if len(failed) > 0 {
				return fmt.Errorf("joined org %s, but %s failed to set up (see above)", m.Org, strings.Join(failed, " and "))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&server, "server", pool.DefaultServer, "the Context Drop server")
	cmd.Flags().StringVar(&name, "name", "", "this machine's name in the org (default: from the hostname)")
	share.register(cmd)
	cmd.Flags().BoolVar(&noDaemon, "no-daemon", false, "don't install the daemon service")
	cmd.Flags().BoolVar(&noAgents, "no-agents", false, "don't set up agent harnesses")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "set up agent harnesses without asking")
	return cmd
}

// joinDaemon installs the daemon service after a join. Without --share or --share-all it asks at a
// terminal, and elsewhere says how to install it later.
func joinDaemon(cmd *cobra.Command, ui setupUI, share shareFlags) error {
	out := cmd.OutOrStdout()
	if !share.set() {
		if ui == nil {
			readOnly := ""
			if share.readOnly {
				readOnly = " --read-only"
			}
			fmt.Fprintf(out, "To keep this machine connected, run `context-drop daemon install --share DIR%s` (or --share-all).\n", readOnly)
			return nil
		}
		asked, err := askShare(ui)
		if err != nil {
			return err
		}
		share.dirs, share.all = asked.dirs, asked.all
	}
	args, err := share.daemonArgs()
	if err != nil {
		return err
	}
	logs, err := installService(args)
	if errors.Is(err, errNoServiceManager) {
		fmt.Fprintf(out, "There is no launchd or systemd here; keep `context-drop daemon %s` running yourself.\n", strings.Join(args, " "))
		return nil
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "✓ The daemon runs in the background and starts at login (%s). Logs: %s\n", share.describe(), logs)
	return nil
}

// askShare asks which agents the org may reach.
func askShare(ui setupUI) (shareFlags, error) {
	var share shareFlags
	i, err := ui.choose("Which of this machine's agents can the org reach?",
		"Anyone in the org can read a shared agent and send it instructions.",
		[]string{"Agents working in one folder", "Every agent on this machine"}, 0)
	if err != nil {
		return share, err
	}
	if i == 1 {
		share.all = true
		return share, nil
	}
	def := "."
	if home, err := userHome(); err == nil {
		if info, err := os.Stat(filepath.Join(home, "code")); err == nil && info.IsDir() {
			def = "~/code"
		}
	}
	dir, err := ui.ask("Folder", "Agents working in it or below it are shared.", def, func(d string) error {
		_, err := shareDirs([]string{d})
		return err
	})
	share.dirs = []string{dir}
	return share, err
}

func newLeaveCommand() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "leave",
		Short: "Remove this machine from its org and revoke its credential",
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
			root, err := localhome.Root()
			if err != nil {
				return err
			}
			if err := os.Remove(pool.MembershipPath(root)); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Left org %s.\n", m.Org)
			if had, err := uninstallService(); err != nil && !errors.Is(err, errNoServiceManager) {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not remove the daemon service: %v\n", err)
			} else if had {
				fmt.Fprintln(cmd.OutOrStdout(), "Stopped and removed the daemon service.")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "forget the org here even if the server cannot be reached")
	return cmd
}

// shareFlags choose which of this machine's agents the org can reach.
type shareFlags struct {
	dirs     []string
	all      bool
	readOnly bool
}

func (f *shareFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringArrayVar(&f.dirs, "share", nil, "share agents working in this directory or below it (repeatable)")
	cmd.Flags().BoolVar(&f.all, "share-all", false, "share every agent on this machine")
	cmd.Flags().BoolVar(&f.readOnly, "read-only", false, "let the org read shared agents but not send to them")
}

func (f shareFlags) set() bool { return len(f.dirs) > 0 || f.all }

func (f shareFlags) check() error {
	if len(f.dirs) > 0 && f.all {
		return fmt.Errorf("use --share or --share-all, not both")
	}
	return nil
}

// daemonArgs are the daemon's flags for these choices, with each directory made absolute.
func (f shareFlags) daemonArgs() ([]string, error) {
	if err := f.check(); err != nil {
		return nil, err
	}
	var args []string
	if f.all {
		args = append(args, "--share-all")
	}
	for _, d := range f.dirs {
		abs, err := expandDir(d)
		if err != nil {
			return nil, err
		}
		args = append(args, "--share", abs)
	}
	if len(args) == 0 {
		return nil, fmt.Errorf("choose what the org can reach: --share DIR (repeatable) or --share-all")
	}
	if f.readOnly {
		args = append(args, "--read-only")
	}
	return args, nil
}

func (f shareFlags) describe() string {
	what := "sharing every agent"
	if !f.all {
		var dirs []string
		for _, d := range f.dirs {
			if abs, err := expandDir(d); err == nil {
				d = shortPath(abs)
			}
			dirs = append(dirs, d)
		}
		what = "sharing agents in " + strings.Join(dirs, ", ")
	}
	if f.readOnly {
		what += ", read-only"
	}
	return what
}

func newDaemonCommand() *cobra.Command {
	var share shareFlags
	cmd := &cobra.Command{
		Use:   "daemon (--share DIR... | --share-all) [--read-only]",
		Short: "Keep this machine connected to its org",
		Long: "Connect to the org's server, report this machine's shared agents every few seconds, and answer read and\n" +
			"send for them. Runs until interrupted, reconnecting when the connection drops. `daemon install` runs it\n" +
			"in the background instead, starting at login.\n\n" +
			"Anyone in the org can read a shared agent's transcript and, unless --read-only, send it instructions it\n" +
			"may act on with its permissions. Share only what the org should reach: --share DIR (repeatable) shares\n" +
			"agents working in DIR or below it, --share-all shares every agent on this machine.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !share.set() {
				return fmt.Errorf("choose what the org can reach: --share DIR (repeatable) or --share-all")
			}
			if err := share.check(); err != nil {
				return err
			}
			dirs, err := shareDirs(share.dirs)
			if err != nil {
				return err
			}
			m, err := membership()
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			log := slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), nil))
			if share.all {
				log.Info("sharing every agent on this machine", "read_only", share.readOnly)
			} else {
				log.Info("sharing agents working in", "dirs", dirs, "read_only", share.readOnly)
			}
			local := pool.Shared{Local: pool.Machine{Name: m.Machine}, All: share.all, Dirs: dirs, ReadOnly: share.readOnly}
			return pool.Daemon{Membership: m, Local: local, Log: log}.Run(ctx)
		},
	}
	share.register(cmd)
	cmd.AddCommand(newDaemonInstallCommand(), newDaemonUninstallCommand(), newDaemonStatusCommand())
	return cmd
}

func newDaemonInstallCommand() *cobra.Command {
	var share shareFlags
	cmd := &cobra.Command{
		Use:   "install (--share DIR... | --share-all) [--read-only]",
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
				fmt.Fprintln(out, "The daemon is not installed as a service; run `context-drop daemon install --share DIR`.")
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
			return nil
		},
	}
}

// shareDirs resolves the shared directories, keeping both the path as given
// and its symlink-free form so an agent's working directory matches either.
func shareDirs(in []string) ([]string, error) {
	var out []string
	for _, d := range in {
		abs, err := expandDir(d)
		if err != nil {
			return nil, err
		}
		out = append(out, abs)
		if real, err := filepath.EvalSymlinks(abs); err == nil && real != abs {
			out = append(out, real)
		}
	}
	return out, nil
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

func orgList(cmd *cobra.Command, m pool.Membership, sel pool.Selector, topLevelOnly, asJSON bool) error {
	list, err := (pool.Client{Membership: m}).List(cmd.Context(), sel)
	if err != nil {
		return err
	}
	if topLevelOnly {
		kept := list[:0]
		for _, a := range list {
			if a.Role == pool.RoleMain {
				kept = append(kept, a)
			}
		}
		list = kept
	}
	if asJSON {
		if list == nil {
			list = []pool.Agent{}
		}
		return writeJSON(cmd.OutOrStdout(), list)
	}
	if len(list) == 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "No agents in org %s.\n", m.Org)
		return nil
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tAGENT\tSTATUS\tACTIVE\tCWD\tNAME\tWHERE")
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
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", id, a.Kind, a.Status, ago(active), cwd,
			truncateRunes(strings.Join(strings.Fields(a.Name), " "), 70), firstNonEmptyString(a.LocationLabel, "-"))
	}
	return w.Flush()
}

// orgRead reads an org agent: this machine's directly, others through the server.
func orgRead(ctx context.Context, m pool.Membership, machine, session string, opts pool.ReadOptions) (pool.ReadResult, error) {
	if machine == m.Machine {
		return pool.Machine{Name: m.Machine}.Read(ctx, pool.LocalRead{ID: session, ReadOptions: opts})
	}
	return (pool.Client{Membership: m}).Read(ctx, machine+"/"+session, opts)
}

func printEntries(w io.Writer, entries []pool.Entry) {
	if len(entries) == 0 {
		fmt.Fprintln(w, "(no entries)")
		return
	}
	for i, e := range entries {
		if i > 0 {
			fmt.Fprintln(w)
		}
		stamp := ""
		if t, err := time.Parse(time.RFC3339Nano, e.Time); err == nil {
			stamp = " · " + t.Local().Format("Jan 2 15:04")
		}
		switch e.Type {
		case "compacted":
			fmt.Fprintf(w, "── compacted (%s)%s\nThe conversation was compacted; what came before was summarized.\n", e.Trigger, stamp)
		case "tool":
			fmt.Fprintf(w, "── tool%s\n%s %s\n", stamp, e.Name, e.Input)
		default:
			fmt.Fprintf(w, "── %s%s\n%s\n", e.Type, stamp, e.Text)
		}
	}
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

// orgWaitEvery is how often orgSendWait reads the agent.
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
	ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
	defer cancel()
	unchanged, last := 0, -1
	for {
		res, err := c.Read(ctx, id, pool.ReadOptions{All: true, After: before.Cursor})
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
			if reply, ok := pool.Reply(res.Entries, text); ok && settled {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s is %s\n", id, status)
				printEntries(cmd.OutOrStdout(), reply)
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
