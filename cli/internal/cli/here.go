package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/config"
	"contextdrop.dev/context-drop/internal/localhome"
	"contextdrop.dev/context-drop/internal/pool"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// ExitStatus is the exit status of a program this one ran in its place: `cdrop claude` ends
// with Claude Code's. It is an error so it travels up from the command, and main exits with it
// without printing anything.
type ExitStatus int

func (e ExitStatus) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// runForeground runs argv in this terminal, as if it had been typed, and returns its exit status. A
// seam for tests.
var runForeground = func(ctx context.Context, argv []string) (int, error) {
	child := exec.Command(argv[0], argv[1:]...)
	// The terminal itself, not copies of it: the agent draws its interface on it.
	child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
	// Keys such as ctrl-c reach the agent from the terminal, since it shares this process group; they
	// must not end this process under it. A signal sent to this process alone is passed on.
	signals := make(chan os.Signal, 8)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	if err := child.Start(); err != nil {
		return 0, err
	}
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()
	for {
		select {
		case sig := <-signals:
			if sig == syscall.SIGTERM || sig == syscall.SIGHUP {
				_ = child.Process.Signal(sig)
			}
		case err := <-done:
			var exit *exec.ExitError
			switch {
			case err == nil:
				return 0, nil
			case errors.As(err, &exit):
				if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
					return 128 + int(status.Signal()), nil
				}
				return exit.ExitCode(), nil
			}
			return 0, err
		}
	}
}

// newHereCommands are `cdrop claude`, `cdrop codex`, and the rest: each starts that
// harness in this terminal, already on the org's network. They are built-in commands, so an org's
// mod cannot take one of their names.
func newHereCommands() []*cobra.Command {
	var out []*cobra.Command
	for _, kind := range agents.Kinds {
		name := harnessNames[kind]
		out = append(out, &cobra.Command{
			Use:   kind + " [ARGS...]",
			Short: "Start " + name + " in this terminal, on the org's network",
			Long: "Start " + name + " right here, as typing `" + kind + "` would, with the session on the org's network\n" +
				"from the start. Everything after `" + kind + "` goes to " + name + " untouched, flags included:\n\n" +
				"  cdrop " + kind + " " + hereExample(kind) + "\n\n" +
				"The session stays shared when the agent starts a new conversation, and when you resume it later\n" +
				"without this command, until `cdrop unshare`. Who may message it is the machine's choice,\n" +
				"as for any shared agent (`cdrop setup --accept`).\n\n" +
				"`cdrop PROGRAM " + kind + " ...` starts it through another program on your PATH: `cdrop wrapper " + kind + "`\n" +
				"runs `wrapper " + kind + "`, shared the same way. To have `cdrop " + kind + "` itself do that, set\n" +
				kind + " = \"wrapper " + kind + "\" (or \"" + kind + " --some-flag\") under [launch_commands] in ~/.context-drop/config.toml, or\n" +
				"launch_command for every agent (\"wrapper {agent}\"). Shell aliases and functions do not apply: this\n" +
				"runs the program, not your shell.\n\n" +
				"On a machine that is in no org, or whose daemon is not running, the agent still starts, and a line\n" +
				"says it is not reachable. `cdrop start` opens an agent in another pane instead.",
			Hidden:             true, // five more lines in --help; the root's help names them in one
			DisableFlagParsing: true, // every argument is the harness's, --help included
			RunE: func(cmd *cobra.Command, args []string) error {
				return runHere(cmd, kind, "", args)
			},
		})
	}
	out = append(out, &cobra.Command{
		// What `cdrop PROGRAM AGENT ...` runs (LaunchThroughArgs): the agent, started through PROGRAM.
		Use:                launchThrough + " PROGRAM AGENT [ARGS...]",
		Hidden:             true,
		DisableFlagParsing: true,
		Args:               cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !slices.Contains(agents.Kinds, args[1]) {
				return fmt.Errorf("unsupported agent %q (want %s)", args[1], strings.Join(agents.Kinds, ", "))
			}
			return runHere(cmd, args[1], args[0], args[2:])
		},
	})
	return out
}

