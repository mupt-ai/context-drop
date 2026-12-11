// Package extensions connects an org to the places its people already talk, such as Slack and Linear.
//
// An extension owns a kind of send target ("#deploys", "linear:ENG-123"), posts to it for agents, and
// pushes people's replies back to the agents that are waiting on them. The org server hosts every
// extension through Host; each extension lives in its own package under this one.
package extensions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/pool"
)

// Extension is one place people talk.
type Extension interface {
	// Name is the extension's name, its URL prefix, and the capability a mod needs to use it.
	Name() string
	// Owns reports whether a send target belongs to this extension.
	Owns(target string) bool
	// Register adds the extension's routes and loads its saved state.
	Register(mux *http.ServeMux, h Host) error
	// Send posts a message for people. from is the name to post under: the sending agent's name, or
	// who sent it. replyTo is the sending agent's org ID, or empty when no agent sent it (a mod, or a
	// person at a terminal); replies to an agent's message are routed back to it.
	Send(ctx context.Context, c Caller, target, text, from, replyTo string) (pool.SendResult, *pool.Error)
}

// Capable is an extension that declares the mod capabilities it accepts at deploy time.
type Capable interface {
	Capabilities() []string
}

// MethodHandler is an extension that handles generic extension method calls routed via
// POST /v1/{org}/ext/{name}/{method}. It returns false when method is unknown.
type MethodHandler interface {
	HandleMethod(w http.ResponseWriter, r *http.Request, c Caller, method string) bool
}

// Publisher is an extension that services outside the org call, such as the webhooks its provider
// delivers. On a server with no public endpoint of its own (one on a tailnet, with only Funnel open to
// the internet), the routes Public adds are the only ones the internet reaches: every route an
// extension registers is private unless Public adds it.
type Publisher interface {
	// Public adds the routes outside services call to mux. Register adds them by calling it, so each is
	// declared once. It adds none when Register failed, since they would run on state never loaded.
	Public(mux *http.ServeMux)
}

// Summarizer is an extension that can say how an org is connected to it, for the dashboard.
type Summarizer interface {
	Summary(ctx context.Context, org string) Summary
}

// Disconnecter is an extension the server can disconnect an org from on its own say: for an owner in
// the console, or when the org is deleted. It reports whether the org was connected.
type Disconnecter interface {
	Disconnect(ctx context.Context, org string) (bool, error)
}

// Connecter is an extension an owner connects from the dashboard in one click: the server sends them
// to the provider's consent screen, and the provider sends them back to the extension's OAuth callback,
// which passes the request to Host.HandOff before anything else.
type Connecter interface {
	// ConnectURL is where the owner approves connecting the org, carrying state; ok is false when the
	// org can't be connected this way just now, such as on a server with no app at the provider.
	ConnectURL(org, state string) (link string, ok bool)
	// FinishConnect trades the code the provider sent back for the org's connection, which by, a
	// person, made. An error that wraps ErrTaken means another org has the workspace.
	FinishConnect(r *http.Request, org, by, code string) error
}

// ItemConnecter is an extension that connects one thing it keeps for the org, such as a persistent agent, to
// a provider the same way: from the dashboard, by whoever may change the thing, who approves at the provider.
type ItemConnecter interface {
	// ConnectItem is where c approves connecting item, carrying state; it fails with a *pool.Error when c may
	// not, or the item can't be connected just now.
	ConnectItem(ctx context.Context, c WebCaller, item, state string) (link string, err error)
	// FinishItem trades the code the provider sent back for item's connection, once it has checked c may
	// still make it. It returns what the dashboard is told: "" when it worked, else a short reason, one of
	// the Item reasons below or the extension's own.
	FinishItem(r *http.Request, c WebCaller, item, state, code string) (refused string)
	// ItemPage is the dashboard's address of item, such as "persistent/ops/model".
	ItemPage(item string) string
}

