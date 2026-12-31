package local

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/agents"
)

// Start starts an agent in a multiplexer, adds it to the agents this machine shares so whoever started
// it can reach it, and sends it the prompt.
func (m Machine) Start(ctx context.Context, in agentapi.LocalStart) (agentapi.StartResult, error) {
	dir := in.Dir
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return agentapi.StartResult{}, err
		}
		dir = home
	}
	if !filepath.IsAbs(dir) {
		return agentapi.StartResult{}, agentapi.Errorf("bad_request", "%q is not an absolute directory", dir)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return agentapi.StartResult{}, agentapi.Errorf("bad_request", "%s is not a directory on %s", dir, m.Name)
	}

	kind := strings.ToLower(in.Kind)
	// What the caller names wins over this machine's launch_in and launch_command.
	mux := strings.ToLower(in.In)
	if mux != "" && agentapi.LaunchApp(mux) == "" && !slices.Contains(agentapi.Multiplexers, mux) {
		return agentapi.StartResult{}, agentapi.Errorf("bad_request", "--in %s: an agent started from another machine opens in %s, t3, or the Codex desktop app", in.In, strings.Join(agentapi.Multiplexers, ", "))
	}
	// An app takes a folder, a name and a prompt. What asks for more than that needs a terminal.
	terminal := in.Worktree != nil || in.Command != "" || in.Launcher != "" || !placement(in.StartOptions).IsZero()
	// The machine's own launch_in may be an app too: only a start it can make just as asked goes there.
	if mux == "" {
		mux = m.LaunchIn
		if agentapi.LaunchApp(mux) != "" && (terminal || len(in.Args) > 0 || in.Unattended || !agentapi.StartsUnattended(kind, mux, in.Prompt)) {
			mux = ""
		}
	}
	app := agentapi.LaunchApp(mux)
	switch {
	case app != "" && !agentapi.StartsUnattended(kind, mux, in.Prompt):
		return agentapi.StartResult{}, agentapi.Errorf("bad_request", "--in %s: that app needs a prompt it can send itself, or someone at %s", mux, m.Name)
	case app != "" && terminal:
		return agentapi.StartResult{}, agentapi.Errorf("bad_request", "--in %s takes no worktree, launch command, launcher, session, window, or pane", mux)
	}

	if err := agentapi.ValidLauncher(in.Launcher, in.LauncherArgs); err != nil {
		return agentapi.StartResult{}, agentapi.Errorf("bad_request", "%v", err)
	}
	if in.Launcher != "" && in.Command != "" {
		return agentapi.StartResult{}, agentapi.Errorf("bad_request", "start it with a launcher or a launch command, not both")
	}
	// A launcher named is the one used, or nothing starts: this machine's own command for the kind is
	// not a stand-in for it.
	command := cmp.Or(in.Command, m.LaunchCommands[kind], m.LaunchCommand)
	if in.Launcher != "" || app != "" {
		command = ""
	}
	newEnv, providers := m.sources()
	if in.Launcher != "" {
		env, err := newEnv()
		if err != nil {
			return agentapi.StartResult{}, err
		}
		if _, err := agents.LauncherPath(env, in.Launcher); err != nil {
			return agentapi.StartResult{}, agentapi.Errorf("launcher_missing", "%s cannot start %s through %s: %v", m.Name, kind, in.Launcher, err)
		}
	}

	timeout := m.StartTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	if in.Timeout != nil {
		timeout = min(max(*in.Timeout, 0), agentapi.MaxStartTimeout)
	}
	args := in.Args
	if in.Unattended {
		args = unattended(kind, command, in.LauncherArgs, args)
	}

	began := time.Now()
	if app != "" {
		return m.startInApp(ctx, in, agents.LaunchOptions{Kind: kind, Dir: dir, Name: in.Name, Mux: app, Args: in.Args, Prompt: in.Prompt, Timeout: timeout})
	}
	res, err := agents.Launch(ctx, newEnv, providers(), agents.LaunchOptions{
		Kind: kind, Dir: dir, Worktree: in.Worktree, AllowRepo: in.AllowRepo, Name: in.Name, Mux: mux, At: placement(in.StartOptions), Command: command,
		Launcher: in.Launcher, LauncherArgs: in.LauncherArgs, Args: args,
		Prompt: in.Prompt, ReplyTo: in.ReplyTo, Trust: in.Trust, Timeout: timeout,
		// An agent that asked for it, from another machine or the org's server, has it as its helper.
		StartedBy: agents.Starter{ID: in.ReplyTo},
		// Only a plain start is ours to turn into a resume. A wrapper or caller's
		// arguments may already choose a thread, provider or subcommand.
		PinCodexThread: kind == agentapi.Codex && in.Unattended && in.HireScope != nil && in.HireScope.StopOwn &&
			command == "" && in.Launcher == "" && len(in.Args) == 0 && timeout > 0,
	})
	out := agentapi.StartResult{WorktreeResult: res.WorktreeResult, Status: res.Status, Screen: res.Screen, Mux: res.Mux, Pane: res.Pane, Session: res.Location.Session}
	if err != nil {
		var refusal *agentapi.Error
		if errors.As(err, &refusal) {
			return out, refusal
		}
		// The pane may be open all the same; say where, as below.
		e := agentapi.Errorf("start_failed", "%v", err)
		e.Mux, e.Pane = res.Mux, res.Pane
		return out, e
	}

	// Some agents get the prompt on their command line, so it is sent once they launch. What the agent
	// makes of its arguments counts those a launcher passes on to it as well.
	agentArgs := agents.AgentArgs(in.Launcher, in.LauncherArgs, in.Args)
	atLaunch := agents.PromptAtLaunch(kind, agentArgs)
	out.Sent = atLaunch && in.Prompt != ""
	if !res.Registered {
		if in.Unattended && (res.Status == agentapi.LaunchNotRegistered || res.Status == agentapi.LaunchWaitingForSetup) {
			// No agent confirmed delivery. The daemon drops the result (including Screen) on error.
			out.Sent = false
			return out, nil
		}
		if in.Prompt != "" && !atLaunch {
			e := agentapi.Errorf("start_failed", "started %s in %s pane %s, but it did not appear within %s (%s); the prompt was not sent", kind, res.Mux, res.Pane, timeout, res.Status)
			e.Mux, e.Pane = res.Mux, res.Pane
			return out, e
		}
		return out, nil
	}

	s := res.Session
	if err := m.share(ctx, s); err != nil {
		return out, agentapi.Errorf("start_failed", "started %s/%s, but could not share it: %v", m.Name, s.ID, err)
	}
	out.ID = m.Name + "/" + s.ID
	if res.Status != agentapi.LaunchRegistered {
		// The agent is up and shared, but at a screen someone has to answer: Sent is false unless the prompt
		// went on its command line.
		return out, nil
	}

	if in.Prompt != "" && atLaunch && len(agentArgs) > 0 {
		// On its command line the prompt is in the transcript as soon as there is one, so it cannot be
		// counted apart from an earlier copy. A new session holds none, but arguments can resume one, and
		// what they mean is the agent's to say; the session itself shows it, by holding something from
		// before this launch.
		held, err := m.Read(ctx, agentapi.LocalRead{ID: s.ID, ReadOptions: agentapi.ReadOptions{All: true}})
		out.PriorUnknown = (err != nil && !errors.Is(err, fs.ErrNotExist)) || heldBefore(held.Entries, in.Prompt, began)
	}
	if in.Prompt != "" && !atLaunch {
		if err := m.sendFirst(ctx, s, in, &out); err != nil {
			return out, err
		}
	}
	out.Sent = in.Prompt != ""
	return out, nil
}