// launchThrough is the hidden command behind `cdrop PROGRAM AGENT ...`. No mod can be named with a
// leading underscore, so it takes no name from them.
const launchThrough = "_through"

// LaunchThroughArgs rewrites `cdrop PROGRAM AGENT ...` into the hidden command that starts AGENT
// through PROGRAM (`cdrop dari claude` runs `dari claude`, on the org's network like `cdrop claude`).
// It applies when PROGRAM is not a command of this CLI, is a program on PATH, and the word after it is
// an agent's name; anything else is returned as it is. A program on PATH comes before a mod of the
// same name, which `cdrop call NAME` still reaches.
func LaunchThroughArgs(root *cobra.Command, args []string) []string {
	if len(args) < 2 || strings.HasPrefix(args[0], "-") || args[0] == "help" || !slices.Contains(agents.Kinds, args[1]) {
		return args
	}
	for _, c := range root.Commands() {
		if c.Name() == args[0] || c.HasAlias(args[0]) {
			return args
		}
	}
	if _, err := lookPath(args[0]); err != nil {
		return args
	}
	return append([]string{launchThrough}, args...)
}

// CommandArgs is the command line as the root command takes it: a program to start an agent through
// (LaunchThroughArgs), or a mod called by its name (ModCallArgs), made into the command that runs it.
func CommandArgs(root *cobra.Command, args []string) []string {
	if through := LaunchThroughArgs(root, args); len(through) != len(args) {
		return through
	}
	return ModCallArgs(root, args)
}

func hereExample(kind string) string {
	switch kind {
	case agents.Claude:
		return "--continue --fork-session"
	case agents.Codex:
		return "resume --last"
	case agents.Antigravity:
		return "--continue"
	}
	return "'Fix the failing tests'"
}

// runHere starts an agent of kind in this terminal. through, when set, is the program it was asked to
// start it through (`cdrop dari claude`): then `through kind args...` is run as it was typed, and
// the launch command in the config is left out, so it is not applied twice.
func runHere(cmd *cobra.Command, kind, through string, args []string) error {
	env, err := newEnv()
	if err != nil {
		return err
	}
	var argv []string
	if through != "" {
		argv = append([]string{through, kind}, args...)
	} else {
		// A config that cannot be read stops here, rather than start the agent some other way than it says.
		cfg, err := config.LoadCLIConfig()
		if err != nil {
			return err
		}
		command := cfg.LaunchCommandFor(kind)
		if argv, err = agents.AgentArgv(env, agents.LaunchOptions{Kind: kind, Command: command, Args: args}); err != nil {
			return err
		}
	}
	path, err := lookPath(argv[0])
	if err != nil {
		return fmt.Errorf("%s isn't installed here: no `%s` on your PATH", harnessNames[kind], argv[0])
	}
	argv[0] = path
	if home, machine, self, shared := shareHere(cmd, env, kind); shared {
		said := &saidID{out: cmd.ErrOrStderr(), machine: machine, now: !errIsTerminal(cmd)}
		l := newLaunch(cmd.Context(), kind, home)
		l.self = self
		stop := followHere(cmd.Context(), l, said.found)
		defer func() {
			stop()
			// A server-held agent's last session may appear as its interface exits. One more look, now
			// that the interface is known to be gone, can claim it (see claim).
			if agents.ServerHeld(kind) && l.exit() {
				// It scans for itself: the daemon's last scan may be from before the session appeared.
				if id := followHereLook(context.WithoutCancel(cmd.Context()), l, false); id != "" {
					said.found(id)
				}
			}
			offID, off := l.offSession()
			said.finish(l.whyNot(), off, offID)
		}()
	}
	status, err := runForeground(cmd.Context(), argv)
	if err != nil {
		return fmt.Errorf("could not start %s: %w", harnessNames[kind], err)
	}
	if status != 0 {
		return ExitStatus(status)
	}
	return nil
}

