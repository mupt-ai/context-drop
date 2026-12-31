// Package hireapi is what `cdrop hire` and the console send the server about hires, and what it answers:
// a hire's settings and status, the credentials it thinks with, and the models there are to choose.
package hireapi

import (
	"regexp"
	"time"

	"contextdrop.dev/context-drop/core/agentapi"
)

// TriggerRule matches all its fields. Alternative rules are ORed.
type TriggerRule map[string]string

// Settings is what a hire is made with, or changed by. On a change, a field left out keeps
// what it was.
type Settings struct {
	SenderPlan bool      `json:"sender_plan,omitempty"`
	UsePlan    string    `json:"use_plan,omitempty"`
	PlanAt     time.Time `json:"plan_at,omitzero"`
	Name       string    `json:"name"`

	// Key is a key of its own for the model, sealed once tried. Without one, a new agent thinks with saved
	// credentials (see credentials.go), or else the server's model. KeySaved puts one that has a key of its own,
	// or the server's model, on saved credentials: the provider's named, or the first there is.
	Key      string `json:"key,omitempty"`
	KeySaved bool   `json:"key_saved,omitempty"`
	Model
	// Machines are the machines whose agents it reads and messages: ["*"] for every one, or their names.
	Machines []string `json:"machines"`
	// Channels are the channels it posts in and reads, by ID, or ["*"] for every one; "none"
	// alone takes them all away. ChannelNames are how they were given, to show.
	Channels     []string `json:"channels,omitempty"`
	ChannelNames []string `json:"channel_names,omitempty"`
	Repos        []string `json:"repos,omitempty"`
	// Rules and switches are keyed by extension/event. Accounts are keyed by extension.
	TriggerRules    map[string][]TriggerRule `json:"trigger_rules,omitempty"`
	TriggerAccounts map[string]string        `json:"trigger_accounts,omitempty"`
	TriggerRevision string                   `json:"trigger_revision,omitempty"`
	TriggerChanges  map[string]bool          `json:"trigger_changes,omitempty"`
	// Allow gives tools back, and Deny takes them away.
	Allow []string `json:"allow,omitempty"`
	Deny  []string `json:"deny,omitempty"`
	// Prompt is what it is told to do and be, added to its system prompt: empty takes it away, and left out
	// keeps what it was.
	Prompt *string `json:"prompt,omitempty"`
	// Front makes it the org's hire that takes what people say to the app, or stops it being that.
	Front *bool `json:"front,omitempty"`
	// Console enables or disables console direct messages for this hire (default true).
	Console *bool `json:"console,omitempty"`
	// E2BKey is the org's own E2B key for its computer, where the server has no account of its own.
	// E2BSaved moves its computer to the saved E2B key, from a key of its own or the server's account.
	E2BKey   string `json:"e2b_key,omitempty"`
	E2BSaved bool   `json:"e2b_saved,omitempty"`
	// E2BServer requests the server's account at creation even when the org has a saved key.
	E2BServer bool `json:"e2b_server,omitempty"`
}

// MaxPrompt is the most characters a hire's prompt may have.
const MaxPrompt = 20000

