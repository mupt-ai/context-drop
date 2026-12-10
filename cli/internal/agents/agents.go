// Package agents discovers live coding-agent sessions (Claude Code, Codex, Pi,
// OpenCode, Muse Code, and Antigravity CLI) on this machine, gives each a deterministic ID, reads
// their transcripts, and delivers messages to them through each agent's own
// channel.
package agents

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Agent kinds.
const (
	Claude   = "claude"
	Codex    = "codex"
	Pi       = "pi"
	OpenCode = "opencode"
	Muse     = "muse"
	// Antigravity is Antigravity CLI, named for the `agy` command it runs as.
	Antigravity = "agy"
)

// Kinds lists every supported agent kind in display order.
var Kinds = []string{Claude, Codex, Pi, OpenCode, Muse, Antigravity}

var idPrefix = map[string]string{Claude: "cc", Codex: "cx", Pi: "pi", OpenCode: "oc", Muse: "mu", Antigravity: "ag"}

// KindOf returns the kind of agent a session ID belongs to, from its prefix ("cc-…" is claude), or
// "" when the prefix is not one of them.
func KindOf(session string) string {
	prefix, _, _ := strings.Cut(session, "-")
	for kind, p := range idPrefix {
		if p == prefix {
			return kind
		}
	}
	return ""
}

// Status values. Unknown means the agent's state could not be determined.
const (
	StatusIdle    = "idle"
	StatusWorking = "working"
	StatusBlocked = "blocked"
	StatusUnknown = "unknown"
)

// Session is one live agent session or subagent.
type Session struct {
	// ID is deterministic: the same agent session always gets the same ID.
	ID       string `json:"id"`
	Agent    string `json:"agent"`
	NativeID string `json:"native_id"`
	// ParentID and ParentNativeID are set for subagents.
	ParentID       string    `json:"parent_id,omitempty"`
	ParentNativeID string    `json:"parent_native_id,omitempty"`
	Subagent       bool      `json:"subagent"`
	Name           string    `json:"name,omitempty"`
	Title          string    `json:"title,omitempty"`
	Cwd            string    `json:"cwd,omitempty"`
	PID            int       `json:"pid,omitempty"`
	TTY            string    `json:"tty,omitempty"`
	Status         string    `json:"status"`
	StartedAt      time.Time `json:"started_at,omitempty"`
	UpdatedAt      time.Time `json:"updated_at,omitempty"`
	Transcript     string    `json:"transcript,omitempty"`
	// Delivery names the channel `send` will use.
	Delivery string `json:"delivery"`
	// App is the app running the session in place of a terminal: the agent's
	// own desktop app (claude-desktop, codex-desktop) or one that hosts agents
	// (conductor, t3-code, an editor); empty for terminal sessions.
	App string `json:"app,omitempty"`
	// Location is the tmux, herdr, or rex pane the agent runs in, when known.
	Location *Location `json:"location,omitempty"`
	// HostThread is the T3 Code thread the session belongs to, when Context
	// Drop started it there. Such a session stays listed, idle and with no
	// PID, after T3 Code ends its process: a message wakes it through the app.
	HostThread string `json:"host_thread,omitempty"`

	// internal routing details, not part of the public JSON.
	socket string
	// daemonPID is the shared background server hosting this session (such as
	// Codex's --managed-daemon) when PID points to the interactive TUI client.
	daemonPID int
	// derivedName marks a Name its user did not give it: one the agent's program made up from its
	// directory, or one Context Drop gave it for what it is doing (see Namer), which it may change.
	derivedName bool
}

// Message is one transcript entry: a prompt, a reply, (role "tool") one tool call, or (role "compacted")
// the point where the conversation was compacted, with the summary that replaced what came before as Text.
type Message struct {
	Role string    `json:"role"`
	Text string    `json:"text"`
	Time time.Time `json:"time,omitempty"`
	Tool *Tool     `json:"tool,omitempty"`
	// Trigger is what compacted the conversation: "auto" or "manual".
	Trigger string `json:"trigger,omitempty"`
}

// KeepLast keeps the last n items that counts reports true for, with every item among and after them,
// so the last n messages of a transcript keep the tool calls between them and the ones in progress.
// n <= 0 keeps everything.
func KeepLast[T any](items []T, n int, counts func(T) bool) []T {
	if n <= 0 {
		return items
	}
	for i := len(items) - 1; i >= 0; i-- {
		if counts(items[i]) {
			if n--; n == 0 {
				return items[i:]
			}
		}
	}
	return items
}