// shareHere gets ready to put the agent about to start on the org's network, and says so in one line
// on standard error, where it stays out of output that is piped or saved. The agent has no session
// yet, so what is noted is this process: a session that runs under it is added (pool.Follow), by
// followHere first and by the daemon from then on. A harness that keeps its sessions in a server has
// none under this process; followHere finds those another way (launch.claim). Nothing here stops the
// agent from starting. It returns the Context Drop home and this machine's name in the org when the
// agent's session is to be shared.
func shareHere(cmd *cobra.Command, env *agents.Env, kind string) (home, machine string, self pool.SharedProcess, shared bool) {
	errOut := cmd.ErrOrStderr()
	m, isJoined, err := joined()
	switch {
	case err != nil:
		// In an org, perhaps, with a membership file that cannot be read: say that, not "join one".
		fmt.Fprintf(errOut, "Not shared: %v\n", err)
		return "", "", self, false
	case !isJoined:
		fmt.Fprintln(errOut, "Not shared: this machine isn't in an org. Run `cdrop setup` to join one.")
		return "", "", self, false
	}
	home, err = localhome.Ensure()
	if err == nil {
		// A process is known by its PID and when it started. Without the start time, a later process
		// given this PID would be taken for this command, and its sessions shared.
		proc, ok := env.Alive(cmd.Context(), selfPID())
		if !ok || proc.Start.IsZero() {
			err = errors.New("could not read when this command started, so its agent cannot be told from a later process")
		} else {
			self = pool.SharedProcess{PID: proc.PID, Started: proc.Start, Added: time.Now().UTC(), Agent: kind}
			err = pool.FollowProcess(home, self)
		}
	}
	if err != nil {
		fmt.Fprintf(errOut, "Not shared: %v\n", err)
		return "", "", self, false
	}
	// What is about to happen, not what has: the line that says it is shared names the session, once
	// there is one (saidID), and if there never is, the last line says so.
	fmt.Fprintf(errOut, "This session will be shared with %s as %s.\n", m.Org, m.Machine)
	warnDaemon(cmd, true)
	return home, m.Machine, self, true
}

// How often followHere looks for the agent's session: quickly while it is coming up, then at the
// daemon's own pace. Seams for tests.
var (
	hereFollowSoon  = 100 * time.Millisecond
	hereFollowLater = 2 * time.Second
	hereFollowQuick = 30 // looks at the quick pace before slowing down
	// hereQuietEvery is how often a command that left the following to the daemon reads what the
	// daemon recorded; hereDaemonEvery, how often it checks that the daemon is still running.
	hereQuietEvery  = 2 * time.Second
	hereDaemonEvery = 30 * time.Second
)

// hereDaemonFollows reports whether this machine's daemon is running, and so scans its agents and
// follows their sessions (pool.Follow) without this command. A seam for tests.
var hereDaemonFollows = func() bool {
	st, ok, err := readService()
	return err == nil && ok && st.Running
}

