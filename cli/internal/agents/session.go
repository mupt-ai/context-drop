package agents

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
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
	Group string `json:"group,omitempty"`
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
	GroupError error     `json:"-"`
	Sessions   []Session `json:"sessions"`
	// Warnings lists providers that failed; discovery of the others continues.
	Warnings []string `json:"warnings,omitempty"`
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
