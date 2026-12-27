package agents

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Desktop apps that host agent sessions. A session in one has no pane, so
// Context Drop names the app instead.
const (
	// MuxDesktop is the `start --in` value that opens the agent's desktop app.
	MuxDesktop = "desktop"

	AppClaudeDesktop = "claude-desktop"
	AppCodexDesktop  = "codex-desktop"
)

// LaunchApp names the app an `--in` value means: MuxDesktop for the agent's
// own desktop app, AppT3Code, or AppConductor. It is "" for a multiplexer.
func LaunchApp(in string) string {
	switch strings.ToLower(strings.TrimSpace(in)) {
	case MuxDesktop:
		return MuxDesktop
	case "t3", "t3code", AppT3Code, "t3 code":
		return AppT3Code
	case AppConductor:
		return AppConductor
	}
	return ""
}

// AppStarts reports whether `start --in` an app can start kind. The apps run
// many agents, but only these two are found and messaged once they are up.
func AppStarts(kind string) bool { return kind == Claude || kind == Codex }

// AppSendsPrompt reports whether starting kind in the app (a LaunchApp value)
// with prompt needs nobody at the app: T3 Code starts a thread from its
// command line, and the Codex desktop app runs a message queued for a thread
// when asked to wake it. The Claude desktop app and Conductor only fill the
// prompt in, and a person sends it.
func AppSendsPrompt(kind, app, prompt string) bool {
	switch app {
	case AppT3Code:
		return true
	case MuxDesktop:
		return kind == Codex && strings.TrimSpace(prompt) != ""
	}
	return false
}

// StartsUnattended reports whether an agent can be started `--in` in with nobody at the machine: in a
// multiplexer, or in an app that sends the prompt itself. The others only fill it in for a person to send.
func StartsUnattended(kind, in, prompt string) bool {
	app := LaunchApp(in)
	return app == "" || AppStarts(kind) && strings.TrimSpace(prompt) != "" && AppSendsPrompt(kind, app, prompt)
}

// ErrAppCannotSend is why an app that should have run a prompt by itself
// could not be made to. Nothing has been started; starting again with
// LaunchOptions.ByHand opens the app for a person to send the prompt.
var ErrAppCannotSend = errors.New("the app could not be given the prompt to run by itself")

// AppLabel names a desktop app for display, e.g. "claude desktop".
func AppLabel(app string) string {
	return strings.ReplaceAll(app, "-", " ")
}

// codexDesktopProcess reports whether a Codex thread's process belongs to the
// Codex desktop app, which ships inside ChatGPT.app (and once as Codex.app).
func codexDesktopProcess(command string) bool {
	return strings.Contains(command, "/ChatGPT.app/") || strings.Contains(command, "/Codex.app/")
}

// desktopURL is the deep link that opens a new session in the agent's desktop
// app, in dir, with prompt typed into the composer. The apps fill the prompt
// in but do not send it; the person presses Enter.
func desktopURL(kind, dir, prompt string) (string, error) {
	q := url.Values{}
	switch kind {
	case Claude:
		q.Set("folder", dir)
		if prompt != "" {
			q.Set("q", prompt)
		}
		q.Set("source", "context-drop")
		return "claude://code/new?" + q.Encode(), nil
	case Codex:
		q.Set("path", dir)
		if prompt != "" {
			q.Set("prompt", prompt)
		}
		return "codex://threads/new?" + q.Encode(), nil
	}
	return "", fmt.Errorf("%s has no desktop app; --in desktop supports claude and codex", kind)
}

// conductorURL is the deep link that opens Conductor's new-workspace composer
// for the repository at dir, with prompt typed in. Conductor reads the part
// after the scheme as key=value pairs, percent-encoded, and sends the prompt
// when the person creates the workspace.
func conductorURL(dir, prompt string) string {
	esc := func(v string) string { return strings.ReplaceAll(url.QueryEscape(v), "+", "%20") }
	link := "conductor://path=" + esc(dir)
	if prompt != "" {
		link += "&prompt=" + esc(prompt)
	}
	return link
}