var hireName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,40}$`)

// ValidName reports whether name can be a hire's.
func ValidName(name string) bool { return hireName.MatchString(name) }

// None, as the only channel, gives a hire no channels.
const None = "none"

// All, in a list of machines or channels, is every one.
const All = "*"

// StatusApp is an app created for a hire at a connected source that still needs
// approval or installation at the provider.
type StatusApp struct {
	Kind       string `json:"kind"`
	Title      string `json:"title,omitempty"`
	Name       string `json:"name"`
	InstallURL string `json:"install_url,omitempty"`
}

// Status is a hire as `hire list` shows it.
type Status struct {
	SenderPlan bool     `json:"sender_plan,omitempty"`
	Name       string   `json:"name"`
	Names      []string `json:"names,omitempty"`
	// Agent is its full ID in the org, and Running whether a server has it up now. ByName is set for one made
	// before each had a session of its own: a machine that lets its machine (agent-NAME) start agents lets it in.
	Agent   string `json:"agent"`
	ByName  bool   `json:"by_name,omitempty"`
	Running bool   `json:"running"`
	Model
	// OwnKey is set when it has what it thinks with from the org and not the server: a key of its own, or saved
	// credentials. KeyFrom is whose saved credentials those are: "org",
	// or a person's name; empty for a key of its own.
	OwnKey  bool   `json:"own_key"`
	KeyFrom string `json:"key_from,omitempty"`
	// Machines are the machines it reads and messages agents on: "*" for every one.
	Machines []string `json:"machines"`
	// Channels are the channels it was given, as they were given.
	Channels []string `json:"channels"`
	Repos    []string `json:"repos,omitempty"`
	Tools    []string `json:"tools"`
	// Rules and switches are keyed by extension/event. Accounts are keyed by extension.
	TriggerRules    map[string][]TriggerRule `json:"trigger_rules,omitempty"`
	TriggerAccounts map[string]string        `json:"trigger_accounts,omitempty"`
	TriggerRevision string                   `json:"trigger_revision,omitempty"`
	Triggers        map[string]bool          `json:"triggers,omitempty"`
	Denied          []string                 `json:"denied"`
	Prompt          string                   `json:"prompt,omitempty"`
	Front           bool                     `json:"front"`
	Console         bool                     `json:"console"`
	// Sandbox is set when it has a computer of its own.
	// OwnE2B is set when it is on an E2B key the org brought, and E2BFrom whose saved key that is, as KeyFrom.
	Sandbox bool   `json:"sandbox"`
	OwnE2B  bool   `json:"own_e2b"`
	E2BFrom string `json:"e2b_from,omitempty"`
	// Waiting counts the messages it has not finished with, Failed is why the last message failed.
	Waiting int         `json:"waiting"`
	Failed  string      `json:"failed,omitempty"`
	By      string      `json:"by,omitempty"`
	At      time.Time   `json:"at,omitzero"`
	Apps    []StatusApp `json:"apps,omitempty"`
}

// List is what `hire list` returns.
type List struct {
	RetiredID string `json:"retired_id,omitempty"` // Only for start-here --off by a former alias.
	// ServerModel is whether it has a model for orgs that bring no key, and ServerSandbox an E2B account for orgs that bring none.
	ServerModel   bool     `json:"server_model"`
	ServerSandbox bool     `json:"server_sandbox"`
	Agents        []Status `json:"agents"`
}

// Machine is the machine a hire runs on, which the server hosts, and the name people and agents
// address it by: agent-<name>. Its full ID, the machine and its session, is that one agent's alone.
func Machine(name string) string { return agentapi.AgentPrefix + name }

// Tools are the core tools a hire can be given. Its model has them by these names, but for the ones that start with
// SendsTo: it has one tool, send, for all the destinations it was given. Extension tools are added dynamically from
// the org server's extension registry, and so are the destinations an extension reaches.
var Tools = []string{"members", "list_machines", "read_agent", SendsTo + SendAgents, SendsTo + SendPeople, "reply", "ask_agent",
	"start_agent", "stop_agent", "request_machine_access", "peek_pane", "send_keys", "list_sessions", "agent_messages", "list_mods", "call_mod", "bash", "read", "write", "edit"}

// SendsTo starts the name of each grant to send somewhere: to the org's agents, its people, or the places one of its
// extensions reaches, by the extension's name.
const (
	SendsTo    = "send_to_"
	SendAgents = "agents"
	SendPeople = "people"
)

// AppRequest is `hire app`: give a hire an app of its own where people message it, or take its apps away.
type AppRequest struct {
	Name string `json:"name"`
	// On names one place the org's people message agents, by its extension's name; empty is every one.
	On     string `json:"on,omitempty"`
	Remove bool   `json:"remove,omitempty"`
}

// HireApp is one place people message a hire, as `hire app` leaves it: the app the hire has there, if any.
type HireApp struct {
	Kind  string `json:"kind"`
	Title string `json:"title,omitempty"`
	// Name is the app's, empty where the hire has none. Made and Removed say what this call did to it.
	Name    string `json:"name,omitempty"`
	Made    bool   `json:"made,omitempty"`
	Removed bool   `json:"removed,omitempty"`
	// InstallURL is where a person approves an app that is not installed, or lacks what it now asks for.
	InstallURL string `json:"install_url,omitempty"`
	// Setup is the command that lets the org make apps here, where it can't yet, and Failed why this place
	// did not do what was asked.
	Setup  string `json:"setup,omitempty"`
	Failed string `json:"failed,omitempty"`
}

// RenameRequest is `hire rename`: Agent, when given, is the full ID the caller knows the hire by.
type RenameRequest struct {
	Name    string `json:"name"`
	NewName string `json:"new_name"`
	Agent   string `json:"agent,omitempty"`
}
