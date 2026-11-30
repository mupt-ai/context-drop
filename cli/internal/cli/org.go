package cli

import (
	"bufio"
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

// joinDaemon installs the daemon service after a join. Without --share or --share-all it asks at a
// terminal, and elsewhere says how to install it later.
func joinDaemon(cmd *cobra.Command, ui setupUI, share shareFlags) error {
	out := cmd.OutOrStdout()
	if !share.set() {
		if ui == nil {
			accept := ""
			if a := share.acceptance(); a != pool.AcceptOrg {
				accept = " --accept " + a
			}
			fmt.Fprintf(out, "To keep this machine connected, run `context-drop daemon install --share DIR%s` (or --share-all).\n", accept)
			return nil
		}
		asked, err := askShare(ui)
		if err != nil {
			return err
		}
		share.dirs, share.all = asked.dirs, asked.all
		if !cmd.Flags().Changed("accept") && !cmd.Flags().Changed("read-only") {
			if share.accept, err = askAccept(ui); err != nil {
				return err
			}
		}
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

// askAccept asks who may message the shared agents.
func askAccept(ui setupUI) (string, error) {
	choices := []string{pool.AcceptOrg, pool.AcceptMine, pool.AcceptNone}
	i, err := ui.choose("Who can message them?",
		"A message becomes the agent's next prompt, which it may act on with its permissions.",
		[]string{"Anyone in the org", "Only machines added by whoever added this one", "Nobody; the org only reads them"}, 0)
	if err != nil {
		return "", err
	}
	return choices[i], nil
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

func newDeleteOrgCommand() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "delete-org ORG [--yes]",
		Short: "Delete this machine's org, for everyone in it",
		Long: "Delete the org this machine is in, naming it to confirm. Every machine's credential stops working and\n" +
			"its daemon disconnects, told which machine deleted the org; Slack and Linear are disconnected; and the\n" +
			"org's people, invites, mods and their data, and activity are deleted, so the name is free again. This\n" +
			"machine forgets the org and stops its daemon's service, as `leave` does. It can't be undone.\n\n" +
			"In an org with an owner, an owner approves it in the browser. In an org with none, a machine deletes it\n" +
			"only when it could remove every other machine itself (see `machines rm`).\n\n" +
			"It asks first; --yes skips the question, and is needed where there is no terminal to ask at.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := orgMembership()
			if err != nil {
				return err
			}
			if args[0] != m.Org {
				return fmt.Errorf("this machine is in %s, not %s; name the org to delete it: `context-drop delete-org %s`", m.Org, args[0], m.Org)
			}
			if !yes {
				if !isInteractive(cmd) {
					return fmt.Errorf("pass --yes to delete %s without being asked", m.Org)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Delete %s for everyone in it? Its machines disconnect, and its people, mods, connections, and activity are deleted. This can't be undone. [y/N] ", m.Org)
				answer, _ := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
				if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
					fmt.Fprintln(cmd.OutOrStdout(), "Nothing was deleted.")
					return nil
				}
			}
			if err := orgClient(cmd, m).DeleteOrg(cmd.Context(), m.Org); err != nil {
				return err
			}
			return forgetOrg(cmd, "Deleted org "+m.Org+".")
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "delete without asking")
	return cmd
}

// shareFlags choose which of this machine's agents the org can reach, and whose messages they take.
type shareFlags struct {
	dirs     []string
	all      bool
	accept   string
	readOnly bool // the older name for --accept none
}

func (f *shareFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringArrayVar(&f.dirs, "share", nil, "share agents working in this directory or below it (repeatable)")
	cmd.Flags().BoolVar(&f.all, "share-all", false, "share every agent on this machine")
	cmd.Flags().StringVar(&f.accept, "accept", pool.AcceptOrg, "who may message shared agents: org (anyone in the org), mine (machines added by whoever added this one), or none")
	cmd.Flags().BoolVar(&f.readOnly, "read-only", false, "the same as --accept none")
	_ = cmd.Flags().MarkHidden("read-only")
}

func (f shareFlags) set() bool { return len(f.dirs) > 0 || f.all }

// acceptance is whose messages the shared agents take.
func (f shareFlags) acceptance() string {
	if f.readOnly {
		return pool.AcceptNone
	}
	return f.accept
}

func (f shareFlags) check() error {
	if len(f.dirs) > 0 && f.all {
		return fmt.Errorf("use --share or --share-all, not both")
	}
	if !pool.ValidAccept(f.acceptance()) {
		return fmt.Errorf("--accept %q: use org, mine, or none", f.accept)
	}
	if f.readOnly && f.accept != pool.AcceptOrg && f.accept != pool.AcceptNone {
		return fmt.Errorf("--read-only is --accept none; use one of them")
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
	if a := f.acceptance(); a != pool.AcceptOrg {
		args = append(args, "--accept", a)
	}
	return args, nil
}

// acceptPhrases say whose messages each choice takes.
var acceptPhrases = map[string]string{
	pool.AcceptOrg:  "messages from anyone in the org",
	pool.AcceptMine: "messages only from its owner's machines",
	pool.AcceptNone: "no messages",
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
	return what + ", taking " + acceptPhrases[f.acceptance()]
}

func newDaemonCommand() *cobra.Command {
	var share shareFlags
	cmd := &cobra.Command{
		Use:   "daemon (--share DIR... | --share-all) [--accept org|mine|none]",
		Short: "Keep this machine connected to the org",
		Long: "Connect to the org's server, report this machine's shared agents every few seconds, and answer read and\n" +
			"send for them. Runs until interrupted, reconnecting when the connection drops. `daemon install` runs it\n" +
			"in the background instead, starting at login.\n\n" +
			"Anyone in the org can read a shared agent's transcript. Share only what the org should reach: --share DIR\n" +
			"(repeatable) shares agents working in DIR or below it, --share-all shares every agent on this machine.\n\n" +
			"A message becomes the agent's next prompt, which it may act on with its permissions, so --accept chooses\n" +
			"who may send one: org (the default) takes messages from anyone in the org, including people replying on\n" +
			"Slack or Linear and mods; mine takes them only from this machine and the machines added by whoever added\n" +
			"it; none takes none. This machine decides, so nobody else in the org can change it.",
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
			accept := share.acceptance()
			if share.all {
				log.Info("sharing every agent on this machine", "accept", accept)
			} else {
				log.Info("sharing agents working in", "dirs", dirs, "accept", accept)
			}
			local := pool.Shared{Local: pool.Machine{Name: m.Machine}, All: share.all, Dirs: dirs, Machine: m.Machine, Accept: accept}
			err = pool.Daemon{Membership: m, Local: local, Accept: accept, Log: log}.Run(ctx)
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
	cmd.AddCommand(newDaemonInstallCommand(), newDaemonUninstallCommand(), newDaemonStatusCommand())
	return cmd
}

func newDaemonInstallCommand() *cobra.Command {
	var share shareFlags
	cmd := &cobra.Command{
		Use:   "install (--share DIR... | --share-all) [--accept org|mine|none]",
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
