package agents

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"time"
)

// LaunchOptions describe a new agent to start in a multiplexer.
type LaunchOptions struct {
	Worktree *WorktreeSpec
	// AllowRepo checks the source checkout before any fetch or creation.
	AllowRepo func(string) error
	Kind      string
	Dir       string
	// Name is the name the agent was given, if any. It titles the tab, window, or block (see Title). It is
	// not passed to the agent: Context Drop starts versions of each that may not take a name.
	Name string
	// Mux is tmux, herdr, or rex; empty picks one with DefaultMux.
	Mux string
	// At names where in the multiplexer to open the agent's pane.
	At Placement
	// Command is the command line that starts the agent instead of its bare
	// executable, e.g. "dari claude". "{agent}" is replaced with Kind, so one
	// template ("dari {agent}") serves every agent. Args follow it.
	Command string
	// Launcher is a launcher the agent starts through (Launchers), instead of Command: its program, the
	// agent's kind, then LauncherArgs, each one word as written. `dari pi --local` is Launcher "dari" and
	// LauncherArgs ["--local"].
	Launcher     string
	LauncherArgs []string
	Args         []string
	// Prompt is passed on the command line for agents that only create a
	// session once they receive one (PromptAtLaunch). Other agents get it with Send.
	Prompt string
	// ReplyTo identifies the remote agent to answer when Prompt goes on the command line.
	ReplyTo string
	// ByHand opens an app for a person to send the prompt, even when the app
	// could be made to run it by itself (see AppSendsPrompt).
	ByHand bool
	// Trust accepts a folder-trust prompt if the agent shows one.
	Trust bool
	// OnScreen is called when the agent stops at a first-run screen
	// (ScreenTrust or ScreenSetup) that Launch will not get past by itself.
	OnScreen func(screen string, at Location)
	// StartedBy is the agent the start is for, when an agent asked for it. Its pane is then the agent's
	// to end: it may stop itself, and one whose starter here has ended is stopped once idle (Reaper).
	StartedBy Starter
	// Timeout bounds the wait for the new session to appear. Zero skips the wait.
	Timeout  time.Duration
	Interval time.Duration
}

// Launch statuses.
const (
	// LaunchRegistered: the agent appears in `cdrop list` and accepts messages.
	LaunchRegistered = "registered"
	// LaunchWaitingForTrust: the agent is waiting for its folder to be trusted.
	LaunchWaitingForTrust = "waiting_for_trust"
	// LaunchWaitingForSetup: the agent is at a login or other first-run screen.
	LaunchWaitingForSetup = "waiting_for_setup"
	// LaunchNotRegistered: the agent did not appear before the timeout.
	LaunchNotRegistered = "not_registered"
	// LaunchStarted: Launch did not wait.
	LaunchStarted = "started"
)

var screenStatus = map[string]string{ScreenTrust: LaunchWaitingForTrust, ScreenSetup: LaunchWaitingForSetup}

// LaunchResult reports where the agent started and, once it registered, its session.
type LaunchResult struct {
	WorktreeResult
	Mux        string   `json:"mux"`
	Pane       string   `json:"pane"`
	Location   Location `json:"location"`
	Command    string   `json:"command"`
	Status     string   `json:"status"`
	Registered bool     `json:"registered"`
	Screen     string   `json:"screen,omitempty"`
	Session    Session  `json:"session,omitempty"`
}

// DefaultMux prefers the multiplexer the caller is running in, then whichever is installed.
func DefaultMux(env *Env) (string, error) {
	switch {
	case env.Getenv("TMUX") != "":
		return MuxTmux, nil
	case env.Getenv("HERDR_ENV") == "1":
		return MuxHerdr, nil
	case env.Getenv("REX_BLOCK") != "":
		return MuxRex, nil
	}
	if _, err := exec.LookPath(env.Bin("tmux")); err == nil {
		return MuxTmux, nil
	}
	if _, err := exec.LookPath(env.Bin("herdr")); err == nil {
		return MuxHerdr, nil
	}
	if _, err := exec.LookPath(env.rexBin()); err == nil {
		return MuxRex, nil
	}
	return "", fmt.Errorf("no tmux, herdr, or rex found; install one or pass --in")
}

// AgentArgv is the command that starts an agent: its executable, or opts.Command with "{agent}" filled
// in, followed by opts.Args. `cdrop claude` runs it in the caller's own terminal.
func AgentArgv(env *Env, opts LaunchOptions) ([]string, error) { return agentArgv(env, opts) }

