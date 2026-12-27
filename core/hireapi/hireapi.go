// Package hireapi is what `cdrop hire` and the console send the server about hires, and what it answers:
// a hire's settings and status, the credentials it thinks with, and the models there are to choose.
package hireapi

import (
	"regexp"
	"time"

	"contextdrop.dev/context-drop/core/pool"
)

// Settings is what a hire is made with, or changed by. On a change, a field left out keeps
// what it was.
type Settings struct {
	SenderPlan  bool      `json:"sender_plan,omitempty"`
	UsePlan     string    `json:"use_plan,omitempty"`
	PlanAt      time.Time `json:"plan_at,omitzero"`
	SharedPayer string    `json:"-"` // set only by the authenticated console edit handler
	Name        string    `json:"name"`

	// Key is a key of its own for the model, sealed once tried. Without one, a new agent thinks with saved
	// credentials (see credentials.go), or else the server's model. KeySaved puts one that has a key of its own,
	// or the server's model, on saved credentials: the provider's named, or the first there is.
	Key      string `json:"key,omitempty"`
	KeySaved bool   `json:"key_saved,omitempty"`
	Model
	// Machines are the machines whose agents it reads and messages: ["*"] for every one, ["mine"] for
	// its person's, or their names.
	Machines []string `json:"machines"`
	// People is who it messages directly and who messages it: "owner" or "org".
	People string `json:"people,omitempty"`
	// Channels are the Slack channels it posts in and reads, by ID, or ["*"] for every one; "none"
	// alone takes them all away. ChannelNames are how they were given, to show.
	Channels     []string `json:"channels,omitempty"`
	ChannelNames []string `json:"channel_names,omitempty"`
	Repos        []string `json:"repos,omitempty"`
	// Allow gives tools back, and Deny takes them away.
	Allow []string `json:"allow,omitempty"`
	Deny  []string `json:"deny,omitempty"`
	// Prompt is what it is told to do and be, added to its system prompt: empty takes it away, and left out
	// keeps what it was.
	Prompt *string `json:"prompt,omitempty"`
	// Front makes it the org's hire that takes what people say to the app, or stops it being that.
	Front *bool `json:"front,omitempty"`
	// E2BKey is the org's own E2B key for its computer, where the server has no account of its own.
	// E2BSaved moves its computer to the saved E2B key, from a key of its own or the server's account.
	E2BKey   string `json:"e2b_key,omitempty"`
	E2BSaved bool   `json:"e2b_saved,omitempty"`
}

// MaxPrompt is the most characters a hire's prompt may have.
const MaxPrompt = 20000

var hireName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,40}$`)

// ValidName reports whether name can be a hire's.
func ValidName(name string) bool { return hireName.MatchString(name) }

// None, as the only channel, gives a hire no channels.
const None = "none"

// Who a hire may message among people, and who may message it.
const (
	// PeopleOwner is the person it works for, and nobody else.
	PeopleOwner = "owner"
	// PeopleOrg is anyone in the org.
	PeopleOrg = "org"
)

// All, in a list of machines or channels, is every one.
const All = "*"

// Permissions are independent of the model and of the machine allowlist.
// Only a hire made for one person before permissions were kept speaks as its creator or receives their DMs.
type Permissions struct {
	CreatorEdits    bool `json:"creator_edits"`
	PrivateHistory  bool `json:"private_history"`
	MemberConsole   bool `json:"member_console"`
	DelegateCreator bool `json:"delegate_creator"`
	CreatorDM       bool `json:"creator_dm"`
	OrgKeys         bool `json:"org_keys"`
}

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
	Permissions
	Owner string `json:"owner,omitempty"`
	Model
	// OwnKey is set when it has what it thinks with from the org and not the server: a key of its own, or saved
	// credentials. KeyFrom is whose saved credentials those are: "org",
	// or a person's name; empty for a key of its own.
	OwnKey  bool   `json:"own_key"`
	KeyFrom string `json:"key_from,omitempty"`
	// Machines are the machines it reads and messages agents on: "*" for every one, "mine" for its
	// person's.
	Machines []string `json:"machines"`
	People   string   `json:"people"`
	// Channels are the channels it was given, as they were given.
	Channels []string `json:"channels"`
	Repos    []string `json:"repos,omitempty"`
	Tools    []string `json:"tools"`
	Denied   []string `json:"denied"`
	Prompt   string   `json:"prompt,omitempty"`
	Front    bool     `json:"front"`
	// Sandbox is set when it has a computer of its own.
	// OwnE2B is set when it is on an E2B key the org brought, and E2BFrom whose saved key that is, as KeyFrom.
	Sandbox bool   `json:"sandbox"`
	OwnE2B  bool   `json:"own_e2b"`
	E2BFrom string `json:"e2b_from,omitempty"`
	// Waiting counts the messages it has not finished with, and Failed is why its model could not answer
	// the last one, if it could not.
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
func Machine(name string) string { return pool.AgentPrefix + name }

// Tools are the core tools a hire can do, by the names its model calls them.
// Extension tools are added dynamically from the org server's extension registry.
var Tools = []string{"list_agents", "list_people", "list_machines", "read_agent", "message_agent", "ask_agent",
	"start_agent", "stop_agent", "request_machine_access", "peek_pane", "send_keys", "list_sessions", "agent_messages", "message_app", "list_mods", "call_mod", "bash", "read", "write", "edit"}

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

// KeyInfo is an API key as it is listed: never its secret.
type KeyInfo struct {
	ID    string    `json:"id"`
	Label string    `json:"label"`
	By    string    `json:"by,omitempty"`
	At    time.Time `json:"at"`
	// Tools is always true. The console labels a key without it reply only (web/hires.js); drop the two together.
	Tools bool `json:"tools"`
	// Key is the key itself, only in the answer to making it.
	Key string `json:"key,omitempty"`
}

// RenameRequest is `hire rename`: Agent, when given, is the full ID the caller knows the hire by.
type RenameRequest struct {
	Name    string `json:"name"`
	NewName string `json:"new_name"`
	Agent   string `json:"agent,omitempty"`
}
