package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/config"
	"contextdrop.dev/context-drop/internal/localhome"
	"contextdrop.dev/context-drop/internal/pool"
	"github.com/spf13/cobra"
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
	shareHere(cmd, env, kind)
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
// is shared is this process: the daemon adds whatever session runs under it (pool.Follow). Nothing
// here stops the agent from starting.
func shareHere(cmd *cobra.Command, env *agents.Env, kind string) {
	errOut := cmd.ErrOrStderr()
	m, isJoined, err := joined()
	if err != nil || !isJoined {
		fmt.Fprintln(errOut, "Not shared: this machine isn't in an org. Run `context-drop setup` to join one.")
		return
	}
	if kind == agents.OpenCode {
		// Its sessions live in a background service, not under this process, so none can be told to be this one.
		fmt.Fprintf(errOut, "Not shared yet: OpenCode keeps its sessions in a background service. Once this one is up, add it with `context-drop share`.\n")
		return
	}
	root, err := localhome.Ensure()
	if err == nil {
		self := pool.SharedProcess{PID: selfPID(), Added: time.Now().UTC()}
		if proc, ok := env.Alive(cmd.Context(), self.PID); ok {
			self.Started = proc.Start
		}
		err = pool.FollowProcess(root, self)
	}
	if err != nil {
		fmt.Fprintf(errOut, "Not shared: %v\n", err)
		return
	}
	fmt.Fprintf(errOut, "Sharing with %s as %s\n", m.Org, m.Machine)
	warnDaemon(cmd, true)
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