// followHere adds the session of the agent this command started to the added ones, itself, as soon
// as there is one. The daemon would on its next scan, but a short run (`cdrop claude -p ...`)
// can be over before that, or the daemon may not be running: then nothing would have recorded the
// session, and resuming it later would not be shared. It tells found the session under this command
// each time it is seen, so the one the agent ends on is known after a /clear. The returned function
// ends it.
//
// Once the session is added and the daemon is running, it stops looking for itself: a look scans every
// agent on the machine, and the daemon already does that every couple of seconds, following the agent's
// process to its next conversation. From then on it only reads what the daemon recorded, which costs
// next to nothing, and checks now and then that the daemon is still there; if it is not, it looks for
// itself again. A harness that keeps its sessions in a server (Codex, OpenCode) is always looked for
// here, since only this command can claim the sessions its agent starts there.
//
// A session can only be found while its agent runs, so it looks at once and then again a moment after
// each look ends, and a look that has begun is finished even when the agent has just exited. What
// is left is a run over in less than one look, about a quarter of a second: shorter than an agent
// takes to answer anything.
func followHere(ctx context.Context, l *launch, found func(id string)) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		wait := time.Duration(0)
		quiet := false
		var checked time.Time // when the daemon was last seen running, while quiet
		for look := 1; ; look++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			if quiet && time.Since(checked) >= hereDaemonEvery {
				if quiet = hereDaemonFollows(); quiet {
					checked = time.Now()
				}
			}
			if quiet {
				if id := l.quietLook(); id != "" {
					found(id)
				}
				wait = hereQuietEvery
				continue
			}
			id := followHereOnce(context.WithoutCancel(ctx), l)
			if id != "" {
				found(id)
			}
			// Quickly until the session is known, then at the daemon's pace for as long as the agent
			// runs and the daemon does not follow it, to see the session it holds after a /clear.
			wait = hereFollowSoon
			if look >= hereFollowQuick || id != "" {
				wait = hereFollowLater
			}
			if id != "" && l.canQuiet() && hereDaemonFollows() {
				quiet, checked, wait = true, time.Now(), hereQuietEvery
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// followHereOnce runs pool.Follow over every harness's sessions (so an agent of another harness
// between this command and a session still ends the walk up from that session), and returns the
// session of the agent this command started, once it is added; "" until then. That is the session running under this command,
// or, for a harness that keeps its sessions in a server, the one this launch claims.
func followHereOnce(ctx context.Context, l *launch) string {
	return followHereLook(ctx, l, true)
}

// hereScanMaxAge is how old the daemon's last scan may be for a look to use it instead of scanning:
// a little over two of its scans. A seam for tests.
var hereScanMaxAge = 6 * time.Second

// followHereLook is followHereOnce. With fromScan, a server-held agent's look takes its sessions from
// the daemon's last scan (pool.LoadScan), when that is recent, instead of scanning the machine: the
// command makes such a look for as long as its agent runs, and the daemon has just scanned the same
// sessions. The daemon has then also followed the added ones (pool.Follow), so the look leaves that to
// it. Without a recent scan, or without fromScan, it scans for itself as before.
func followHereLook(ctx context.Context, l *launch, fromScan bool) string {
	env, err := newEnv()
	if err != nil {
		return ""
	}
	providers := allProviders()
	provider, err := agents.ProviderFor(providers, l.kind)
	if err != nil {
		return ""
	}
	if agents.ServerHeld(l.kind) {
		// A server-held agent's sessions do not run under this command, so no other harness's sessions
		// stand between them and it: its own kind is all a look needs. That keeps a look, which such a
		// command makes for as long as its agent runs, from scanning every other harness each time.
		providers = []agents.Provider{provider}
	}
	var idx agents.Index
	scanned := false
	if fromScan && agents.ServerHeld(l.kind) {
		idx, scanned = pool.LoadScan(l.home, l.kind, hereScanMaxAge, time.Now())
	}
	if !scanned {
		idx = agents.Discover(ctx, env, providers)
	}
	// own is this kind's sessions: the only ones this command names, claims, or answers for.
	own := agents.Index{}
	for _, s := range idx.Sessions {
		if s.Agent == l.kind {
			own.Sessions = append(own.Sessions, s)
		}
	}
	table, err := env.Procs(ctx)
	if err != nil {
		return ""
	}
	self := selfPID()
	// Once a person has taken this agent's session off the network, this command shares nothing more:
	// not its next conversation, nor a session it would claim. The session may be one this command has
	// not seen yet (the daemon added it, and it was taken off before this look), so the sessions under
	// this command now count too.
	var under []string
	for _, s := range own.Sessions {
		if !s.Subagent && runsUnder(table, s.PID, self) {
			under = append(under, s.ID)
		}
	}
	if l.takenOff(under...) {
		return ""
	}
	// This command's entry, written again: a daemon from v0.19.0 removes one written while it scans,
	// taking it for a process that has ended. Writing it back before this look's Follow keeps the
	// agent's session shared whichever daemon runs.
	if l.self.PID != 0 {
		if err := pool.FollowProcess(l.home, l.self); err != nil {
			var stopped *pool.StoppedError
			if errors.As(err, &stopped) {
				// `unshare` took off a session of this agent and stopped following this command.
				l.mu.Lock()
				l.off = true
				if l.offID == "" {
					l.offID = stopped.Session
				}
				l.mu.Unlock()
			}
			return ""
		}
	}
	if !scanned && pool.Follow(ctx, env, providers, idx, l.home, time.Now()) != nil {
		return ""
	}
	added := pool.AddedIDs(l.home)()
	for _, s := range own.Sessions {
		if s.Subagent || !slices.Contains(added, s.ID) || !runsUnder(table, s.PID, self) {
			continue
		}
		// A session whose ID is about to change is not named: a caller that read it would be left with
		// a session that is no longer live. It is named once its ID is stable.
		if agents.Unsettled(s) {
			l.mu.Lock()
			l.unsettled = true
			l.mu.Unlock()
			continue
		}
		l.saw(s.ID)
		l.mu.Lock()
		l.agentPID = s.PID
		l.mu.Unlock()
		return s.ID
	}
	if !agents.ServerHeld(l.kind) {
		return ""
	}
	return l.claim(ctx, env, own, table)
}

// runsUnder reports whether process pid is ancestor, or a descendant of it.
func runsUnder(table map[int]agents.Process, pid, ancestor int) bool {
	for seen := 0; pid > 1 && seen < 64; pid, seen = table[pid].PPID, seen+1 {
		if pid == ancestor {
			return true
		}
	}
	return false
}

// launch is what this command knows of the agent it started, to tell that agent's sessions from
// everyone else's when they do not run under this command: Codex's interface hands its sessions to
// Codex's app-server, and OpenCode's to its service.
type launch struct {
	kind, home, dir string
	// self is this command's entry in shared.json, which the agent it starts is shared through.
	self pool.SharedProcess
	at   time.Time
	// before are the sessions that are not this agent's to claim: those of its kind that were there
	// already, and any that appeared while it could not be told whose they were.
	before map[string]bool

	mu sync.Mutex
	// mine are the sessions claimed for this agent, oldest first: its first, and each one it started
	// after that (a new conversation).
	mine []string
	// why is the reason a new session that appeared here was not claimed, in words for the last line.
	why string
	// seen are the sessions found under this command, as the agent moved from one to the next.
	seen []string
	// cur is the session the agent is on: the last one found or claimed.
	cur string
	// off is set once the session the agent was on was taken off the network while this command ran;
	// it stays set. offID is that session, when it is known.
	off   bool
	offID string
	// ownSeen is set once this command's own interface was seen in the folder; exited, once the agent
	// has exited. With both, its absence from the folder is that it is gone, not a look that missed it.
	ownSeen, exited bool
	// unsettled is set when the agent's session was found but its ID was not yet the one it keeps
	// (agents.Unsettled): the agent had not saved its session.
	unsettled bool
	// agentPID is the process of the agent's session, once one was found under this command: the
	// process the daemon follows, and records the session of, after a /clear.
	agentPID int
}

// canQuiet reports whether the daemon can follow this agent from here on (see followHere): its session
// was found under this command, and nobody took it off the network.
func (l *launch) canQuiet() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return !agents.ServerHeld(l.kind) && l.agentPID > 0 && !l.off
}