// agentArgv builds the command that starts an agent.
func agentArgv(env *Env, opts LaunchOptions) ([]string, error) {
	switch opts.Kind {
	case Claude, Codex, Pi, OpenCode, Muse, Antigravity:
	default:
		return nil, fmt.Errorf("unsupported agent %q (want %s)", opts.Kind, strings.Join(Kinds, ", "))
	}
	argv := []string{env.Bin(opts.Kind)}
	if err := ValidLauncher(opts.Launcher, opts.LauncherArgs); err != nil {
		return nil, err
	}
	switch {
	case opts.Launcher != "" && strings.TrimSpace(opts.Command) != "":
		return nil, fmt.Errorf("start it with a launcher or a launch command, not both")
	case opts.Launcher != "":
		argv = append([]string{env.Bin(opts.Launcher), opts.Kind}, opts.LauncherArgs...)
	case strings.TrimSpace(opts.Command) != "":
		words, err := shellSplit(strings.ReplaceAll(opts.Command, "{agent}", opts.Kind))
		if err != nil {
			return nil, fmt.Errorf("launch command: %w", err)
		}
		if len(words) == 0 {
			return nil, fmt.Errorf("launch command is empty")
		}
		argv = words
	}
	argv = append(argv, opts.Args...)
	if opts.Prompt != "" && PromptAtLaunch(opts.Kind, AgentArgs(opts.Launcher, opts.LauncherArgs, opts.Args)) {
		switch opts.Kind {
		case OpenCode:
			argv = append(argv, "--prompt")
		case Antigravity:
			argv = append(argv, "--prompt-interactive")
		default:
			// After "--" the prompt is read as the prompt even when it is a word Codex knows as a
			// command (help, resume) or starts with "-".
			argv = append(argv, "--")
		}
		argv = append(argv, SendOptions{ReplyTo: opts.ReplyTo}.withSender(opts.Prompt))
	}
	return argv, nil
}

// codexCommands are the words that, first among Codex's arguments, name a command of its own: then a
// trailing word would be that command's argument, not a prompt for a new session.
var codexCommands = []string{"exec", "e", "review", "resume", "fork", "apply", "a", "login", "logout", "mcp", "plugin",
	"app", "app-server", "agents", "cloud", "sandbox", "debug", "queue", "archive", "unarchive", "delete", "features", "update", "doctor", "completion", "help"}

// agyCommands are Antigravity's own commands, and agyOneShot the flags that run one prompt and exit:
// with either, a prompt at launch would not start an interactive session.
var agyCommands = []string{"acp", "agent", "agents", "changelog", "conversations", "help", "install", "mcp", "mic-serve",
	"models", "plugin", "plugins", "remote-control", "update", "usage"}
var agyOneShot = []string{"-p", "--print", "--prompt", "-i", "--prompt-interactive"}

// PromptAtLaunch reports whether an agent started with these arguments takes its first prompt on its
// command line. OpenCode and Codex create a session only when they receive a message, so one started
// without a prompt never appears in `cdrop list`, and waiting for it to appear before sending
// the prompt would wait for ever. Antigravity does the same with a new conversation. OpenCode takes
// it as --prompt, Antigravity as --prompt-interactive, Codex as its last argument. A command of the
// agent's own (Codex's resume, fork, exec; Antigravity's conversations, mcp) is left alone: its
// session exists, or it reads its arguments another way.
func PromptAtLaunch(kind string, args []string) bool {
	switch kind {
	case OpenCode:
		return true
	case Codex:
		return len(args) == 0 || !slices.Contains(codexCommands, args[0])
	case Antigravity:
		if len(args) > 0 && slices.Contains(agyCommands, args[0]) {
			return false
		}
		return !slices.ContainsFunc(args, func(a string) bool {
			return slices.Contains(agyOneShot, a) || slices.ContainsFunc(agyOneShot, func(f string) bool {
				return strings.HasPrefix(f, "--") && strings.HasPrefix(a, f+"=")
			})
		})
	}
	return false
}

// maxTrustKeys bounds the keys pressed to get through a trust prompt.
const maxTrustKeys = 4

