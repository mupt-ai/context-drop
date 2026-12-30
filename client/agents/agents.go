package agents

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/core/agentapi"
)

// Providers returns every built-in provider.
func Providers() []Provider {
	return []Provider{claudeProvider{}, codexProvider{}, piProvider{}, openCodeProvider{}, antigravityProvider{}}
}

// Discover runs every provider and returns live sessions in a deterministic order, with the T3 Code
// threads Context Drop started whose agent is not running now (see addHosted).
func Discover(ctx context.Context, env *Env, providers []Provider) Index {
	type result struct {
		sessions []Session
		err      error
	}
	results := make([]result, len(providers))
	var wg sync.WaitGroup
	for i, p := range providers {
		wg.Add(1)
		go func(i int, p Provider) {
			defer wg.Done()
			s, err := p.Discover(ctx, env)
			results[i] = result{s, err}
		}(i, p)
	}
	wg.Wait()
	var idx Index
	for i, r := range results {
		if r.err != nil {
			idx.Warnings = append(idx.Warnings, fmt.Sprintf("%s: %v", providers[i].Kind(), r.err))
		}
		idx.Sessions = append(idx.Sessions, r.sessions...)
	}
	idx.Sessions = withoutAskRuns(ctx, env, idx.Sessions)
	nameHosts(ctx, env, idx.Sessions)
	for i := range idx.Sessions {
		s := &idx.Sessions[i]
		if s.ID == "" {
			s.ID = agentapi.MakeID(s.Agent, s.NativeID)
		}
		if s.Status == "" {
			s.Status = agentapi.StatusUnknown
		}
	}
	idx.Sessions = addHosted(env, providers, idx.Sessions)
	applyNames(env, idx.Sessions)
	sortSessions(idx.Sessions)
	return idx
}

// withoutAskRuns drops the runs Ask starts to answer a question. An agent's program lists such a run
// as a session for as long as it lasts, and it is nobody's agent: it must not be listed or messaged.
func withoutAskRuns(ctx context.Context, env *Env, sessions []Session) []Session {
	if env.Processes == nil {
		return sessions
	}
	procs, err := env.Procs(ctx)
	if err != nil {
		return sessions
	}
	kept := sessions[:0]
	for _, s := range sessions {
		if !isAskRun(procs, s.PID) {
			kept = append(kept, s)
		}
	}
	return kept
}

// isAskRun reports whether pid is a run Ask started. Context Drop is the parent of no other agent but
// the one `cdrop claude` runs in its own terminal: the rest it starts open in a multiplexer's
// pane. A run is known by the directory on its command line, whatever its parent is; one that hides its
// command line (Pi's) only by its parent.
func isAskRun(procs map[int]Process, pid int) bool {
	p, ok := procs[pid]
	if !ok || pid <= 0 {
		return false
	}
	if strings.Contains(p.Command, askMark) {
		return true
	}
	parent, ok := procs[p.PPID]
	if !ok {
		return false
	}
	if commandBase(parent.Command) != "cdrop" {
		return false
	}
	_, launcher := LauncherKind(parent.Command)
	return !launcher
}

// CLICommands are the CLI's own commands, by name: the words that, after `cdrop`, are never a program
// to start an agent through. The CLI's tests hold this to the commands it has.
var CLICommands = []string{
	"setup", "list", "ls", "read", "keys", "ask", "send", "start", "stop", "inbox", "reply", "link", "group", "style", "upload", "share", "unshare", "invite", "web",
	"machines", "join", "init", "daemon", "leave", "plugin", "extension", "ext", "extensions", "deploy", "mods", "call", "update",
	"hire", "uninstall", "version", "whoami", "approvals", "mcp", "briefing", "help", "completion",
}

// LauncherKind reports whether command is the CLI starting an agent in its own terminal, and which
// kind: `cdrop claude ...`, or through another program, `cdrop dari claude ...` (the program, then the
// kind). Such a command follows itself, so the agent it starts is shared.
func LauncherKind(command string) (kind string, ok bool) {
	words := strings.Fields(command)
	if len(words) < 2 || commandBase(command) != "cdrop" {
		return "", false
	}
	if slices.Contains(agentapi.Kinds, words[1]) {
		return words[1], true
	}
	if len(words) > 2 && slices.Contains(agentapi.Kinds, words[2]) && !strings.HasPrefix(words[1], "-") && !slices.Contains(CLICommands, words[1]) {
		return words[2], true
	}
	return "", false
}