// DesktopApp is the app a kind's desktop sessions report.
func DesktopApp(kind string) string {
	if kind == Codex {
		return AppCodexDesktop
	}
	return AppClaudeDesktop
}

// LaunchInApp starts an agent in the app opts.Mux names (see LaunchApp) and,
// when opts.Timeout is set, waits for its session to appear.
//
// T3 Code starts the thread by itself, and so does the Codex desktop app when
// there is a prompt (see AppSendsPrompt). The Claude desktop app and
// Conductor, and either desktop app with opts.ByHand, are opened with a deep
// link that fills the prompt in; they create the session only once the
// person sends it, so the wait covers them pressing Enter (or typing a
// prompt). Conductor runs the agent in a new worktree, so its session is not
// matched by directory.
func LaunchInApp(ctx context.Context, newEnv func() (*Env, error), providers []Provider, opts LaunchOptions) (LaunchResult, error) {
	if !AppStarts(opts.Kind) {
		return LaunchResult{}, fmt.Errorf("%s cannot be started in an app; --in desktop, t3, and conductor start claude and codex", opts.Kind)
	}
	if !opts.At.IsZero() || strings.TrimSpace(opts.Command) != "" {
		return LaunchResult{}, fmt.Errorf("--in %s takes no --session, --window, --pane, or --command", opts.Mux)
	}
	if opts.Mux == AppT3Code {
		return launchT3(ctx, newEnv, providers, opts)
	}
	if len(opts.Args) > 0 {
		return LaunchResult{}, fmt.Errorf("--in %s takes no agent arguments", opts.Mux)
	}
	if !opts.ByHand && AppSendsPrompt(opts.Kind, opts.Mux, opts.Prompt) {
		return launchCodexDesktop(ctx, newEnv, providers, opts)
	}
	app, link, anyDir := AppConductor, conductorURL(opts.Dir, opts.Prompt), true
	if opts.Mux != AppConductor {
		var err error
		if link, err = desktopURL(opts.Kind, opts.Dir, opts.Prompt); err != nil {
			return LaunchResult{}, err
		}
		app, anyDir = DesktopApp(opts.Kind), false
	}
	env, err := newEnv()
	if err != nil {
		return LaunchResult{}, err
	}
	provider, err := ProviderFor(providers, opts.Kind)
	if err != nil {
		return LaunchResult{}, err
	}
	before := liveIDs(ctx, env, provider)
	launchedAt := time.Now()
	res := LaunchResult{Mux: opts.Mux, Pane: app, Command: link, Status: LaunchStarted}
	if err := openURL(ctx, env, link, false); err != nil {
		return res, fmt.Errorf("open the %s app: %w", AppLabel(app), err)
	}
	if opts.Interval <= 0 {
		opts.Interval = 2 * time.Second // the wait is for a person pressing Enter
	}
	return awaitInApp(ctx, newEnv, provider, opts, res, app, before, launchedAt, anyDir)
}

// launchCodexDesktop starts a thread in the Codex desktop app with nobody at
// the app. The app offers no way to start one from outside, but it runs a
// message queued for a thread it is asked to wake (as Send relies on), and
// that holds for a thread it has never opened. So the thread is made first,
// empty, by a Codex app-server of our own that exits at once; the prompt is
// queued for it; and the app is woken, which takes the thread over and runs
// the prompt as its first turn. The app is started if it is not running, and
// never brought forward.
func launchCodexDesktop(ctx context.Context, newEnv func() (*Env, error), providers []Provider, opts LaunchOptions) (LaunchResult, error) {
	env, err := newEnv()
	if err != nil {
		return LaunchResult{}, err
	}
	provider, err := ProviderFor(providers, Codex)
	if err != nil {
		return LaunchResult{}, err
	}
	thread := Session{Agent: Codex, App: AppCodexDesktop, Cwd: opts.Dir}
	if thread.NativeID, err = codexNewThread(ctx, env, env.codexBin(ctx, thread), opts.Dir, Title(Codex, opts.Dir, opts.Name)); err != nil {
		return LaunchResult{}, fmt.Errorf("%w: %v", ErrAppCannotSend, err)
	}
	res := LaunchResult{Mux: MuxDesktop, Pane: thread.NativeID, Command: "codex://threads/wake/" + thread.NativeID, Status: LaunchStarted}
	if _, err := provider.Send(ctx, env, thread, opts.Prompt, SendOptions{}); err != nil {
		return res, fmt.Errorf("thread %s is made, but the Codex desktop app was not given its prompt: %w", thread.NativeID, err)
	}
	return awaitSession(ctx, newEnv, provider, opts, res, func(sessions []Session) (Session, bool) {
		for _, s := range sessions {
			if s.NativeID == thread.NativeID {
				return s, true
			}
		}
		return Session{}, false
	})
}