// Launch starts an agent in a new pane (a tmux window, herdr tab, or rex
// block, or a split beside opts.At) and, when opts.Timeout is set, waits for
// its session to appear in discovery. While it waits it watches the pane for
// first-run screens: a folder-trust prompt is accepted when opts.Trust is
// set, and any other screen is reported through opts.OnScreen and in the
// result's Status.
func Launch(ctx context.Context, newEnv func() (*Env, error), providers []Provider, opts LaunchOptions) (LaunchResult, error) {
	env, err := newEnv()
	if err != nil {
		return LaunchResult{}, err
	}
	if opts.Mux == "" {
		if opts.Mux, err = DefaultMux(env); err != nil {
			return LaunchResult{}, err
		}
	}
	mux, err := muxFor(opts.Mux)
	if err != nil {
		return LaunchResult{}, err
	}
	argv, err := agentArgv(env, opts)
	if err != nil {
		return LaunchResult{}, err
	}
	awaitCommand(ctx, env, argv[0])
	provider, err := ProviderFor(providers, opts.Kind)
	if err != nil {
		return LaunchResult{}, err
	}
	before := map[string]bool{}
	for _, s := range Discover(ctx, env, []Provider{provider}).Sessions {
		before[s.ID] = true
	}
	var w checkout
	if opts.Worktree != nil {
		w, err = createCheckout(ctx, env, opts)
		if err != nil {
			return LaunchResult{}, err
		}
		opts.Dir = w.dir
	}
	launchedAt := time.Now()

	res := LaunchResult{WorktreeResult: w.WorktreeResult, Mux: opts.Mux, Command: shellJoin(argv), Status: LaunchStarted}
	res.Location, err = mux.open(ctx, env, opts.At, opts.Dir, Title(opts.Kind, opts.Dir, opts.Name), argv)
	res.Pane = res.Location.Pane
	// A startup error may disappear with the pane before the first registration poll.
	var lastScreen string
	if err == nil && opts.Timeout > 0 {
		if screen, captureErr := mux.capture(ctx, env, res.Location, firstRunLines); captureErr == nil {
			lastScreen = screen
		}
	}
	if err != nil && opts.At.Session != "" && res.Pane == "" {
		err = noSuchSession(ctx, env, mux, opts.Mux, opts.At.Session, err)
	}
	if w.Worktree != "" {
		if err == nil {
			pending := env.launchIdentity(Session{Agent: opts.Kind}, res.Location).startedBy(ctx, env, opts.StartedBy)
			pending.RepoRoot, pending.Worktree = w.root, w.Worktree
			err = env.saveLaunch(pending)
		}
		if err != nil { // A partial open (e.g. herdr's pane run) may already own a live pane.
			if res.Pane != "" {
				clean, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				closeErr := mux.close(clean, env, res.Location)
				cancel()
				if closeErr != nil {
					return res, fmt.Errorf("%w; worktree %s kept: could not close pane: %v", err, w.Worktree, closeErr)
				}
				res.Pane = ""
			}
			return res, errors.Join(err, w.rollback(env))
		}
	}
	if err != nil || opts.Timeout <= 0 {
		return res, err
	}

	if opts.Interval <= 0 {
		opts.Interval = 500 * time.Millisecond
	}
	dir := canonicalDir(opts.Dir)
	deadline := time.Now().Add(opts.Timeout)
	reported, keys := "", 0
	confirmed := false
	// The agent shows a prompt it took on its command line, whose words can be those of a first-run screen.
	atLaunch := opts.Prompt != "" && PromptAtLaunch(opts.Kind, AgentArgs(opts.Launcher, opts.LauncherArgs, opts.Args))
	for {
		select {
		case <-ctx.Done():
			return res, ctx.Err()
		case <-time.After(opts.Interval):
		}
		env, err := newEnv()
		if err != nil {
			return res, err
		}
		if !res.Registered {
			var fresh []Session
			for _, s := range Discover(ctx, env, []Provider{provider}).Sessions {
				if !before[s.ID] && !s.Subagent && canonicalDir(s.Cwd) == dir {
					fresh = append(fresh, s)
				}
			}
			if s, ok := pickLaunched(ctx, env, mux, fresh, res.Location, launchedAt); ok {
				res.Session, res.Registered = s, true
				// Remember the pane is ours, so `stop` may close it.
				if w.Worktree == "" {
					_ = env.saveLaunch(env.launchIdentity(s, res.Location).startedBy(ctx, env, opts.StartedBy))
				} else if err := env.bindLaunch(s, res.Location, w); err != nil {
					return res, fmt.Errorf("record session for worktree %s: %w", w.Worktree, err)
				}
			}
		}
		screen, captureErr := mux.capture(ctx, env, res.Location, firstRunLines)
		if !res.Registered && captureErr == nil && strings.TrimSpace(screen) != "" {
			lastScreen = screen
		}
		waiting := firstRunScreen(screen)
		if waiting != "" && res.Registered && atLaunch && tookPrompt(ctx, env, provider, res.Session.ID, opts.Prompt, launchedAt) {
			waiting = "" // it is past every such screen, so the words are the task's
		}
		if waiting == ScreenTrust && opts.Trust && !confirmed && keys < maxTrustKeys {
			if key := trustKey(screen); key != "" {
				if err := mux.press(ctx, env, res.Location, key); err != nil {
					return res, fmt.Errorf("accept the trust prompt: %w", err)
				}
				keys++
				// A slow redraw must not send a second Enter into the next menu.
				confirmed = key == "enter"
				continue
			}
		}
		switch {
		case waiting != "":
			res.Status = screenStatus[waiting]
			// Just after Enter the prompt may only be slow to go; the result says so if it stays.
			if waiting != reported && opts.OnScreen != nil && !(confirmed && waiting == ScreenTrust) {
				opts.OnScreen(waiting, res.Location)
			}
			reported = waiting
		case res.Registered && captureErr == nil:
			res.Status = LaunchRegistered
			return res, nil
		case res.Registered:
			// The pane could not be read, so a dialog cannot be ruled out yet;
			// keep checking, and settle for registered at the deadline.
			res.Status = LaunchRegistered
		default:
			res.Status = LaunchNotRegistered
		}
		if time.Now().After(deadline) {
			if !res.Registered && (res.Status == LaunchNotRegistered || res.Status == LaunchWaitingForSetup) {
				res.Screen = paneText(lastScreen, res.Pane, startScreenLines, startScreenBytes)
			}
			return res, nil
		}
	}
}