// quietLook is a look that leaves the scanning to the daemon: it reads the session the daemon
// recorded for this agent, and returns it once it is a newer one than the agent was on, added and not
// taken off; "" otherwise. The daemon records it on the agent's own process, or, when that process
// cannot be said to hold one session (an app's, or one running two), on this command's entry, as the
// launcher it ran under; either may lag behind the other. Of the two, the one added last is the
// agent's, and nothing added before the session it was on is gone back to. A session taken off the
// network is noticed as a full look notices it.
func (l *launch) quietLook() string {
	if l.takenOff() {
		return ""
	}
	procs, err := pool.LoadProcesses(l.home)
	if err != nil {
		return ""
	}
	added, err := pool.LoadAdded(l.home)
	if err != nil {
		return ""
	}
	when := map[string]time.Time{}
	for _, a := range added {
		when[a.ID] = a.Added
	}
	l.mu.Lock()
	pid, self, cur := l.agentPID, l.self, l.cur
	l.mu.Unlock()
	newest := ""
	for _, p := range procs {
		own := !p.Launcher && p.PID == pid
		launcher := p.Launcher && p.PID == self.PID && (p.Started.IsZero() || self.Started.IsZero() || p.Started.Equal(self.Started))
		if !own && !launcher {
			continue
		}
		if at, ok := when[p.Session]; ok && (newest == "" || at.After(when[newest])) {
			newest = p.Session
		}
	}
	if newest == "" || newest == cur {
		return ""
	}
	if at, ok := when[cur]; ok && !at.Before(when[newest]) {
		return ""
	}
	if l.takenOff(newest) {
		return ""
	}
	l.saw(newest)
	return newest
}