// What FinishItem can refuse with, besides a reason of the extension's own.
const (
	ItemForbidden = "forbidden" // c may no longer change it
	ItemExpired   = "expired"   // the connection was started again since, or the item is gone
	ItemFailed    = "failed"
)

// Former is an extension an owner sets up from the dashboard by filling in a form, where a click is not
// enough: what Summary.Form asks for comes back as values, by field name. by is the person.
type Former interface {
	SetupForm(ctx context.Context, org, by string, values map[string]string) error
}

// Iconer is an extension whose apps an owner gives a new icon from the console: the org's own app
// (Summary.IconApp), or an agent's (App.ID), by its ID. The picture goes to the provider and is not kept.
// An error with the code "refused" means the provider would not take it from the server, and the icon
// is changed on the app's page there (Summary.Link, App.SettingsURL) instead.
type Iconer interface {
	SetIcon(ctx context.Context, org, app string, image []byte) error
}

// AgentIconer is an Iconer that changes the icon of one agent's own app alone: app must be agent's (its ID)
// when the provider is asked, or the error has the code "not_found".
type AgentIconer interface {
	SetAgentIcon(ctx context.Context, org, agent, app string, image []byte) error
}

// Source is an extension a persistent agent hears people through and answers them on, such as Slack. It
// gives the agent an app of its own there, something people reach the one agent through apart from the
// org's own app, and knows the places the agent can be given by the names people call them.
type Source interface {
	// Apps are the apps an agent has here, and whether the org can make it one.
	Apps(ctx context.Context, org, agent string) AgentSource
	// AddApp makes the agent an app called name, for by, a person.
	AddApp(ctx context.Context, org, by, agent, name string) (App, error)
	// RemoveApp deletes the agent's app called name, and RemoveApps every app the agent has here.
	RemoveApp(ctx context.Context, org, agent, name string) error
	RemoveApps(ctx context.Context, org, agent string) error
	// Places returns the IDs of the places named, as people name them here ("#deploys"), in order.
	Places(ctx context.Context, org string, names []string) ([]string, error)
}

// AgentSource is what one source gives an agent of its own.
type AgentSource struct {
	// Kind is the extension's name, which the server fills in, and Title what people call it.
	Kind  string `json:"kind"`
	Title string `json:"title"`
	Apps  []App  `json:"apps"`
	// Ready is whether the org can make an agent an app here now. When not, Setup is the command that
	// makes it so.
	Ready bool   `json:"ready"`
	Setup string `json:"setup,omitempty"`
	// Connected is whether the org is connected here at all: until it is, nobody reaches an agent here.
	Connected bool `json:"connected"`
	// Overhears is whether agents hear, in the places they were given, what people say there to nobody
	// in particular. When not, OverhearSetup is the command that turns it on, if one does, and
	// OverhearOff says in a few words why it is off.
	Overhears     bool   `json:"overhears"`
	OverhearSetup string `json:"overhear_setup,omitempty"`
	OverhearOff   string `json:"overhear_off,omitempty"`
}

// App is one app of an agent's own.
type App struct {
	Name string `json:"name"`
	// Installed is set once the app is in the org's workspace. Until then InstallURL is where a person
	// approves it; the link works for half an hour.
	Installed  bool   `json:"installed"`
	InstallURL string `json:"install_url,omitempty"`
	// Outdated is set for an installed app that lacks permissions it now asks for; InstallURL approves it again.
	Outdated bool `json:"outdated,omitempty"`
	// SettingsURL is the app's page at its provider.
	SettingsURL string `json:"settings_url,omitempty"`
	// ID is the app's ID at its provider, which an owner gives a new icon by (see Iconer).
	ID string `json:"id,omitempty"`
	// Icon is the address of the picture it shows people now, where its provider says.
	Icon string `json:"icon,omitempty"`
}

