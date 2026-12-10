// Package pool is the org-wide agent pool: the types every machine, the
// server, and the CLI share, and the client the CLI uses to reach the server.
// The JSON shapes here are the versioned contract of `--json` output.
package pool

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Agent is one agent in the org: a main session, a subagent, or a workflow agent.
type Agent struct {
	ID      string `json:"id"` // "<machine>/<session>", e.g. "alex-mbp/cc-49901f7f"
	Machine string `json:"machine"`
	Kind    string `json:"kind"` // claude, codex, pi, opencode, muse, agy
	Role    string `json:"role"` // main, subagent, workflow
	// Parent is who started a subagent; Root is the main session it runs in.
	Parent        string    `json:"parent,omitempty"`
	Root          string    `json:"root,omitempty"`
	AgentType     string    `json:"agent_type,omitempty"`
	Status        string    `json:"status"` // working, idle, blocked, unknown, offline
	Cwd           string    `json:"cwd"`
	Name          string    `json:"name,omitempty"`
	Location      *Location `json:"location,omitempty"`
	LocationLabel string    `json:"location_label,omitempty"`
	StartedAt     string    `json:"started_at,omitempty"`
	LastActive    string    `json:"last_active,omitempty"`
}

// Roles.
const (
	RoleMain     = "main"
	RoleSubagent = "subagent"
	RoleWorkflow = "workflow"
)

// StatusOffline marks agents on a machine that is not connected.
const StatusOffline = "offline"

// Location is where an agent runs: a multiplexer pane, a desktop app, or a
// plain terminal. Exactly one of Mux, App, or Terminal is set.
type Location struct {
	Mux      string `json:"mux,omitempty"`
	Session  *Named `json:"session,omitempty"`
	Window   *Named `json:"window,omitempty"`
	Pane     *Named `json:"pane,omitempty"`
	App      string `json:"app,omitempty"` // claude, codex
	Terminal bool   `json:"terminal,omitempty"`
}

// Named is an ID plus the name people see.
type Named struct {
	ID    string `json:"id"`
	Label string `json:"label,omitempty"`
}

// Entry is one item of an agent's transcript.
type Entry struct {
	Type    string `json:"type"` // user, assistant, tool, compacted, recap, error
	Text    string `json:"text,omitempty"`
	Time    string `json:"time,omitempty"`
	From    string `json:"from,omitempty"`
	Name    string `json:"name,omitempty"`   // a tool entry's tool
	Input   string `json:"input,omitempty"`  // what the tool ran on, in one line
	Result  string `json:"result,omitempty"` // the start of the tool's output
	Failed  bool   `json:"failed,omitempty"` // the tool call failed
	Trigger string `json:"trigger,omitempty"`
	Summary string `json:"summary,omitempty"`
	// Earlier counts the tool calls just before this one that a read left out (ReadOptions.Tools), and
	// Since is when the first of them was made: when the run of calls began.
	Earlier int    `json:"earlier,omitempty"`
	Since   string `json:"since,omitempty"`
}

// ReadOptions narrow a read.
type ReadOptions struct {
	Last  int    `json:"last,omitempty"`  // only the last N messages, with the tool calls among and after them
	All   bool   `json:"all,omitempty"`   // every context run, not just the current one
	After string `json:"after,omitempty"` // only entries newer than this cursor
	Tools int    `json:"tools,omitempty"` // only the last N of each run of tool calls; see Entry.Earlier
}

// ReadResult is what `read` returns.
type ReadResult struct {
	Agent   Agent   `json:"agent"`
	Run     int     `json:"run"`
	Runs    int     `json:"runs"`
	Entries []Entry `json:"entries"`
	Cursor  string  `json:"cursor"`
}

// Selector picks agents. An ID wins; otherwise the set fields AND together,
// and All with no other field means every agent.
type Selector struct {
	ID      string `json:"id,omitempty"`
	All     bool   `json:"all,omitempty"`
	Machine string `json:"machine,omitempty"`
	Cwd     string `json:"cwd,omitempty"`
	Kind    string `json:"kind,omitempty"`
}

// IsZero reports whether the selector names nothing.
func (s Selector) IsZero() bool { return s == Selector{} }

// Matches reports whether an agent fits the selector's filters.
func (s Selector) Matches(a Agent) bool {
	if s.ID != "" {
		return a.ID == s.ID
	}
	if s.Machine != "" && a.Machine != s.Machine {
		return false
	}
	if s.Kind != "" && a.Kind != s.Kind {
		return false
	}
	if s.Cwd != "" && a.Cwd != s.Cwd && !strings.HasPrefix(a.Cwd, strings.TrimRight(s.Cwd, "/")+"/") {
		return false
	}
	return true
}