// sendFirst sends a started agent its first message, and notes in out how many earlier messages held the
// same words and the ID the agent has afterwards.
func (m Machine) sendFirst(ctx context.Context, s agents.Session, in agentapi.LocalStart, out *agentapi.StartResult) error {
	newEnv, providers := m.sources()
	env, err := newEnv()
	if err != nil {
		return err
	}
	ps := providers()
	idx := agents.Discover(ctx, env, ps)
	// A resumed session may already hold this prompt; the reply to it is a match beyond these. If they
	// cannot be counted, the prompt is not sent: the caller could take an earlier answer for its reply.
	before, err := m.Read(ctx, agentapi.LocalRead{ID: s.ID, ReadOptions: agentapi.ReadOptions{All: true}})
	if out.Prior, err = priorSent(before.Entries, in.Prompt, err); err != nil {
		return agentapi.Errorf("start_failed", "started %s, but could not tell what it already held, so the prompt was not sent: %v", out.ID, err)
	}
	got, _, err := agents.Send(ctx, env, ps, idx, s, in.Prompt, agents.SendOptions{ReplyTo: in.ReplyTo})
	if err != nil {
		return agentapi.Errorf("start_failed", "started %s but sending the prompt failed: %v", out.ID, err)
	}
	// The first message can change a Pi session's ID; report the one that stays live.
	got = agents.Settle(ctx, newEnv, ps, got, 30*time.Second, 0)
	if got.ID == "" || got.ID == s.ID {
		return nil
	}
	out.ID = m.Name + "/" + got.ID
	if err := m.share(ctx, got); err != nil {
		return agentapi.Errorf("start_failed", "started %s, but could not share it: %v", out.ID, err)
	}
	return nil
}