// AgentMachine is one of the org's machines as a persistent agent has it.
type AgentMachine struct {
	Name    string `json:"name"`
	AddedBy string `json:"added_by,omitempty"`
	// AddedByID is the ID of the person AddedBy names, the machine's owner.
	AddedByID string `json:"-"`
	Online    bool   `json:"online"`
	// Given is whether the agent was given the machine, to read and message its agents, and Lets whether
	// the machine lets it start and stop agents there.
	Given bool `json:"given"`
	Lets  bool `json:"lets"`
	// Folders are where it starts them, as the machine says when asked: the ones its owner named for the
	// agent (Named), or the ones it shares. Nil is a machine that could not be asked.
	Folders []string `json:"folders"`
	Named   bool     `json:"named,omitempty"`
	// FolderDetails is for list_machines, not the Console's machines response.
	FolderDetails []pool.FolderInfo `json:"-"`
}

// WebCaller is who made a call from the console: a person in the org, or on a server with no sign-in,
// the machine whose session it is.
type WebCaller struct {
	Org string
	// UserID and Name are the person. Both are empty for a machine's session, which speaks for Machine.
	UserID, Name, Machine string
	// Owner is set for an owner of the org.
	Owner bool
}

// Background is an extension with work of its own to do for as long as the server runs.
type Background interface {
	// Run works until ctx ends. The server calls it once, after Register.
	Run(ctx context.Context)
}

// Fronter is an extension that gives an org front agents: the ones that take what people say to the
// org's app itself, when no other agent is waiting on them.
type Fronter interface {
	// Front returns the front agent for what a person said, by its org ID; ok is false when there is none.
	Front(org string, from Sender) (agent string, ok bool)
	// AsApp reports whether an agent speaks as the org's app itself, as a front agent does.
	AsApp(org, agent string) bool
	// Reached is told that a message in channel is being handed to agent, which may then answer there. It is
	// told before the hand-over, which the agent can be answering before it returns, and not of messages
	// that were turned away or that no agent was addressed by.
	Reached(org, agent, channel string)
}

// Addresser is an extension that keeps agents of its own, which go by a name as well as by their full ID,
// as a persistent agent goes by agent-ops.
type Addresser interface {
	// Address returns the full ID of the agent at address, a name or a full ID, when the address is one of
	// the extension's (ok). It fails with not_found when no agent is there now: one that is gone is gone,
	// even when another has its name since.
	Address(org, address string) (id string, ok bool, err *pool.Error)
}

// Overhearer is an extension whose agents may hear what people say in a channel without addressing
// them, when it looks relevant to what they were told to do.
type Overhearer interface {
	// Listeners are the agents that may hear what from said in from.Channel without addressing them.
	Listeners(org string, from Sender) []Listener
}

// Listener is an agent that may hear a channel: what it is called, and what it was told to do, which
// says what is relevant to it.
type Listener struct {
	Agent  string
	Name   string
	Prompt string
	// Handle is another name people where it heard call it by: its own Slack bot's, when that is not Name.
	Handle string
}

// Sender is a person who said something to the org's app.
type Sender struct {
	// Machine is the machine the person linked their account from, which says who they are in the org;
	// empty when they never linked one.
	Machine string
	// Channel is the conversation they said it in.
	Channel string
	// Invited is set when an agent's own bot heard it, from Slack, which tells a bot only what is said in
	// the conversations someone invited it to: the agent alone may hear it, the invitation standing for the
	// channel it was not otherwise given.
	Invited string
}

// requesterKey keys the person a message is from in a context (see WithRequester).
type requesterKey struct{}

// WithRequester says that what is delivered with ctx (Host.Deliver and DeliverWatched) is from the person
// in the org with this ID, as the extension knows them from how they signed in or linked their account:
// never from what the message says. A persistent agent binds them to the turn the message starts.
func WithRequester(ctx context.Context, userID string) context.Context {
	if userID == "" {
		return ctx
	}
	return context.WithValue(ctx, requesterKey{}, userID)
}

// RequesterOf is the person WithRequester put in ctx, or "".
func RequesterOf(ctx context.Context) string {
	id, _ := ctx.Value(requesterKey{}).(string)
	return id
}