// IsMessage reports whether m is a prompt or reply rather than a tool call or a compaction.
func IsMessage(m Message) bool { return m.Role != "tool" && m.Role != "compacted" }

// SendOptions control message delivery.
type SendOptions struct {
	// From names a sender that is not an agent, such as a person or a machine.
	From string
	// ReplyTo is the ID of the agent that sent the message, where the
	// recipient sends its answer.
	ReplyTo string
}

// senderLine opens a message with who sent it, so an agent of any kind knows
// the message is not from its user and where to answer. It says a reply is only
// for something to say: agents told how to reply answered every message, even
// an acknowledgement, and each answer can cost the other agent a turn.
func senderLine(opts SendOptions) string {
	switch {
	case strings.TrimSpace(opts.ReplyTo) != "":
		return fmt.Sprintf("[context-drop] Agent %s, not your user. Reply only if you have something it needs (an answer, a result, a question), "+
			"not to acknowledge: cdrop send %s \"...\"", opts.ReplyTo, opts.ReplyTo)
	case strings.TrimSpace(opts.From) != "":
		return fmt.Sprintf("[context-drop] From %s.", strings.TrimSpace(opts.From))
	}
	return ""
}

// Provider adapts one agent kind.
type Provider interface {
	Kind() string
	Discover(ctx context.Context, env *Env) ([]Session, error)
	Transcript(ctx context.Context, env *Env, s Session) ([]Message, error)
	Send(ctx context.Context, env *Env, s Session, text string, opts SendOptions) error
}

// MakeID derives the stable short ID for an agent session.
func MakeID(agent, nativeID string) string {
	sum := sha256.Sum256([]byte(agent + ":" + nativeID))
	prefix := idPrefix[agent]
	if prefix == "" {
		prefix = "xx"
	}
	return prefix + "-" + hex.EncodeToString(sum[:])[:8]
}

func subagentNativeID(parent, child string) string { return parent + "/" + child }

// Index is the result of one discovery pass.
type Index struct {
	Sessions []Session `json:"sessions"`
	// Warnings lists providers that failed; discovery of the others continues.
	Warnings []string `json:"warnings,omitempty"`
}

// Providers returns every built-in provider.
func Providers() []Provider {
	return []Provider{claudeProvider{}, codexProvider{}, piProvider{}, openCodeProvider{}, museProvider{}, antigravityProvider{}}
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
			s.ID = MakeID(s.Agent, s.NativeID)
		}
		if s.Status == "" {
			s.Status = StatusUnknown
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
// pane. A run a launcher starts in turn (Muse Code's) is known by the directory on its command line;
// one that hides its command line (Pi's) only by its parent.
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
	if !isCLI(parent.Command) {
		return false
	}
	_, launcher := LauncherKind(parent.Command)
	return !launcher
}

// isCLI reports whether a command line is Context Drop's CLI. An install from before the rename may
// still be run as context-drop.
func isCLI(command string) bool {
	base := commandBase(command)
	return base == "cdrop" || base == "context-drop"
}

// CLICommands are the CLI's own commands, by name: the words that, after `cdrop`, are never a program
// to start an agent through. The CLI's tests hold this to the commands it has.
var CLICommands = []string{
	"setup", "list", "ls", "read", "peek", "keys", "ask", "send", "start", "stop", "reply", "upload", "share", "unshare", "invite", "web",
	"machines", "join", "init", "daemon", "leave", "github", "linear", "slack", "extension", "ext", "extensions", "deploy", "mods", "call", "update",
	"style", "agent", "uninstall", "version", "mcp", "briefing", "help", "completion",
}

// LauncherKind reports whether command is the CLI starting an agent in its own terminal, and which
// kind: `cdrop claude ...`, or through another program, `cdrop dari claude ...` (the program, then the
// kind). Such a command follows itself, so the agent it starts is shared.
func LauncherKind(command string) (kind string, ok bool) {
	words := strings.Fields(command)
	if len(words) < 2 || !isCLI(command) {
		return "", false
	}
	if slices.Contains(Kinds, words[1]) {
		return words[1], true
	}
	if len(words) > 2 && slices.Contains(Kinds, words[2]) && !strings.HasPrefix(words[1], "-") && !slices.Contains(CLICommands, words[1]) {
		return words[2], true
	}
	return "", false
}