// startInApp starts an agent in an app that sends the prompt itself, and shares it.
func (m Machine) startInApp(ctx context.Context, in agentapi.LocalStart, opts agents.LaunchOptions) (agentapi.StartResult, error) {
	// An agent that asked for it is named, so the new one knows the message is not its user's.
	if line := agents.SenderLine(agents.SendOptions{ReplyTo: in.ReplyTo}); line != "" {
		opts.Prompt = line + "\n\n" + opts.Prompt
	}
	newEnv, providers := m.sources()
	res, err := agents.LaunchInApp(ctx, newEnv, providers(), opts)
	out := agentapi.StartResult{Status: res.Status, Mux: res.Mux, Pane: res.Pane}
	if err != nil {
		return out, agentapi.Errorf("start_failed", "%v", err)
	}
	out.Sent = true
	if !res.Registered {
		if opts.Timeout > 0 {
			return out, agentapi.Errorf("start_failed", "started %s in %s, but it did not appear within %s, so it is not shared", opts.Kind, agents.AppLabel(opts.Mux), opts.Timeout)
		}
		return out, nil
	}
	if err := m.share(ctx, res.Session); err != nil {
		return out, agentapi.Errorf("start_failed", "started %s/%s, but could not share it: %v", m.Name, res.Session.ID, err)
	}
	out.ID = m.Name + "/" + res.Session.ID
	return out, nil
}

// share puts a started session on the org's network and follows the process that holds it, so the
// agent stays shared when its session changes (a /clear, or a Pi session taking its file's ID).
func (m Machine) share(ctx context.Context, s agents.Session) error {
	if m.Home == "" {
		return nil
	}
	newEnv, providers := m.sources()
	now := time.Now().UTC()
	change := SharedChange{Add: []AddedAgent{{ID: s.ID, Added: now}}}
	if env, err := newEnv(); err == nil {
		idx := agents.Discover(ctx, env, providers())
		if proc, ok := agents.Holder(ctx, env, idx, s); ok {
			change.Follow = []SharedProcess{{PID: proc.PID, Started: proc.Start, Added: now, Session: s.ID}}
		}
	}
	return SaveShared(m.Home, func(string) bool { return true }, now, change)
}

// priorSent is how many messages already hold the prompt, given a read of the session before it is sent. A
// session with no transcript file yet is a new one, which holds none; any other failure is not an answer.
func priorSent(entries []agentapi.Entry, prompt string, readErr error) (int, error) {
	switch {
	case readErr == nil:
		return CountSent(entries, prompt), nil
	case errors.Is(readErr, fs.ErrNotExist):
		return 0, nil
	}
	return 0, readErr
}

// heldBefore reports whether a session started with prompt on its command line, in a launch that began at
// began, holds anything from before it: a session the launch resumed, not one it made. A new session opens
// with the prompt, holds it once, and has nothing dated before the launch (by this machine's clock, which
// also stamped the transcript; compared by the second, as some agents record no finer). Some agents leave
// a message undated, so a missing time alone says nothing: the order and the count do.
func heldBefore(entries []agentapi.Entry, prompt string, began time.Time) bool {
	began = began.Truncate(time.Second)
	first := true
	for _, e := range entries {
		if t, err := time.Parse(time.RFC3339Nano, e.Time); err == nil && t.Before(began) {
			return true
		}
		if first && (e.Type == "user" || e.Type == "assistant") {
			first = false
			if !isSent(e, prompt) {
				return true
			}
		}
	}
	return CountSent(entries, prompt) > 1
}

// CountSent counts the user entries that hold the opening words of sent.
func CountSent(entries []agentapi.Entry, sent string) int {
	n := 0
	for _, e := range entries {
		if isSent(e, sent) {
			n++
		}
	}
	return n
}

func isSent(e agentapi.Entry, sent string) bool {
	needle := []rune(squash(sent))
	if len(needle) > 60 {
		needle = needle[:60]
	}
	return e.Type == "user" && strings.Contains(squash(e.Text), string(needle))
}

// ReplyAfter finds the answer to a delivered message: the entries from the last user entry holding the
// message's opening words, once an assistant or error entry follows it. Agents wrap and reflow delivered
// text (a sender line, relay instructions, pane line breaks), so only the opening words are matched,
// ignoring whitespace. prior is how many entries held them before it was sent (CountSent), and only a
// match beyond those is the message.
func ReplyAfter(entries []agentapi.Entry, sent string, prior int) ([]agentapi.Entry, bool) {
	if CountSent(entries, sent) <= prior {
		return nil, false
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if !isSent(entries[i], sent) {
			continue
		}
		for _, e := range entries[i+1:] {
			if e.Type == "assistant" || e.Type == "error" {
				return entries[i:], true
			}
		}
		return nil, false
	}
	return nil, false
}

func squash(s string) string { return strings.Join(strings.Fields(s), " ") }