// Limiter is an extension that limits where some of the org's machines reach people.
type Limiter interface {
	// MayReach returns an error, meant for the caller, when machine may not reach r.
	MayReach(org, machine string, r Reach) error
}

// Reach is somewhere a machine posts to or reads from.
type Reach struct {
	// Kind is the extension's name, such as "slack".
	Kind string
	// Channel is the conversation, and User the person when it is a DM with one person and they are known.
	// UserMachine is the machine that person linked their account from, which says who they are in the
	// org; empty when they never linked one.
	Channel, User, UserMachine string
	// Read is set for a read, rather than a post.
	Read bool
	// Overheard is set for a post in the thread under a message the machine's agent overheard through a bot
	// of its own, in a channel someone invited the bot to: answering there is what overhearing it was for,
	// though the channel itself was not given.
	Overheard bool
	// Member is set when the machine's agent's own bot is a member of the channel: someone invited it
	// there, which gives the agent the channel as giving it would.
	Member bool
}

// ToolCaller is who calls the org's tools (list_agents, read_agent, ask_agent, send_to_agent,
// agent_messages) from inside the server, and how much it may do with them.
type ToolCaller struct {
	// Name is what the caller is called, such as "ops".
	Name string
	// UserID and For are the person it speaks for, or else Machine is the machine it speaks as.
	UserID, For, Machine string
	// Access is one of read:mine, read, send:mine, send.
	Access string
	// Machines, when not nil, are the only machines whose agents it reads and messages; Mine keeps it to
	// the machines of the person it speaks for.
	Machines []string
	Mine     bool
	// ReplyTo is the agent replies to its messages go to.
	ReplyTo string
	// Starts lets it ask the machines it was given to start and stop agents, as the machine ReplyTo is on.
	Starts bool
	// ByName is set for a persistent agent made before each had a session of its own, which a machine that
	// lets its machine by name start agents lets in (pool.Origin.ByName).
	ByName bool
	// Requester is the person whose message the persistent agent is working on, as the server bound them to
	// the turn (pool.Origin.Requester); empty when it knows of nobody in particular.
	Requester string
}

// Hosting is a machine the server runs itself, for an agent that lives on the server.
type Hosting struct {
	// Credential is what the machine's own calls to the server carry. It works on this server only, and
	// only while the machine is hosted here.
	Credential string
	// Lost is closed when another server has taken the machine over.
	Lost <-chan struct{}
}

// ErrHeld means another server is running a hosted machine.
var ErrHeld = errors.New("another server runs it")

// Movable is a hosted machine a server may take from the server a deploy is replacing, while that one
// is still alive.
type Movable interface {
	// Idle reports whether the machine has no message in hand or waiting, on whichever server runs it:
	// it is taken only then, so no message is started on one server and carried on by another.
	Idle() bool
}

// Summary is one extension's connection, as the dashboard shows it.
type Summary struct {
	// Name is the extension's name, which the server fills in.
	Name      string `json:"name"`
	Title     string `json:"title"`
	Connected bool   `json:"connected"`
	Detail    string `json:"detail,omitempty"`
	// Setup is the command that finishes connecting it, when something is left to do.
	Setup string `json:"setup,omitempty"`
	// Connect is set when an owner can do what Setup does from the dashboard instead (see Connecter).
	Connect  bool   `json:"connect,omitempty"`
	Link     string `json:"link,omitempty"`
	LinkText string `json:"link_text,omitempty"`
	// IconApp is the org's own app, whose icon an owner changes from the dashboard (see Iconer).
	IconApp string `json:"icon_app,omitempty"`
	// SetupNote says in a sentence what Setup is for, when Connected alone doesn't.
	SetupNote string `json:"setup_note,omitempty"`
	// Form is what an owner fills in on the dashboard to do what Setup does (see Former), with FormNote
	// saying where what it asks for comes from and FormLink the page that is.
	Form     []Field `json:"form,omitempty"`
	FormNote string  `json:"form_note,omitempty"`
	FormLink string  `json:"form_link,omitempty"`
	// Facts are what the dashboard lists about a connection that is on, such as its workspace; Since
	// and By are when it was connected and by whom, a person or a machine.
	Facts []Fact    `json:"facts,omitempty"`
	Since time.Time `json:"since,omitzero"`
	By    string    `json:"by,omitempty"`
}