// sortSessions orders top-level sessions by agent then native ID, with each
// session's subagents directly after it.
func sortSessions(sessions []Session) {
	rank := map[string]int{}
	for i, k := range Kinds {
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

// ErrNotFound reports a target that matches no live session.
var ErrNotFound = errors.New("no live session matches")

// Resolve finds exactly one session by ID, native ID, native-ID prefix, or name.
func (idx Index) Resolve(target string) (Session, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return Session{}, fmt.Errorf("target is required")
	}
	matchers := []func(Session) bool{
		func(s Session) bool { return s.ID == target },
		func(s Session) bool { return s.NativeID == target },
		func(s Session) bool { return strings.HasPrefix(s.ID, target) },
		func(s Session) bool {
			return strings.HasPrefix(s.NativeID, target) || strings.HasPrefix(lastSegment(s.NativeID), target)
		},
		func(s Session) bool { return s.Name != "" && strings.EqualFold(s.Name, target) },
	}
	for _, match := range matchers {
		var found []Session
		for _, s := range idx.Sessions {
			if match(s) {
				found = append(found, s)
			}
		}
		switch len(found) {
		case 0:
			continue
		case 1:
			return found[0], nil
		default:
			ids := make([]string, len(found))
			for i, s := range found {
				ids[i] = s.ID
			}
			return Session{}, fmt.Errorf("%q is ambiguous: %s", target, strings.Join(ids, ", "))
		}
	}
	return Session{}, fmt.Errorf("%w %q; run `cdrop list`", ErrNotFound, target)
}

// Parent returns the parent of a subagent.
func (idx Index) Parent(s Session) (Session, bool) {
	for _, p := range idx.Sessions {
		if p.ID == s.ParentID {
			return p, true
		}
	}
	return Session{}, false
}

func lastSegment(id string) string {
	if i := strings.LastIndex(id, "/"); i >= 0 {
		return id[i+1:]
	}
	return id
}

// ProviderFor returns the provider for an agent kind.
func ProviderFor(providers []Provider, kind string) (Provider, error) {
	for _, p := range providers {
		if p.Kind() == kind {
			return p, nil
		}
	}
	return nil, fmt.Errorf("unsupported agent %q", kind)
}

// relayText wraps a message for a subagent that can only be reached through its parent.
func relayText(s Session, text, how string) string {
	label := s.Name
	if label == "" {
		label = lastSegment(s.NativeID)
	}
	return fmt.Sprintf("[context-drop relay] The following message is for your subagent %q (id %s). %s Do not act on it yourself.\n\n%s",
		label, lastSegment(s.NativeID), how, text)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if max > 0 && len([]rune(s)) > max {
		r := []rune(s)
		return string(r[:max-1]) + "…"
	}
	return s
}

// Send delivers text to s and returns the session that received it. Claude
// Code subagents have no inbox of their own, so their message goes to
// the parent session with instructions to forward it.
func Send(ctx context.Context, env *Env, providers []Provider, idx Index, s Session, text string, opts SendOptions) (Session, error) {
	if strings.TrimSpace(text) == "" {
		return s, fmt.Errorf("message is empty")
	}
	p, err := ProviderFor(providers, s.Agent)
	if err != nil {
		return s, err
	}
	if line := senderLine(opts); line != "" {
		text = line + "\n\n" + text
	}
	if asleep(s) {
		return s, sendT3(ctx, env, s, text)
	}
	if s.Subagent && s.Agent == Claude {
		parent, ok := idx.Parent(s)
		if !ok {
			return s, fmt.Errorf("parent session of %s is not live", s.ID)
		}
		how := "Forward it to that subagent."
		if s.Agent == Claude {
			how = fmt.Sprintf("Forward it to that subagent with the SendMessage tool (to: %q).", lastSegment(s.NativeID))
		}
		return parent, p.Send(ctx, env, parent, relayText(s, text, how), opts)
	}
	return s, p.Send(ctx, env, s, text, opts)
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
	return s.Agent == Pi && strings.HasPrefix(s.NativeID, "pid-")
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
	stableCount, lastLen := 0, -1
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
		if msgs, err := p.Transcript(ctx, env, current); err == nil {
			if len(msgs) == lastLen {
				stableCount++
			} else {
				stableCount, lastLen = 0, len(msgs)
			}
			if matches := sentMatches(msgs, opts.Sent, opts.Since); len(matches) > opts.PriorMatches {
				fresh := msgs[matches[len(matches)-1]:]
				replied := false
				for _, m := range fresh[1:] {
					replied = replied || m.Role == "assistant"
				}
				settled := current.Status == StatusIdle || current.Status == StatusBlocked ||
					(current.Status == StatusUnknown && stableCount >= 3)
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