// exit records that the agent has exited, and says whether a look may still claim a session for it:
// its own interface was seen while it ran.
func (l *launch) exit() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.exited = true
	return l.ownSeen && !l.off
}

// saw notes a session found under this command.
func (l *launch) saw(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !slices.Contains(l.seen, id) {
		l.seen = append(l.seen, id)
	}
	l.cur = id
}

// takenOff reports whether a person took the session this agent is on off the network while it ran
// (`unshare`): the last one this command found or claimed, or one of now, the sessions under it at
// this look. A session the agent has left (before a /clear or /new) is a session of its own: taking
// that one off says nothing about this one. Only what was taken off after the launch counts, so resuming a session taken off last week with
// this command is not that. A file that cannot be read is taken for it too, so nothing is shared
// against a choice that could not be read. Once true it stays true.
func (l *launch) takenOff(now ...string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.off {
		return true
	}
	ids := slices.Clone(now)
	if l.cur != "" {
		ids = append(ids, l.cur)
	}
	if len(ids) == 0 {
		return false
	}
	removed, err := pool.LoadRemoved(l.home)
	if err != nil {
		l.off = true
		return true
	}
	for _, r := range removed {
		if slices.Contains(ids, r.ID) && !r.Removed.Before(l.at) {
			l.off, l.offID = true, r.ID
		}
	}
	return l.off
}

// offSession says whether a session of this agent was taken off while it ran, and which, if known.
func (l *launch) offSession() (id string, off bool) {
	off = l.takenOff()
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.offID, off
}

func newLaunch(ctx context.Context, kind, home string) *launch {
	l := &launch{kind: kind, home: home, at: time.Now(), before: map[string]bool{}}
	if dir, err := os.Getwd(); err == nil {
		l.dir = agents.CanonicalDir(dir)
	}
	if !agents.ServerHeld(kind) {
		return l
	}
	if env, err := newEnv(); err == nil {
		if provider, err := agents.ProviderFor(allProviders(), kind); err == nil {
			for _, s := range agents.Discover(ctx, env, []agents.Provider{provider}).Sessions {
				l.before[s.ID] = true
			}
		}
	}
	return l
}

// claimSlack allows for clocks and timestamps that are a little apart.
const claimSlack = 5 * time.Second