// Field is one thing a setup form asks for.
type Field struct {
	Name  string `json:"name"`
	Label string `json:"label"`
	// Value is what the field starts with, and Hint what shows while it is empty.
	Value string `json:"value,omitempty"`
	Hint  string `json:"hint,omitempty"`
	// Secret fields are not shown as they are typed.
	Secret bool `json:"secret,omitempty"`
}

// Fact is one thing about a connection, under a label.
type Fact struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// A delivered message is only handed to the agent's harness, which may hold it until the agent's next
// tool call or the end of its turn. The agent has taken it in once it is in its transcript.

// Watch names a delivered message for the extension that delivered it.
type Watch struct {
	// Message names the message in the extension's own terms, such as a Slack channel and timestamp.
	Message string
	// Conversation is where it was said. An agent slow to take messages in is reported once in a
	// conversation, not for each message there. It is empty for a message said to no agent, such as one
	// an agent overheard: no one waits on an answer, so the extension hears only that an agent took it
	// in, or ended first, and never that one is slow.
	Conversation string
}

// What came of a watched message.
const (
	// ReceiptRead is the agent taking the message in.
	ReceiptRead = "read"
	// ReceiptSlow is the agent not having taken it in after a while; Receipt.Status says what it is
	// doing instead. It comes once for an agent in a conversation until the agent takes in one of the
	// messages it was slow on.
	ReceiptSlow = "slow"
	// ReceiptEnded is the agent ending before it took the message in.
	ReceiptEnded = "ended"
)

// Receipt is what came of one watched message for one agent it went to.
type Receipt struct {
	Watch
	Agent string
	State string
	// Status is the agent's status when it is slow: working, blocked, idle, or offline.
	Status string
	// Waiting is how many of the agents the message went to have yet to take it in, and Read how many have.
	Waiting, Read int
}

// Attacher is an extension whose messages come with files that an agent's server fetches when the agent
// takes the message in (see Host.DeliverWatched).
type Attacher interface {
	// Attachment fetches a file a message to agent came with, after checking again that the agent may
	// have it: that the install that took the message is still there, and the person may still reach the
	// agent through it. Its error is said to the agent, so it names no address or secret.
	Attachment(ctx context.Context, org, agent string, a pool.Attachment) (File, error)
}

// File is a file an Attacher fetched: its bytes and their type, as read from the bytes.
type File struct {
	Data []byte
	Type string
}

// Watcher is an extension told what came of the messages it delivered with a Watch.
type Watcher interface {
	Receipts(ctx context.Context, org string, rs []Receipt)
}

// Caller is who made a request: a machine in an org, or a running mod.
type Caller struct {
	// OriginMachine is the authenticated caller that began a mod invocation chain.
	OriginMachine string
	OriginHost    string // fingerprint of the persistent hosting that started this call
	Org           string
	Machine       string // empty for a mod
	Mod           string // the mod's name, empty for a machine
	can           map[string]bool
}

// NewCaller makes a caller. A mod may use only the capabilities in can; a machine may use them all.
func NewCaller(org, machine, mod string, can map[string]bool) Caller {
	return Caller{Org: org, Machine: machine, Mod: mod, can: can}
}

// May reports whether the caller may use a capability.
func (c Caller) May(capability string) bool { return c.Mod == "" || c.can[capability] }

// Entry is one entry of the log an extension keeps for an org: Data, at the place Seq, under an ID of
// the writer's choosing.
type Entry struct {
	Seq  int64
	ID   string
	Data string
}

// ErrWritten means a log already has an entry at a place: another server wrote it.
var ErrWritten = errors.New("another server wrote it")