// liveIDs is the set of sessions a provider lists now.
func liveIDs(ctx context.Context, env *Env, provider Provider) map[string]bool {
	ids := map[string]bool{}
	for _, s := range Discover(ctx, env, []Provider{provider}).Sessions {
		ids[s.ID] = true
	}
	return ids
}

// awaitInApp waits up to opts.Timeout for the session an app was asked to
// start: one of the kind, in the app, that is not in before. Like
// pickLaunched, only a session that started after the launch counts, so an
// older one missed by the first scan is never taken for it; with no start
// time to go on, a lone new session is accepted. Unless anyDir, the session
// must run in opts.Dir or the project folder above it.
func awaitInApp(ctx context.Context, newEnv func() (*Env, error), provider Provider, opts LaunchOptions, res LaunchResult,
	app string, before map[string]bool, launchedAt time.Time, anyDir bool) (LaunchResult, error) {
	dir := canonicalDir(opts.Dir)
	return awaitSession(ctx, newEnv, provider, opts, res, func(sessions []Session) (Session, bool) {
		var newest Session
		var undated []Session
		for _, s := range sessions {
			if before[s.ID] || s.Subagent || s.App != app || !(anyDir || dirWithin(dir, canonicalDir(s.Cwd))) {
				continue
			}
			switch {
			case s.StartedAt.IsZero():
				undated = append(undated, s)
			case s.StartedAt.Before(launchedAt.Add(-launchSlack)):
			case newest.ID == "" || s.StartedAt.After(newest.StartedAt):
				newest = s
			}
		}
		if newest.ID == "" && len(undated) == 1 {
			newest = undated[0]
		}
		return newest, newest.ID != ""
	})
}

// awaitSession polls the provider's sessions until pick finds the one that
// was started, or opts.Timeout passes.
func awaitSession(ctx context.Context, newEnv func() (*Env, error), provider Provider, opts LaunchOptions, res LaunchResult,
	pick func([]Session) (Session, bool)) (LaunchResult, error) {
	if opts.Timeout <= 0 {
		return res, nil
	}
	if opts.Interval <= 0 {
		opts.Interval = 500 * time.Millisecond
	}
	deadline := time.Now().Add(opts.Timeout)
	for {
		select {
		case <-ctx.Done():
			return res, ctx.Err()
		case <-time.After(opts.Interval):
		}
		env, err := newEnv() // a fresh Env: each one reads the process table once
		if err != nil {
			return res, err
		}
		if s, ok := pick(Discover(ctx, env, []Provider{provider}).Sessions); ok {
			res.Session, res.Registered, res.Status = s, true, LaunchRegistered
			return res, nil
		}
		if time.Now().After(deadline) {
			res.Status = LaunchNotRegistered
			return res, nil
		}
	}
}

// dirWithin reports whether dir is root or a folder inside it.
func dirWithin(dir, root string) bool {
	if root == "" {
		return false
	}
	return dir == root || strings.HasPrefix(dir, strings.TrimSuffix(root, "/")+"/")
}

// openURL hands a link to macOS `open`; background keeps the app from coming forward.
func openURL(ctx context.Context, env *Env, link string, background bool) error {
	args := []string{link}
	if background {
		args = []string{"-g", link}
	}
	_, err := env.runEnv(ctx, nil, nil, env.Bin("open"), args...)
	return err
}