// SendRequest is the input of `send`.
type SendRequest struct {
	Target Selector `json:"target"`
	Text   string   `json:"text"`
	From   string   `json:"from,omitempty"`
	// Agent is the sending agent's session on the calling machine, if an agent sends.
	Agent string `json:"agent,omitempty"`
	// To sends to people through one of the org's extensions instead of to agents: on Slack,
	// "#channel", "@person", or "slack:CHANNEL/TS"; on Linear, "linear:ENG-123". Replies to the
	// sending agent's message come back to it as prompts.
	To string `json:"to,omitempty"`
	// Slack is the older name for To, still accepted from clients that predate extensions.
	Slack string `json:"slack,omitempty"`
}

// PeopleTarget returns where the request sends to people, or "" when it sends to agents.
func (r SendRequest) PeopleTarget() string {
	if r.To != "" {
		return r.To
	}
	return r.Slack
}

var scheme = regexp.MustCompile(`^[a-z][a-z0-9-]*:`)

// IsPeopleTarget reports whether a send target names people through an extension rather than an
// agent: "#channel", "@person", or "scheme:…" such as "slack:C1/TS" or "linear:ENG-123".
func IsPeopleTarget(t string) bool {
	return strings.HasPrefix(t, "#") || strings.HasPrefix(t, "@") || scheme.MatchString(t)
}

// SlackReadRequest pulls messages from a Slack conversation.
type SlackReadRequest struct {
	// Target is "#channel", "@person" (their DM with the app), a channel ID, or "slack:CHANNEL/TS" for a thread.
	Target string `json:"target"`
	Limit  int    `json:"limit,omitempty"`
	// Oldest keeps messages after this Slack timestamp.
	Oldest string `json:"oldest,omitempty"`
}

// SlackMessage is one message read from Slack.
type SlackMessage struct {
	TS       string `json:"ts"`
	User     string `json:"user,omitempty"`
	Name     string `json:"name,omitempty"`
	Bot      bool   `json:"bot,omitempty"`
	Text     string `json:"text"`
	ThreadTS string `json:"thread_ts,omitempty"`
	Replies  int    `json:"replies,omitempty"`
	// Ref is the message's thread as a send target, "slack:CHANNEL/TS".
	Ref string `json:"ref"`
}

// SlackReadResult is what a Slack read returns, oldest message first.
type SlackReadResult struct {
	Channel  string         `json:"channel"`
	Messages []SlackMessage `json:"messages"`
}

// SendResult is one target's outcome.
type SendResult struct {
	ID        string `json:"id"`
	Delivered bool   `json:"delivered"`
	Via       string `json:"via,omitempty"`
	// TS is the Slack timestamp of the posted message, for a send to Slack.
	TS string `json:"ts,omitempty"`
	// At is when an agent's machine delivered the message, in Unix milliseconds by its clock. A machine
	// that sets it answers "seen" calls, which say when the agent took the message in.
	At    int64  `json:"at,omitempty"`
	Error *Error `json:"error,omitempty"`
}

// SendResponse is what `send` returns.
type SendResponse struct {
	Results []SendResult `json:"results"`
}

// SentReport tells the org what one of this machine's agents sent to others on the same machine. Those
// messages are delivered here without passing through the server, so the CLI reports them afterwards
// for the console's Messages page. Only agents the machine shares with the org are reported.
type SentReport struct {
	// Agent is the sending agent's session on this machine, like cc-1234abcd.
	Agent string `json:"agent"`
	// Kind is "send", or "ask" for a question a copy of the other agent answered.
	Kind string `json:"kind"`
	Text string `json:"text"`
	// Answer is what an ask came back with.
	Answer string `json:"answer,omitempty"`
	// To is each agent it went to, by its session on this machine, and how that went.
	To []SendResult `json:"to"`
}

// Error is a command failure.
type Error struct {
	Code    string `json:"code"` // offline, not_found, ended, unsupported, timeout, ...
	Message string `json:"message"`
	// Approval comes with approval_required, when the caller asked for one (ApprovalAsk).
	Approval *Approval `json:"approval,omitempty"`
	// Mux and Pane come with a start_failed whose agent was opened but did not appear in time: where
	// it was opened, so the server can tell who asked for it if it shows up later.
	Mux  string `json:"mux,omitempty"`
	Pane string `json:"pane,omitempty"`
}

func (e *Error) Error() string { return e.Message }