// ErrTaken means another org holds a key.
var ErrTaken = errors.New("held by another org")

// Host is what the org server gives an extension. Extensions keep no state in memory beyond caches:
// several servers may share one database, so every read and change goes through the host.
type Host interface {
	// Authed admits requests carrying a credential for the org in the path, a machine's or a mod's.
	Authed(func(http.ResponseWriter, *http.Request, Caller)) http.HandlerFunc
	// Web admits the console's calls about the org its ?org= names, from a person in that org or, on a
	// server with no sign-in, a machine's session.
	Web(func(http.ResponseWriter, *http.Request, WebCaller)) http.HandlerFunc
	// Approved reports whether a machine may make a change that the org's owners approve once it has
	// any, such as "slack.connect"; when not, it has answered the request. An approval is for the
	// request that asked for it: the same action and the same what, which says which of the ways to
	// make the change this is, and may be a secret, since only a hash of it is kept.
	Approved(w http.ResponseWriter, r *http.Request, c Caller, action, what string) bool
	// Address returns the full ID of the agent an address names: a full ID, or the name of an agent an
	// extension keeps (an Addresser's), such as agent-ops. It fails with not_found when that agent is gone.
	Address(org, address string) (string, *pool.Error)
	// Deliver pushes text into one agent's session, as its next prompt.
	Deliver(ctx context.Context, org, agent, text, from string) *pool.Error
	// DeliverWatched is Deliver, then watches for the agent to take the message in and tells the
	// extension, a Watcher, what came of it. An agent whose machine can't tell, as one on an older
	// version, is not watched, and the extension hears nothing more of it. files are the files the message
	// came with, for an agent that takes them in (a persistent agent), whose server fetches them from the
	// extension, an Attacher, when the agent takes the message in; other agents are told of them in text.
	DeliverWatched(ctx context.Context, org, agent, text, from string, w Watch, files ...pool.Attachment) *pool.Error
	// Attachment fetches a file a message to agent came with, from the extension that took the message.
	Attachment(ctx context.Context, org, agent string, a pool.Attachment) (File, error)
	// Ask has a copy of one agent answer a question, without interrupting the agent, and returns the
	// answer.
	Ask(ctx context.Context, org, agent, question, from string) (string, *pool.Error)
	// AgentName is what people see an agent called: its session's name, or its harness and session ID.
	AgentName(org, agent string) string
	// MachinePhoto is a public address of the photo a machine in the org shows, for a service outside
	// the console to show beside its agents, such as Slack. It is "" when the machine shows no photo.
	MachinePhoto(org, machine string) string
	// AgentPhoto is where the console finds a persistent agent's picture, "" when it has none. Each
	// picture is one instance's of the agent called name, a mark it was given when made that never
	// changes, so one made again under the name has none of the first one's. SetAgentPhoto keeps a
	// picture, PNG or JPEG bytes, drawn again, and says where it is now; RemoveAgentPhoto drops it.
	AgentPhoto(org, name, instance string) string
	SetAgentPhoto(org, name, instance string, image []byte) (string, error)
	RemoveAgentPhoto(org, name, instance string) error
	// AgentPhotoTo gives the app of the agent's own called app (its ID) at the source named kind the
	// agent's picture, through the source (AgentIconer). agent is the agent's ID at the source.
	AgentPhotoTo(ctx context.Context, kind, org, name, instance, agent, app string) error
	// Front returns the front agent for what a person said to the org's app itself, when no other agent
	// is waiting on them; ok is false when there is none. AsApp reports whether an agent speaks as the
	// app, as a front agent does.
	Front(org string, from Sender) (agent string, ok bool)
	AsApp(org, agent string) bool
	// Reached tells the front extensions that a message in channel is being handed to agent.
	Reached(org, agent, channel string)
	// Listeners are the agents that may hear what a person said in a channel without addressing them
	// (see Overhearer).
	Listeners(org string, from Sender) []Listener
	// MayReach returns an error, meant for the caller, when an extension limits machine from reaching r.
	MayReach(org, machine string, r Reach) error
	// Person returns the person who added a machine to the org: their user ID and name, empty when the
	// org does not know. Owns reports whether a person added a machine.
	Person(org, machine string) (userID, name string)
	Owns(org, userID, machine string) bool
	// CallTool runs one of the org's tools for c, and returns what it says; a refusal is an error meant
	// for the caller.
	CallTool(ctx context.Context, org string, c ToolCaller, name string, args json.RawMessage) (string, error)
	// AgentMachines are the org's machines as c, a persistent agent, reaches them and starts agents on
	// them, with where it starts them on each machine that lets it, which is asked.
	AgentMachines(ctx context.Context, org string, c ToolCaller) []AgentMachine
	// ToolWait is the longest one of the org's tools may take to answer, for whoever keeps a connection
	// open for it.
	ToolWait() time.Duration
	// HostMachine makes this server the one running a machine of the org's that lives on the server
	// rather than on someone's computer: its agents are listed with the org's, and local answers the
	// calls made to them, until ctx ends. It fails with ErrHeld while another server runs the machine.
	HostMachine(ctx context.Context, org, machine string, local pool.Local) (Hosting, error)
	// Hosted reports whether some server runs a hosted machine of the org's now.
	Hosted(org, machine string) bool
	// Unhost forgets a hosted machine that is gone for good, and the agents it last reported, so the
	// org no longer lists them as offline.
	Unhost(org, machine string)
	// HasMachine reports whether a machine someone joined has this name.
	HasMachine(org, machine string) bool
	// Loopback is the address this server answers itself at, for the processes it runs.
	Loopback() string
	// Connection adds to an org's activity log that by connected the extension (name, such as
	// "Slack") to a workspace, or disconnected it.
	Connection(r *http.Request, org, by, name, workspace string, connected bool)
	// Changed adds to an org's activity log that by changed what, such as "persistent agent ops", in
	// the console.
	Changed(r *http.Request, org, by, what string)
	// Sources are where the org's persistent agents hear people and answer them, one entry for each
	// extension that is one (see Source), with the apps agent has there. AddApp makes it an app at the
	// source named kind, RemoveApp deletes the one called name there, and RemoveApps deletes every app
	// it has at every source. Places returns the IDs of the places named at that source.
	Sources(ctx context.Context, org, agent string) []AgentSource
	AddApp(ctx context.Context, kind, org, by, agent, name string) (App, error)
	RemoveApp(ctx context.Context, kind, org, agent, name string) error
	RemoveApps(ctx context.Context, org, agent string) error
	Places(ctx context.Context, kind, org string, names []string) ([]string, error)
	// Style is how the org's owners said agents write to people; empty when they haven't (see
	// pool.WithStyle). Persistent agents (AsApp) are not given it.
	Style(org string) string
	// HasOrg reports whether an org exists.
	HasOrg(org string) bool
	// Each calls fn with every org's saved state for the extension.
	Each(name string, fn func(org string, data json.RawMessage) error) error
	// Get reads the extension's state for one org into v; it reports false when there is none.
	Get(name, org string, v any) (bool, error)
	// Update reads an org's state into v, runs fn, and writes v back, with no other server changing it
	// in between. fn must not call the host's state methods. An error from fn writes nothing.
	Update(ctx context.Context, name, org string, v any, fn func() error) error
	// Append adds an entry to the log the extension keeps for an org, at the entry's place; it fails with
	// ErrWritten when the log has one there, so of two servers writing one log, one finds out. Entries
	// returns those at from and after, in order, Head the place of the last (0 for none), and Trim deletes
	// those before a place.
	Append(name, org string, e Entry) error
	Entries(name, org string, from int64) ([]Entry, error)
	Head(name, org string) (int64, error)
	Trim(name, org string, before int64) error
	// Claim gives a key, such as a Slack workspace ID, to an org; it fails with ErrTaken when another
	// org holds it. Release lets go of it, and Owner looks up who holds it.
	Claim(name, key, org string) error
	Release(name, key, org string) error
	Owner(name, key string) (org string, ok bool, err error)
	// Once reports whether this is the first time any server has seen an ID, such as a webhook
	// delivery that may be retried.
	Once(name, id string) bool
	// Seal encrypts a secret, such as a token, for storage; Unseal reverses it.
	Seal(plain string) (string, error)
	Unseal(sealed string) (string, error)
	// PublicURL is the server's public origin, for OAuth redirects and webhooks.
	PublicURL() string
	// HandOff takes an OAuth callback for a connection an owner started in the dashboard (see
	// Connecter) and sends the browser on to the dashboard, which finishes it; it reports whether it
	// did. A callback for an install a machine started is left to the extension.
	HandOff(w http.ResponseWriter, r *http.Request) bool
	Log() *slog.Logger
}