// claim shares the session a server-held agent started, and returns the newest one claimed. Nothing
// ties such a session to this command's process, so it is known the way `cdrop start` knows
// the agent it opened: it is new since the launch and works in this directory. That is only safe to
// act on when this command's agent is the one interface of its kind open here. With another beside
// it, a new session could be that one's, and sharing it would put someone's work on the network that
// nobody asked to share: then nothing is claimed, and the command says so when it ends.
func (l *launch) claim(ctx context.Context, env *agents.Env, idx agents.Index, table map[int]agents.Process) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	// Sessions already found under this command (by their process, while this command's client was the
	// only one they could belong to) are this agent's too, and not new. Without them, a /new beside
	// the first conversation looks like two new sessions.
	last := l.cur
	fresh := freshSessions(idx.Sessions, l.before, append(slices.Clone(l.mine), l.seen...), l.dir, l.at)
	if len(fresh) == 0 && l.ownSeen {
		return last
	}
	name := harnessNames[l.kind]
	clients, err := agents.ClientsIn(ctx, env, l.kind, l.dir)
	own := 0
	for _, c := range clients {
		if runsUnder(table, c.PID, selfPID()) {
			own++
		}
	}
	if own > 0 {
		l.ownSeen = true
	}
	if len(fresh) == 0 {
		return last
	}
	unseen := "this command could not find its own " + name + " in this folder, so it could not tell which session is its. Add it with `cdrop share`."
	switch {
	case err != nil:
		// The folders could not be read: the next look may read them, so the session is left to claim.
		l.why = unseen
		return last
	case len(clients) > own:
		// Another interface is in the folder, whether or not this command's own is seen yet.
		l.pass(fresh, "another "+name+" is open in this folder, so this one's session could not be told from that one's. Add it with `cdrop share`.")
		return last
	case own == 0 && !(l.ownSeen && l.exited):
		// None is here: this command's own has not settled in the folder yet, or a look missed it. The
		// next look may see it. Once it was seen and the agent has exited, its absence is that it is
		// gone, with no other interface open here: a session that appears now is its last.
		l.why = unseen
		return last
	case len(fresh) > 1 || own > 1:
		l.pass(fresh, "more than one new "+name+" session appeared in this folder at once, so this one's could not be told from the others. Add it with `cdrop share`.")
		return last
	}
	id := fresh[0].ID
	live := func(id string) bool {
		return slices.ContainsFunc(idx.Sessions, func(s agents.Session) bool { return s.ID == id })
	}
	// It is added beside the one before, as a session of its own.
	add := pool.AddedAgent{ID: id, Added: time.Now().UTC()}
	// KeepRemoved, beside the session the agent was on: an `unshare` of that one which lands between
	// the look at what was taken off and this save is not undone by it.
	change := pool.SharedChange{Add: []pool.AddedAgent{add}, KeepRemoved: true, RemovedSince: l.at}
	if last != "" {
		change.Beside = []string{last}
	}
	if pool.SaveShared(l.home, live, time.Now(), change) != nil {
		return last
	}
	if !slices.Contains(pool.AddedIDs(l.home)(), id) {
		// Not added: a person took it, or the session the agent was on, off the network. (claim holds l.mu.)
		l.off = true
		if l.offID == "" {
			l.offID = last
		}
		return last
	}
	l.mine = append(l.mine, id)
	l.cur = id
	return id
}

// pass gives up on sessions that could be someone else's, for good. Were they left to claim, a later
// look, after the other interface had closed, would find one new session beside one interface and
// share it, though the interface that left may have made it.
func (l *launch) pass(fresh []agents.Session, why string) {
	for _, s := range fresh {
		l.before[s.ID] = true
	}
	l.why = why
}

// freshSessions are the top-level sessions that could be this launch's: in its directory, not there
// before it, not claimed yet, and not begun before it.
func freshSessions(sessions []agents.Session, before map[string]bool, mine []string, dir string, at time.Time) []agents.Session {
	var fresh []agents.Session
	for _, s := range sessions {
		if s.Subagent || before[s.ID] || slices.Contains(mine, s.ID) || agents.CanonicalDir(s.Cwd) != dir {
			continue
		}
		if !s.StartedAt.IsZero() && s.StartedAt.Before(at.Add(-claimSlack)) {
			continue
		}
		fresh = append(fresh, s)
	}
	return fresh
}

// whyNot says why this launch shared no session, for the line that ends the run: "" when one was
// shared, and when the agent was gone too soon to have had one (it printed its help, say).
func (l *launch) whyNot() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case len(l.mine) > 0:
		return ""
	case l.why != "":
		return l.why
	case l.unsettled:
		return harnessNames[l.kind] + " exited before it saved its session, so there was nothing to share."
	case time.Since(l.at) >= notSharedAfter:
		return "no session of this agent was found while it ran."
	}
	return ""
}

// notSharedAfter is how long an agent must have run for "no session was found" to be worth saying.
var notSharedAfter = 2 * time.Second