// sortSessions orders top-level sessions by agent then native ID, with each
// session's subagents directly after it.
func sortSessions(sessions []Session) {
	rank := map[string]int{}
	for i, k := range agentapi.Kinds {
		rank[k] = i
	}
	parentKey := func(s Session) string {
		if s.Subagent {
			return s.ParentNativeID
		}
		return s.NativeID
	}
	sort.SliceStable(sessions, func(i, j int) bool {
		a, b := sessions[i], sessions[j]
		if a.Agent != b.Agent {
			return rank[a.Agent] < rank[b.Agent]
		}
		if pa, pb := parentKey(a), parentKey(b); pa != pb {
			return pa < pb
		}
		if a.Subagent != b.Subagent {
			return !a.Subagent
		}
		return a.NativeID < b.NativeID
	})
}

// relayText wraps a message for a Claude Code subagent, which can only be reached through its parent.
func relayText(s Session, text string) string {
	label := s.Name
	if label == "" {
		label = lastSegment(s.NativeID)
	}
	id := lastSegment(s.NativeID)
	return fmt.Sprintf("[context-drop relay] The following message is for your subagent %q (id %s). "+
		"Forward it to that subagent with the SendMessage tool (to: %q). Do not act on it yourself.\n\n%s", label, id, id, text)
}

// Send delivers text to s and returns the receiving session and how it was reached. Claude
// Code subagents have no inbox of their own, so their message goes to
// the parent session with instructions to forward it.
func Send(ctx context.Context, env *Env, providers []Provider, idx Index, s Session, text string, opts SendOptions) (Session, Delivery, error) {
	if strings.TrimSpace(text) == "" {
		return s, Delivery{}, fmt.Errorf("message is empty")
	}
	p, err := ProviderFor(providers, s.Agent)
	if err != nil {
		return s, Delivery{}, err
	}
	text = opts.withSender(text)
	if asleep(s) {
		sent, err := delivery(agentapi.DeliveryT3Prompt, "", sendT3(ctx, env, s, text))
		return s, sent, err
	}
	// A raw web prompt can become a command or an empty Enter when pasted
	// into a terminal. Claude checks its own multiline paste in typeClaude.
	if opts.RequireDirect && (s.Agent == agentapi.Antigravity || s.Agent == agentapi.Pi && s.socket == "") {
		if line := pasteLine(text); line == "" || agentapi.RunsCommand(line) {
			return s, Delivery{}, fmt.Errorf("cannot type this message safely into %s", s.ID)
		}
	}
	if s.Subagent && s.Agent == agentapi.Claude {
		parent, ok := idx.Parent(s)
		if !ok {
			return s, Delivery{}, fmt.Errorf("parent session of %s is not live", s.ID)
		}
		sent, err := p.Send(ctx, env, parent, relayText(s, text), opts)
		return parent, sent, err
	}
	sent, err := p.Send(ctx, env, s, text, opts)
	return s, sent, err
}

// WaitOptions control WaitForReply.
type WaitOptions struct {
	Timeout  time.Duration
	Interval time.Duration
	// Sent is the message that was delivered; the reply is what follows it.
	Sent string
	// Since ignores matching user messages recorded before this time.
	Since time.Time
	// PriorMatches is SentMatches over the transcript read before sending, so
	// an earlier identical prompt is not mistaken for this delivery.
	PriorMatches int
}

// sentMatches returns the indexes of user messages that look like the
// delivered message: they contain its opening words, ignoring whitespace,
// because agents wrap or reflow the text (peer framing, relay instructions,
// tmux joining lines). Messages timestamped before since are skipped.
func sentMatches(msgs []Message, sent string, since time.Time) []int {
	needle := []rune(strings.Join(strings.Fields(sent), " "))
	if len(needle) > 80 {
		needle = needle[:80]
	}
	snippet := string(needle)
	var out []int
	for i, m := range msgs {
		if m.Role != "user" || (!m.Time.IsZero() && m.Time.Before(since)) {
			continue
		}
		if strings.Contains(strings.Join(strings.Fields(m.Text), " "), snippet) {
			out = append(out, i)
		}
	}
	return out
}

// SentMatches counts transcript messages that already look like sent; pass
// the pre-send count as WaitOptions.PriorMatches.
func SentMatches(msgs []Message, sent string, since time.Time) int {
	return len(sentMatches(msgs, sent, since))
}