// WriteJSON writes v as a JSON response.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// WriteError writes the server's error shape.
func WriteError(w http.ResponseWriter, status int, code, msg string) {
	WriteJSON(w, status, map[string]*pool.Error{"error": {Code: code, Message: msg}})
}

// Fail writes a pool error with its matching status.
func Fail(w http.ResponseWriter, e *pool.Error) { WriteError(w, StatusFor(e), e.Code, e.Message) }

// Decode reads a JSON request body into v; it writes the error and returns false when it can't.
func Decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v); err != nil && !errors.Is(err, io.EOF) {
		WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
		return false
	}
	return true
}

// StatusFor maps an error code to an HTTP status.
func StatusFor(e *pool.Error) int {
	switch e.Code {
	case "not_found":
		return http.StatusNotFound
	case "forbidden":
		return http.StatusForbidden
	case "offline":
		return http.StatusServiceUnavailable
	case "timeout":
		return http.StatusGatewayTimeout
	case "unsupported", "bad_request":
		return http.StatusBadRequest
	case "refused":
		return http.StatusConflict
	case "unavailable":
		return http.StatusServiceUnavailable
	}
	return http.StatusBadGateway
}

// MachinesOnly refuses mods, for endpoints only a machine may use.
func MachinesOnly(w http.ResponseWriter, c Caller) bool {
	if c.Mod != "" {
		WriteError(w, http.StatusForbidden, "forbidden", "mods cannot use this endpoint")
		return false
	}
	return true
}