// Errorf builds an Error.
func Errorf(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Frame is one message on a daemon's connection to the server.
//
//	daemon → server: {"type":"agents","agents":[…]}, {"type":"result","id":…,"output"|"error":…}
//	server → daemon: {"type":"call","id":…,"name":"read"|"send"|"ask"|"start"|"start_with"|"stop","input":…}
type Frame struct {
	Type   string          `json:"type"`
	Agents []Agent         `json:"agents,omitempty"`
	ID     string          `json:"id,omitempty"`
	Name   string          `json:"name,omitempty"`
	Input  json.RawMessage `json:"input,omitempty"`
	Output json.RawMessage `json:"output,omitempty"`
	Error  *Error          `json:"error,omitempty"`
}

// LocalRead is the input of a "read" call to a daemon.
type LocalRead struct {
	ID string `json:"id"` // the session part of the agent ID
	ReadOptions
	// Origin is who reads, which a persistent agent that is one person's lets read it only if it is them;
	// daemons ignore it.
	Origin *Origin `json:"origin,omitempty"`
}

// LocalSend is the input of a "send" call to a daemon.
type LocalSend struct {
	ID      string `json:"id"`
	Text    string `json:"text"`
	From    string `json:"from,omitempty"`
	ReplyTo string `json:"reply_to,omitempty"` // the sending agent's org ID
	// Origin is who sent it, which the daemon accepts or refuses; nil from a server that predates it.
	Origin *Origin `json:"origin,omitempty"`
	// Attachments are files a person's message came with, which a persistent agent's server fetches when the
	// agent takes the message in. The server alone sets them, from the extension that took the message.
	Attachments []Attachment `json:"attachments,omitempty"`
}

// Attachment is a file a person's message came with, as the extension that took the message names it: Source
// is the extension, and Ref says to it alone which file, in which message, through which install. It is
// not where the file is kept. Name, Type and Size are what the event said of it, for notes.
type Attachment struct {
	Source string `json:"source"`
	Ref    string `json:"ref"`
	Name   string `json:"name,omitempty"`
	Type   string `json:"type,omitempty"`
	Size   int64  `json:"size,omitempty"`
}

// LocalSeen is the input of a "seen" call: whether an agent has taken in messages delivered to it, which
// it has once they are in its transcript.
type LocalSeen struct {
	ID       string        `json:"id"`
	Messages []SeenMessage `json:"messages"`
}

// SeenMessage is one message delivered to an agent: its text as sent, and SendResult.At.
type SeenMessage struct {
	Text string `json:"text"`
	At   int64  `json:"at"`
}

// SeenResult says when the agent took in each message, in Unix milliseconds; 0 is not yet.
type SeenResult struct {
	At []int64 `json:"at"`
}

// AskWait is how long the server waits for a machine to answer an ask; the answer itself is given five
// minutes there.
const AskWait = 6 * time.Minute

// AskRequest is the input of `ask`: one question for one agent.
type AskRequest struct {
	ID       string `json:"id"`
	Question string `json:"question"`
	From     string `json:"from,omitempty"`
	// Agent is the asking agent's session on the calling machine, if an agent asks.
	Agent string `json:"agent,omitempty"`
}

// AskResult is the answer to an ask.
type AskResult struct {
	ID     string `json:"id"`
	Answer string `json:"answer"`
}

// LocalAsk is the input of an "ask" call to a daemon.
type LocalAsk struct {
	ID       string `json:"id"`
	Question string `json:"question"`
	From     string `json:"from,omitempty"`
	ReplyTo  string `json:"reply_to,omitempty"` // the asking agent's org ID
	// Origin is who asked, which the daemon accepts or refuses as it does a message.
	Origin *Origin `json:"origin,omitempty"`
	// WaitMS is how long whoever asked waits for the answer, in milliseconds: the machine stops working
	// on it then. Zero is as long as an ask may take.
	WaitMS int64 `json:"wait_ms,omitempty"`
}

var machineName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// AgentPrefix starts the name of the machine each persistent agent runs on: one the server hosts itself,
// so no computer can join under such a name.
const AgentPrefix = "agent-"

// IsAgentMachine reports whether a machine name is one the server keeps for a persistent agent.
func IsAgentMachine(name string) bool { return strings.HasPrefix(name, AgentPrefix) }

// Address is what an agent is listed as, for people and agents to reach it by: a persistent agent's name
// (agent-ops), which stands for the one that has the name now, or else its ID.
func (a Agent) Address() string {
	if IsAgentAddress(a.Machine) && a.Role == RoleMain {
		return a.Machine
	}
	return a.ID
}

// IsAgentAddress reports whether an address is a persistent agent's name, agent-<name>, which stands for the one
// persistent agent that has the name now.
func IsAgentAddress(address string) bool { return IsAgentMachine(address) && ValidMachineName(address) }

// ValidMachineName reports whether name can name a machine.
func ValidMachineName(name string) bool { return machineName.MatchString(name) }

// MachineName turns a hostname into a valid machine name: "Alexs-MBP.local" → "alexs-mbp".
func MachineName(host string) string {
	host, _, _ = strings.Cut(strings.ToLower(host), ".")
	var b strings.Builder
	for _, r := range host {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	name := strings.Trim(b.String(), "-")
	if len(name) > 63 {
		name = strings.TrimRight(name[:63], "-")
	}
	if name == "" {
		name = "machine"
	}
	return name
}

var sessionID = regexp.MustCompile(`^[a-z]{2}-[0-9a-f]{8}$`)

// ValidSessionID reports whether id is a canonical local agent ID.
func ValidSessionID(id string) bool { return sessionID.MatchString(id) }

// SplitID splits "<machine>/<session>". ok is false for anything else, so a
// local ID or native ID is never mistaken for an org one.
func SplitID(id string) (machine, session string, ok bool) {
	machine, session, found := strings.Cut(id, "/")
	if !found || !ValidMachineName(machine) || !ValidSessionID(session) {
		return "", "", false
	}
	return machine, session, true
}