// followSession finds target in idx. A Pi session started without the Context
// Drop extension is identified by its process until it writes a session file,
// then by that file, so its ID changes; it is followed by agent, PID, and
// process start time.
func followSession(idx Index, target Session) (Session, bool) {
	if s, err := idx.Resolve(target.ID); err == nil {
		return s, true
	}
	if target.PID <= 0 {
		return Session{}, false
	}
	for _, s := range idx.Sessions {
		if s.Agent == target.Agent && s.PID == target.PID && !s.Subagent && s.StartedAt.Equal(target.StartedAt) {
			return s, true
		}
	}
	return Session{}, false
}

// Unsettled reports whether s has an ID that will change: a Pi session started without the Context
// Drop extension is named by its process ("pid-…") until its first message makes it write a session file.
func Unsettled(s Session) bool {
	return s.Agent == agentapi.Pi && strings.HasPrefix(s.NativeID, "pid-")
}

// Settle returns s as it is once its ID is stable. A Pi session started
// without the Context Drop extension is identified by its process ("pid-…")
// until its first message makes it write a session file; Settle polls until
// that happens or timeout passes. Other sessions are returned unchanged.
func Settle(ctx context.Context, newEnv func() (*Env, error), providers []Provider, s Session, timeout, interval time.Duration) Session {
	if !Unsettled(s) {
		return s
	}
	if interval <= 0 {
		interval = 500 * time.Millisecond
	}
	p, err := ProviderFor(providers, s.Agent)
	if err != nil {
		return s
	}
	deadline := time.Now().Add(timeout)
	for {
		if env, err := newEnv(); err == nil {
			if next, ok := followSession(Discover(ctx, env, []Provider{p}), s); ok && !strings.HasPrefix(next.NativeID, "pid-") {
				return next
			}
		}
		if time.Now().After(deadline) {
			return s
		}
		select {
		case <-ctx.Done():
			return s
		case <-time.After(interval):
		}
	}
}

// WaitForReply polls until the delivered message appears in the transcript,
// the agent has answered it, and the agent is no longer working. It returns
// the message and everything after it. A message queued behind a running turn
// is not answered until that turn ends, so output from the earlier turn is
// never mistaken for the reply.
func WaitForReply(ctx context.Context, newEnv func() (*Env, error), providers []Provider, target Session, opts WaitOptions) ([]Message, Session, error) {
	if opts.Interval <= 0 {
		opts.Interval = 2 * time.Second
	}
	deadline := time.Now().Add(opts.Timeout)
	p, err := ProviderFor(providers, target.Agent)
	if err != nil {
		return nil, target, err
	}
	current := target
	stableCount, lastLen, lastAt := 0, -1, time.Time{}
	for {
		env, err := newEnv()
		if err != nil {
			return nil, current, err
		}
		idx := Discover(ctx, env, []Provider{p})
		next, ok := followSession(idx, target)
		if !ok {
			return nil, target, fmt.Errorf("%s is no longer live", target.ID)
		}
		current = next
		if msgs, err := TranscriptSince(ctx, env, p, current, opts.Since); err == nil {
			// A long transcript is read from its end, so its count can hold still while it grows.
			var at time.Time
			if len(msgs) > 0 {
				at = msgs[len(msgs)-1].Time
			}
			if len(msgs) == lastLen && at.Equal(lastAt) {
				stableCount++
			} else {
				stableCount, lastLen, lastAt = 0, len(msgs), at
			}
			if matches := sentMatches(msgs, opts.Sent, opts.Since); len(matches) > opts.PriorMatches {
				fresh := msgs[matches[len(matches)-1]:]
				replied := false
				for _, m := range fresh[1:] {
					replied = replied || m.Role == "assistant"
				}
				settled := current.Status == agentapi.StatusIdle || current.Status == agentapi.StatusBlocked ||
					(current.Status == agentapi.StatusUnknown && stableCount >= 3)
				if replied && settled {
					return fresh, current, nil
				}
			}
		}
		if opts.Timeout > 0 && time.Now().After(deadline) {
			return nil, current, fmt.Errorf("timed out after %s waiting for %s (status %s)", opts.Timeout, target.ID, current.Status)
		}
		select {
		case <-ctx.Done():
			return nil, current, ctx.Err()
		case <-time.After(opts.Interval):
		}
	}
}