// saidID says which session the agent this command started is, in one line on standard error:
// "Shared as laptop/cc-9b2e11c7". Whoever started the run needs it to read, message, or resume that
// session later; anyone else finds it with `cdrop list`. When a person is at the terminal the
// line comes at the end, under the agent's last output, since printing while an agent draws its
// interface would draw over it. When the output is captured (an agent or a script ran this), it comes
// as soon as the session is known, so a caller that put the run in the background has it while the
// agent works, and again at the end if the agent has moved on to another session since.
type saidID struct {
	out     io.Writer
	machine string
	// now says to print as soon as the session is known, rather than only at the end.
	now bool

	mu sync.Mutex
	// last is the session last seen under this command; said, the one last printed.
	last, said string
}

// found is told the session under this command each time it is seen: a /clear changes it.
func (s *saidID) found(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last = id
	if s.now && s.said == "" {
		s.say(id)
	}
}

// finish prints the session the agent ended on, if it was not the last thing said. When no session
// was ever found it says so, with why, unless there is nothing to say (whyNot). When a person took the
// agent's session off the network while it ran (takenOff), it says that instead: the session is not
// shared, whatever was printed while it was.
func (s *saidID) finish(whyNot string, takenOff bool, offID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if offID == "" {
		offID = s.last
	}
	switch {
	case takenOff && offID != "":
		fmt.Fprintf(s.out, "Not shared: %s/%s was taken off the network while it ran.\n", s.machine, offID)
	case takenOff:
		fmt.Fprintln(s.out, "Not shared: this agent's session was taken off the network while it ran.")
	case s.last != "" && s.last != s.said:
		s.say(s.last)
	case s.last == "" && whyNot != "":
		fmt.Fprintf(s.out, "Not shared: %s\n", whyNot)
	}
}

func (s *saidID) say(id string) {
	fmt.Fprintf(s.out, "Shared as %s/%s\n", s.machine, id)
	s.said = id
}

// errIsTerminal reports whether standard error is a terminal, so a person is reading it. A seam for
// tests.
var errIsTerminal = func(cmd *cobra.Command) bool {
	f, ok := cmd.ErrOrStderr().(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

// WithAliasHint adds, to the error of a command line whose first word is no command, what probably
// happened when a later word is a harness: someone meant to start that agent through another program,
// typed out or by a shell alias (with `alias cdrop='cdrop '`, a shell expands an alias for `claude`
// right after it). `cdrop PROGRAM AGENT` does that when PROGRAM is on PATH (LaunchThroughArgs); this
// is for the command lines it does not take. Any other error is returned as it is.
func WithAliasHint(root *cobra.Command, args []string, err error) error {
	if err == nil || len(args) < 2 || strings.HasPrefix(args[0], "-") || !strings.Contains(err.Error(), "unknown command") {
		return err
	}
	for _, c := range root.Commands() {
		if c.Name() == args[0] || c.HasAlias(args[0]) {
			return err
		}
	}
	for i, word := range args[1:] {
		if !slices.Contains(agents.Kinds, word) {
			continue
		}
		typed := strings.Join(args[:i+2], " ")
		setting := fmt.Sprintf("add %s = %q under [launch_commands] in ~/.context-drop/config.toml, and run `cdrop %s`", word, typed, word)
		if i > 0 {
			return fmt.Errorf("%w\n`cdrop PROGRAM %s` starts %s through another program only when `%s` comes right after the program's name, as in `cdrop wrapper %s`. "+
				"For `%s`, %s. If `%s` is an alias in your shell, it was expanded here.",
				err, word, harnessNames[word], word, word, typed, setting, word)
		}
		if _, lerr := lookPath(args[0]); lerr == nil {
			return err // it was started through that program: the error is the run's own
		}
		return fmt.Errorf("%w\n`cdrop %s` starts %s through a program named `%s`, and there is none on your PATH. "+
			"If `%s` is an alias in your shell, it was expanded here to `%s`: to start it that way, %s.",
			err, typed, harnessNames[word], args[0], word, strings.Join(args, " "), setting)
	}
	return err
}
