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

// ExitStatus is the exit status of a program this one ran in its place: `context-drop claude` ends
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

// newHereCommands are `context-drop claude`, `context-drop codex`, and the rest: each starts that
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
				"  context-drop " + kind + " " + hereExample(kind) + "\n\n" +
				"The session stays shared when the agent starts a new conversation, and when you resume it later\n" +
				"without this command, until `context-drop unshare`. Who may message it is the machine's choice,\n" +
				"as for any shared agent (`context-drop setup --accept`).\n\n" +
				"launch_command in ~/.context-drop/config.toml says how agents are started here (\"dari {agent}\"\n" +
				"runs `dari " + kind + "`). Shell aliases do not apply: this runs the program, not your shell.\n\n" +
				"On a machine that is in no org, or whose daemon is not running, the agent still starts, and a line\n" +
				"says it is not reachable. `context-drop start` opens an agent in another pane instead.",
			Hidden:             true, // six more lines in --help; the root's help names them in one
			DisableFlagParsing: true, // every argument is the harness's, --help included
			RunE: func(cmd *cobra.Command, args []string) error {
				return runHere(cmd, kind, args)
			},
		})
	}
	return out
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

func runHere(cmd *cobra.Command, kind string, args []string) error {
	env, err := newEnv()
	if err != nil {
		return err
	}
	command := ""
	if cfg, err := config.LoadCLIConfig(); err == nil {
		command = cfg.LaunchCommand
	}
	argv, err := agents.AgentArgv(env, agents.LaunchOptions{Kind: kind, Command: command, Args: args})
	if err != nil {
		return err
	}
	path, err := lookPath(argv[0])
	if err != nil {
		return fmt.Errorf("%s isn't installed here: no `%s` on your PATH", harnessNames[kind], argv[0])
	}
	argv[0] = path
	var said *saidID
	if home, machine, shared := shareHere(cmd, env, kind); shared {
		said = &saidID{out: cmd.ErrOrStderr(), machine: machine, now: !errIsTerminal(cmd)}
		stop := followHere(cmd.Context(), kind, home, said.found)
		defer func() {
			stop()
			said.finish(home)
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

// shareHere puts the agent about to start on the org's network, and says so in one line on standard
// error, where it stays out of output that is piped or saved. The agent has no session yet, so what
// is shared is this process: whatever session runs under it is added (pool.Follow), by followHere
// first and by the daemon from then on. Nothing here stops the agent from starting. It returns the
// Context Drop home and this machine's name in the org when the process is being followed.
func shareHere(cmd *cobra.Command, env *agents.Env, kind string) (home, machine string, shared bool) {
	errOut := cmd.ErrOrStderr()
	m, isJoined, err := joined()
	switch {
	case err != nil:
		// In an org, perhaps, with a membership file that cannot be read: say that, not "join one".
		fmt.Fprintf(errOut, "Not shared: %v\n", err)
		return "", "", false
	case !isJoined:
		fmt.Fprintln(errOut, "Not shared: this machine isn't in an org. Run `context-drop setup` to join one.")
		return "", "", false
	}
	if kind == agents.OpenCode {
		// Its sessions live in a background service, not under this process, so none can be told to be this one.
		fmt.Fprintf(errOut, "Not shared yet: OpenCode keeps its sessions in a background service. Once this one is up, add it with `context-drop share`.\n")
		return "", "", false
	}
	home, err = localhome.Ensure()
	if err == nil {
		// A process is known by its PID and when it started. Without the start time, a later process
		// given this PID would be taken for this command, and its sessions shared.
		proc, ok := env.Alive(cmd.Context(), selfPID())
		if !ok || proc.Start.IsZero() {
			err = errors.New("could not read when this command started, so its agent cannot be told from a later process")
		} else {
			err = pool.FollowProcess(home, pool.SharedProcess{PID: proc.PID, Started: proc.Start, Added: time.Now().UTC()})
		}
	}
	if err != nil {
		fmt.Fprintf(errOut, "Not shared: %v\n", err)
		return "", "", false
	}
	fmt.Fprintf(errOut, "Sharing with %s as %s\n", m.Org, m.Machine)
	warnDaemon(cmd, true)
	return home, m.Machine, true
}

// How often followHere looks for the agent's session: quickly while it is coming up, then at the
// daemon's own pace. Seams for tests.
var (
	hereFollowSoon  = 100 * time.Millisecond
	hereFollowLater = 2 * time.Second
	hereFollowQuick = 30 // looks at the quick pace before slowing down
)

// followHere adds the session of the agent this command started to the added ones, itself, as soon
// as there is one. The daemon would on its next scan, but a short run (`context-drop claude -p ...`)
// can be over before that, or the daemon may not be running: then nothing would have recorded the
// session, and resuming it later would not be shared. It stops once the session is added and the
// daemon is there to follow it from then on; with no daemon it keeps on, so a new conversation in
// the agent is added too. The returned function ends it.
//
// A session can only be found while its agent runs, so it looks at once and then again a moment after
// each look ends, and a look that has begun is finished even when the agent has just exited. What
// is left is a run over in less than one look, about a quarter of a second: shorter than an agent
// takes to answer anything.
func followHere(ctx context.Context, kind, home string, found func(id string)) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		wait := time.Duration(0)
		for look := 1; ; look++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			id := followHereOnce(context.WithoutCancel(ctx), kind, home)
			if id != "" {
				found(id)
				if daemonRunning() {
					return
				}
			}
			wait = hereFollowSoon
			if look >= hereFollowQuick {
				wait = hereFollowLater
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// followHereOnce runs pool.Follow over this kind's sessions, and returns the session that runs under
// this command, once it is added; "" until then.
func followHereOnce(ctx context.Context, kind, home string) string {
	env, err := newEnv()
	if err != nil {
		return ""
	}
	provider, err := agents.ProviderFor(allProviders(), kind)
	if err != nil {
		return ""
	}
	providers := []agents.Provider{provider}
	idx := agents.Discover(ctx, env, providers)
	if pool.Follow(ctx, env, providers, idx, home, time.Now()) != nil {
		return ""
	}
	table, err := env.Procs(ctx)
	if err != nil {
		return ""
	}
	added := pool.AddedIDs(home)()
	self := selfPID()
	for _, s := range idx.Sessions {
		if s.Subagent || !slices.Contains(added, s.ID) {
			continue
		}
		for pid, seen := s.PID, 0; pid > 1 && seen < 64; pid, seen = table[pid].PPID, seen+1 {
			if pid == self {
				return s.ID
			}
		}
	}
	return ""
}

// saidID says which session the agent this command started is, in one line on standard error:
// "Shared as laptop/cc-9b2e11c7". Whoever started the run needs it to read, message, or resume that
// session later; anyone else finds it with `context-drop list`. When a person is at the terminal the
// line comes at the end, under the agent's last output, since printing while an agent draws its
// interface would draw over it. When the output is captured (an agent or a script ran this), it comes
// as soon as the session is known, so a caller that put the run in the background has it while the
// agent works, and again at the end if the agent has moved on to another session since.
type saidID struct {
	out     io.Writer
	machine string
	// now says to print as soon as the session is known, rather than only at the end.
	now bool

	mu          sync.Mutex
	first, said string
}

// found is told the agent's session each time it is seen.
func (s *saidID) found(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.first == "" {
		s.first = id
	}
	if s.now && s.said == "" {
		s.say(id)
	}
}

// finish prints the session the agent ended on, if it was not the last thing said: the newest session
// of the conversation it started as, since a /clear gives it a new ID. Nothing is printed when no
// session was ever found.
func (s *saidID) finish(home string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.first == "" {
		return
	}
	if last := latestInChat(home, s.first); last != s.said {
		s.say(last)
	}
}

func (s *saidID) say(id string) {
	fmt.Fprintf(s.out, "Shared as %s/%s\n", s.machine, id)
	s.said = id
}

// latestInChat follows a conversation from id to the newest session the daemon added for it: the one
// its agent moved on to after each /clear, and not its forks.
func latestInChat(home, id string) string {
	list, err := pool.LoadAdded(home)
	if err != nil {
		return id
	}
	for seen := map[string]bool{id: true}; ; {
		i := slices.IndexFunc(list, func(a pool.AddedAgent) bool { return a.From == id && !a.Fork && !seen[a.ID] })
		if i < 0 {
			return id
		}
		id = list[i].ID
		seen[id] = true
	}
}

// errIsTerminal reports whether standard error is a terminal, so a person is reading it. A seam for
// tests.
var errIsTerminal = func(cmd *cobra.Command) bool {
	f, ok := cmd.ErrOrStderr().(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

// daemonRunning reports whether this machine's daemon service is up, to take over following.
func daemonRunning() bool {
	st, ok, err := readService()
	return err == nil && ok && st.Running
}

// WithAliasHint adds, to the error of a command line whose first word is no command, what probably
// happened when a later word is a harness: with `alias cdrop='cdrop '`, a shell expands an alias for
// `claude` right after it, and an alias that does not begin with `claude` (a wrapper, a variable)
// leaves `context-drop dari claude`. Any other error is returned as it is.
func WithAliasHint(root *cobra.Command, args []string, err error) error {
	if err == nil || len(args) < 2 || strings.HasPrefix(args[0], "-") {
		return err
	}
	for _, c := range root.Commands() {
		if c.Name() == args[0] || c.HasAlias(args[0]) {
			return err
		}
	}
	for _, word := range args[1:] {
		if slices.Contains(agents.Kinds, word) {
			return fmt.Errorf("%w\nIf `%s` is an alias in your shell, it was expanded here to `%s`. `context-drop %s` takes only %s's own arguments; "+
				"to start it through another program, set launch_command in ~/.context-drop/config.toml (\"%s {agent}\").",
				err, word, strings.Join(args, " "), word, harnessNames[word], args[0])
		}
	}
	return err
}