// tookPrompt reports whether session id has taken in prompt since the launch. That a session is live does not
// say so: its lock may be held before its first message, and its transcript begins with that.
func tookPrompt(ctx context.Context, env *Env, p Provider, id, prompt string, since time.Time) bool {
	for _, s := range Discover(ctx, env, []Provider{p}).Sessions {
		if s.ID == id {
			msgs, err := p.Transcript(ctx, env, s)
			return err == nil && !TakenIn(msgs, prompt, since).IsZero()
		}
	}
	return false
}

// launchSlack allows for clock and timestamp granularity around the launch time.
const launchSlack = 5 * time.Second

// commandWait is how long a start waits for the agent's command to be on the PATH again.
const commandWait = time.Minute

// awaitCommand waits, up to commandWait, for the command that starts an agent to be on the PATH. An agent
// updating itself is missing for a moment: npm moves the old `claude` aside before it unpacks the new
// one, which takes as long as the download, and a pane opened then says `command not found` and is gone.
// A command still missing after the wait is started anyway, since the pane's shell may find it where
// this process can't, and its pane says what went wrong.
func awaitCommand(ctx context.Context, env *Env, name string) {
	if env.LookPath == nil {
		return
	}
	deadline := time.Now().Add(commandWait)
	for {
		if _, err := env.LookPath(name); err == nil || !time.Now().Before(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// pickLaunched finds the launched agent among sessions that are new since the
// launch. A session running in the launched pane wins. Otherwise only a
// session that started after the launch counts, so an older session that
// merely became visible (for example because a new client opened in its
// directory) is never mistaken for it. With no start time to go on, a single
// new session is accepted and anything more is left until the pane decides.
func pickLaunched(ctx context.Context, env *Env, mux multiplexer, fresh []Session, want Location, launchedAt time.Time) (Session, bool) {
	for _, s := range fresh {
		if s.PID <= 0 {
			continue
		}
		if loc, ok := mux.locate(ctx, env, s.PID, s.TTY); ok && loc.Pane == want.Pane {
			return s, true
		}
	}
	var started, undated []Session
	for _, s := range fresh {
		switch {
		case s.StartedAt.IsZero():
			undated = append(undated, s)
		case !s.StartedAt.Before(launchedAt.Add(-launchSlack)):
			started = append(started, s)
		}
	}
	if len(started) > 0 {
		sort.SliceStable(started, func(i, j int) bool { return started[i].StartedAt.After(started[j].StartedAt) })
		return started[0], true
	}
	if len(undated) == 1 && len(fresh) == 1 {
		return undated[0], true
	}
	return Session{}, false
}

// shellSplit splits a command line into words, honouring single quotes,
// double quotes, and backslash escapes. It does not expand anything.
func shellSplit(line string) ([]string, error) {
	var words []string
	var cur strings.Builder
	inWord, quote, escaped := false, rune(0), false
	for _, r := range line {
		switch {
		case escaped:
			cur.WriteRune(r)
			escaped = false
		case quote == '\'' && r == '\'':
			quote = 0
		case quote == '\'':
			cur.WriteRune(r)
		case r == '\\':
			escaped, inWord = true, true
		case quote == '"' && r == '"':
			quote = 0
		case quote == '"':
			cur.WriteRune(r)
		case r == '\'' || r == '"':
			quote, inWord = r, true
		case r == ' ' || r == '\t' || r == '\n':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 || escaped {
		return nil, fmt.Errorf("unterminated quote or escape in %q", line)
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words, nil
}

// shellJoin quotes argv for a POSIX shell.
func shellJoin(argv []string) string {
	quoted := make([]string, len(argv))
	for i, a := range argv {
		if a != "" && strings.IndexFunc(a, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./=:@%+,", r))
		}) < 0 {
			quoted[i] = a
		} else {
			quoted[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
	}
	return strings.Join(quoted, " ")
}