// Allowed refuses a mod whose can list lacks capability.
func Allowed(w http.ResponseWriter, c Caller, capability string) bool {
	if !c.May(capability) {
		WriteError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("mod %s needs %q in its can list", c.Mod, capability))
		return false
	}
	return true
}

// SealState seals fields and an expiry into an OAuth state parameter, so the provider hands them back
// unchanged and unread.
func SealState(h Host, exp time.Time, fields ...string) (string, error) {
	return h.Seal(strings.Join(append(fields, strconv.FormatInt(exp.Unix(), 10)), "\n"))
}

// OpenState returns the n fields SealState sealed into state, or false when it is not one or has expired.
func OpenState(h Host, state string, n int) ([]string, bool) {
	raw, err := h.Unseal(state)
	if err != nil {
		return nil, false
	}
	parts := strings.Split(raw, "\n")
	if len(parts) != n+1 {
		return nil, false
	}
	exp, err := strconv.ParseInt(parts[n], 10, 64)
	if err != nil || time.Now().After(time.Unix(exp, 0)) {
		return nil, false
	}
	return parts[:n], true
}

// Page writes a small HTML page for a person in a browser. body is HTML; escape what goes in it.
func Page(w http.ResponseWriter, status int, title, body string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	fmt.Fprintf(w, "<!doctype html><meta charset=utf-8><meta name=viewport content=\"width=device-width,initial-scale=1\"><title>Context Drop</title>"+
		"<body style=\"font-family:system-ui;max-width:36rem;margin:4rem auto;padding:0 1rem\"><h1>%s</h1>%s", html.EscapeString(title), body)
}
