// Package hire gives an org hires: agents that are always there, on the server rather than
// on anyone's computer. An org has none until someone makes one.
//
// A hire works for the org or for one person. Whoever makes it chooses what it is given: the
// machines whose agents it reads and messages, whether it messages anyone in the org or only its person,
// the Slack channels it posts in and reads, and its tools. Each has a computer of its own (an E2B
// sandbox), and thinks on pi-durable, in the agents' worker (see worker.go), as one more agent in the
// org, `agent-<name>`, listed, read, and messaged like any other. What people say to the org's
// Slack app goes to one: a DM to the person's own hire when they have one, and anything else to the
// org's front hire. It reaches the org only through its tools, each checked here against what it was
// given, and people hear from it only when it calls one that messages them.
//
// Nothing else in the server knows about hires. They are hosted through the Extension interface, take
// what people say through extensionapi.Fronter, are limited through extensionapi.Limiter, and live in
// presence as machines the server hosts. The console has a page of its own for them (see web.go).
package hires

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/corehost"
	"contextdrop.dev/context-drop/internal/pool"
)

// Name is the extension's name and the start of its routes.
const Name = "agents"

// Machine is the machine a hire runs on, which the server hosts, and the name people and agents
// address it by: agent-<name>. Its full ID, the machine and its session, is that one agent's alone.
func Machine(name string) string { return pool.AgentPrefix + name }

// Computers counts the time hires' computers on the server's E2B account run. Each message
// that may use one holds its time under an ID of its own first; Hold's error, which the agent's model is
// told, says why it may not. Once the message ends, the hold is settled at the seconds the computer ran,
// or charged in full when that is not known.
type Computers interface {
	Hold(ctx context.Context, org, id string) error
	Settle(ctx context.Context, org, id string, seconds int64) error
	Charge(ctx context.Context, org, id string) error
}

// Ext runs the hires of every org.
type Ext struct {
	// SenderPlans enables the experimental authenticated console path. Off by default.
	SenderPlans     bool
	PrepaidComputer func(context.Context, string, string, *int64) error
	Prepaid         func(org, owner, hire, job, hold string) (Model, string, error)
	// Default is the model for hires whose org brings no key of its own, and Key its key. Without a
	// key, every org brings its own.
	Default Model
	Key     string
	// E2BKey is the E2B account hires' computers are made in, for orgs that bring no E2B key; empty
	// when the server has none. E2BTemplate is the template they are made from; empty is E2B's base image.
	E2BKey, E2BTemplate string
	// Computers, set, counts the time computers on the server's E2B account run, for a server that bills
	// orgs for it: each message holds its time first, and is refused its computer when the org may not
	// have it. Nil, those computers are free to the org.
	Computers Computers
	// Worker is the address of the hires' worker, which runs their conversations on pi-durable (see
	// worker.go), and WorkerToken the secret it takes calls with. Without one, this server runs no hires.
	Worker, WorkerToken string
	// API is the address the worker reaches this server at (default: the server's own address).
	API string
	// HTTP is the client for calls to the worker (default http.DefaultClient).
	HTTP *http.Client
	// TurnTimeout bounds the work one message sets off (default 20 minutes).
	TurnTimeout time.Duration
	// Retry is how long a message waits to be tried again after the worker failed it, times the tries so
	// far (default 10 seconds).
	Retry time.Duration
	// Every is how often the orgs' hires are read again, to pick up what another server changed
	// (default 10 seconds).
	Every time.Duration

	host  corehost.CoreHost
	ready bool
	kick  chan struct{}

	// rates counts each API key's messages this minute (see api.go).
	rateMu sync.Mutex
	rates  map[string]rate

	// refreshing holds one lock for each subscription being renewed, by where it is kept (see subLock).
	refreshing sync.Map

	// subs are the kinds of subscription the worker signs people in to, as it last said, until subUntil.
	subMu    sync.Mutex
	subs     []SubKind
	subUntil time.Time

	mu      sync.Mutex
	runners map[string]*runner // by org and hire, as runnerKey makes them
	cache   map[string]cached  // the org's hires, as last read, by org
}

type cached struct {
	st orgState
	at time.Time
}

func runnerKey(org, name string) string { return org + "/" + name }

// Name implements extensionapi.Extension.
func (e *Ext) Name() string { return Name }

// Owns implements extensionapi.Extension. A hire is an agent, messaged by its ID like any other, so it
// owns no kind of send target.
func (e *Ext) Owns(string) bool { return false }

// Send implements extensionapi.Extension.
func (e *Ext) Send(context.Context, extensionapi.Caller, string, string, string, string) (pool.SendResult, *pool.Error) {
	return pool.SendResult{}, pool.Errorf("unsupported", "message a hire by its agent ID")
}

// Register implements extensionapi.Extension.
func (e *Ext) Register(mux *http.ServeMux, h extensionapi.Host) error {
	ch, ok := h.(corehost.CoreHost)
	if !ok {
		return errors.New("hires extension requires CoreHost")
	}
	e.host = ch
	e.kick = make(chan struct{}, 1)
	e.runners = map[string]*runner{}
	e.cache = map[string]cached{}
	if e.Key != "" {
		var err error
		if e.Default, err = e.Default.complete(e.Key); err != nil {
			return fmt.Errorf("the server's model for hires: %w", err)
		}
	}
	mux.HandleFunc("POST /v1/{org}/agents/create", h.Authed(e.handleCreate))
	mux.HandleFunc("POST /v1/{org}/agents/rename", h.Authed(e.handleRename))
	mux.HandleFunc("POST /v1/{org}/agents/edit", h.Authed(e.handleEdit))
	mux.HandleFunc("POST /v1/{org}/agents/remove", h.Authed(e.handleRemove))
	mux.HandleFunc("POST /v1/{org}/agents/app", h.Authed(e.handleApp))
	mux.HandleFunc("POST /v1/{org}/agents/list", h.Authed(e.handleList))
	mux.HandleFunc("POST /v1/{org}/agents/tool", h.Authed(e.handleTool))
	mux.HandleFunc("POST /v1/{org}/agents/steer", h.Authed(e.handleSteer))
	mux.HandleFunc("POST /v1/{org}/agents/log/open", h.Authed(e.handleLogOpen))
	mux.HandleFunc("POST /v1/{org}/agents/log/commit", h.Authed(e.handleLogCommit))
	mux.HandleFunc("POST /v1/{org}/agents/log/trim", h.Authed(e.handleLogTrim))
	mux.HandleFunc("POST /v1/{org}/agents/keys/create", h.Authed(e.handleKeyCreate))
	mux.HandleFunc("POST /v1/{org}/agents/keys/list", h.Authed(e.handleKeyList))
	mux.HandleFunc("POST /v1/{org}/agents/keys/revoke", h.Authed(e.handleKeyRevoke))
	mux.HandleFunc("POST /v1/{org}/agents/credentials/list", h.Authed(e.handleCredsList))
	mux.HandleFunc("POST /v1/{org}/agents/credentials/set", h.Authed(e.handleCredsSet))
	mux.HandleFunc("POST /v1/{org}/agents/credentials/remove", h.Authed(e.handleCredsRemove))
	mux.HandleFunc("POST /v1/{org}/agents/credentials/connect", h.Authed(e.handleSubConnect))
	mux.HandleFunc("POST /v1/{org}/agents/credentials/connect/finish", h.Authed(e.handleSubFinish))
	// Apps call these with an API key of the hire's, not a machine's credential (see api.go).
	mux.HandleFunc("POST /v1/{org}/agents/{name}/api/messages", e.handleAPIMessage)
	mux.HandleFunc("GET /v1/{org}/agents/{name}/api/conversations/{conversation}/events", e.handleAPIEvents)
	e.registerWeb(mux, h)
	e.ready = true
	return nil
}

func (e *Ext) turnTimeout() time.Duration {
	if e.TurnTimeout > 0 {
		return e.TurnTimeout
	}
	return 20 * time.Minute
}

func (e *Ext) retry() time.Duration {
	if e.Retry > 0 {
		return e.Retry
	}
	return 10 * time.Second
}

func (e *Ext) every() time.Duration {
	if e.Every > 0 {
		return e.Every
	}
	return 10 * time.Second
}

// recent returns the org's hires as read at most a few seconds ago: another server may have changed
// them, and a few seconds of the old answer does no harm.
func (e *Ext) recent(org string) orgState {
	e.mu.Lock()
	c, ok := e.cache[org]
	e.mu.Unlock()
	if ok && time.Since(c.at) < 5*time.Second {
		return c.st
	}
	st, err := e.all(org)
	if err != nil {
		return c.st
	}
	e.mu.Lock()
	e.cache[org] = cached{st: st, at: time.Now()}
	e.mu.Unlock()
	return st
}

// forget drops the org's hires as last read, after a change.
func (e *Ext) forget(org string) {
	e.mu.Lock()
	delete(e.cache, org)
	e.mu.Unlock()
}

// Front implements extensionapi.Fronter. A DM from a person goes to their own hire, when they have one;
// anything else said to the app goes to the org's front hire.
func (e *Ext) Front(org string, from extensionapi.Sender) (string, bool) {
	if !e.ready {
		return "", false
	}
	// Routing a private message cannot use a stale destination.
	st, err := e.all(org)
	if err != nil {
		return "", false
	}
	names := make([]string, 0, len(st.Agents))
	for n := range st.Agents {
		names = append(names, n)
	}
	sort.Strings(names)
	pick := ""
	if from.Machine != "" && strings.HasPrefix(from.Channel, "D") {
		for _, n := range names {
			if c := st.Agents[n]; c.CreatorDM && e.host.Owns(org, c.Owner, from.Machine) {
				pick = n
				break
			}
		}
	}
	if pick == "" {
		for _, n := range names {
			if c := st.Agents[n]; c.Front && !c.CreatorEdits {
				pick = n
				break
			}
		}
	}
	if pick == "" {
		return "", false
	}
	return st.Agents[pick].id(org), true
}

// Reached implements extensionapi.Fronter: a hire may answer where it was asked, whatever channels it was
// given. This is told as a message is handed to it, before it can answer, and never of ones the app turned away.
func (e *Ext) Reached(org, agent, channel string) {
	machine, _, ok := pool.SplitID(agent)
	if !e.ready || channel == "" || !ok || !pool.IsAgentMachine(machine) {
		return
	}
	name := strings.TrimPrefix(machine, pool.AgentPrefix)
	if c := e.recent(org).Agents[name]; c == nil || c.id(org) != agent || slices.Contains(c.Convos, channel) {
		return
	}
	err := e.update(org, name, func(c *hire) error {
		if c.id(org) != agent {
			return errNoChange // another, made under the name since
		}
		c.Convos = append(slices.DeleteFunc(c.Convos, func(ch string) bool { return ch == channel }), channel)
		if len(c.Convos) > maxConvos {
			c.Convos = c.Convos[len(c.Convos)-maxConvos:]
		}
		return nil
	})
	if err != nil {
		e.host.Log().Warn("hire", "org", org, "err", err)
	}
	e.forget(org)
}

// Listeners implements extensionapi.Overhearer: a hire may hear what people say in the channels it
// was given and may read, when it has a prompt to say what is relevant to it. What its own bot heard, in a
// channel someone invited the bot to, only it may hear, whether or not it was given the channel. One that
// hears only its person hears only them.
func (e *Ext) Listeners(org string, from extensionapi.Sender) []extensionapi.Listener {
	if !e.ready || from.Channel == "" {
		return nil
	}
	st := e.recent(org)
	names := make([]string, 0, len(st.Agents))
	for n := range st.Agents {
		if from.Invited == "" || from.Invited == st.Agents[n].id(org) {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	var out []extensionapi.Listener
	for _, n := range names {
		c := st.Agents[n]
		switch {
		case strings.TrimSpace(c.Prompt) == "", from.ReadTool != "" && !e.agentHas(context.Background(), org, *c, from.ReadTool):
		case from.Invited == "" && !slices.Contains(c.Channels, All) && !slices.Contains(c.Channels, from.Channel):
		case c.People == PeopleOwner && (from.Machine == "" || c.Owner == "" || !e.host.Owns(org, c.Owner, from.Machine)):
		default:
			out = append(out, extensionapi.Listener{Agent: c.id(org), Name: n, Prompt: c.Prompt})
		}
	}
	return out
}

// AsApp implements extensionapi.Fronter: hires post as the org's app itself.
func (e *Ext) AsApp(org, agent string) bool {
	if !e.ready {
		return false
	}
	machine, _, ok := pool.SplitID(agent)
	if !ok || !pool.IsAgentMachine(machine) {
		return false
	}
	c := e.recent(org).Agents[strings.TrimPrefix(machine, pool.AgentPrefix)]
	return c != nil && agent == c.id(org)
}

// Address implements extensionapi.Addresser: agent-<name> is the hire that has the name now, and a
// full ID only the one it was made for. Neither reaches one that is gone, nor another made under its name since.
func (e *Ext) Address(org, address string) (string, bool, *pool.Error) {
	machine, session, full := pool.SplitID(address)
	if !full {
		machine = address
	}
	if !e.ready || !pool.IsAgentAddress(machine) {
		return "", false, nil
	}
	gone := pool.Errorf("not_found", "no agent %s in the org", address)
	find := e.lookup
	if full {
		find = e.get
	}
	c, err := find(org, strings.TrimPrefix(machine, pool.AgentPrefix))
	switch {
	case errors.Is(err, errNoAgent):
		return "", true, gone
	case err != nil:
		return "", true, pool.Errorf("internal", "%v", err)
	case full && session != c.session(org):
		return "", true, gone
	}
	return c.id(org), true, nil
}

// AgentOwners implements extensionapi.Keeper: a hire is the person's who made it, whether it works
// for them alone or for the whole org.
func (e *Ext) AgentOwners(org string) map[string]string {
	out := map[string]string{}
	if !e.ready {
		return out
	}
	st, err := e.all(org)
	if err != nil {
		return out
	}
	for _, c := range st.Agents {
		if c.Owner != "" {
			out[Machine(c.Name)] = c.Owner
		}
	}
	return out
}

// MayReach implements extensionapi.Limiter: a hire posts in and reads only the channels it was given
// or someone invited its own bot to, the conversations people reached it in, and DMs with the people it may
// message, and posts in the thread under a message its own bot overheard.
func (e *Ext) MayReach(org, machine string, r extensionapi.Reach) error {
	if !e.ready || !pool.IsAgentMachine(machine) || r.Kind == "" {
		return nil
	}
	name := strings.TrimPrefix(machine, pool.AgentPrefix)
	c, err := e.get(org, name)
	if err != nil {
		return fmt.Errorf("%s is not a hire here", name)
	}
	tool := r.Tool
	if tool == "" {
		if r.Read {
			tool = "read_" + r.Kind
		} else {
			tool = "message_" + r.Kind
		}
	}
	switch {
	case !e.agentHas(context.Background(), org, c, tool):
		return fmt.Errorf("%s was not given %s", name, tool)
	case slices.Contains(c.Channels, All), slices.Contains(c.Channels, r.Channel), slices.Contains(c.Convos, r.Channel):
		return nil
	case r.Member:
		return nil
	case r.Overheard && !r.Read:
		return nil
	case r.User != "" && c.People == PeopleOrg:
		return nil
	case r.User != "" && r.UserMachine != "" && c.Owner != "" && e.host.Owns(org, c.Owner, r.UserMachine):
		return nil
	case r.User != "":
		return fmt.Errorf("%s messages only %s directly, and user %s is not them", name, firstOf(c.OwnerName, "the person it works for"), r.User)
	}
	return fmt.Errorf("%s was not given channel %s: it posts and reads only in the channels it was given or its bot was invited to, and where people messaged it", name, r.Channel)
}

// Run implements extensionapi.Background: it runs every hire of every org, on whichever server gets to
// each first, until ctx ends.
func (e *Ext) Run(ctx context.Context) {
	if !e.ready || e.off() {
		return
	}
	t := time.NewTicker(e.every())
	defer t.Stop()
	for {
		e.sync(ctx)
		select {
		case <-ctx.Done():
			e.mu.Lock()
			all := e.runners
			e.runners = map[string]*runner{}
			e.mu.Unlock()
			for _, r := range all {
				r.stop()
			}
			return
		case <-t.C:
		case <-e.kick:
		}
	}
}

// sync starts a runner for each hire, and stops the runners of hires that are gone.
func (e *Ext) sync(ctx context.Context) {
	live := map[string][3]string{}
	err := e.host.Each(Name, func(org string, data json.RawMessage) error {
		var st orgState
		if json.Unmarshal(data, &st) == nil && e.host.HasOrg(org) {
			for name, c := range st.Agents {
				live[runnerKey(org, name)] = [3]string{org, name, c.session(org)}
			}
		}
		return nil
	})
	if err != nil {
		e.host.Log().Warn("hire", "err", err)
		return
	}
	var stopped []*runner
	e.mu.Lock()
	for k, r := range e.runners {
		// One made again under the name is another hire, with a runner of its own.
		if on, ok := live[k]; !ok || on[2] != r.session {
			stopped = append(stopped, r)
			delete(e.runners, k)
		}
	}
	for k, on := range live {
		if e.runners[k] == nil && ctx.Err() == nil {
			e.runners[k] = e.newRunner(ctx, on[0], on[1], on[2])
		}
	}
	e.mu.Unlock()
	for _, r := range stopped {
		r.stop()
		// A server that tried to host the hire while it was being removed may have listed it again.
		e.unhost(r.org, r.name)
	}
}

func (e *Ext) wake() {
	select {
	case e.kick <- struct{}{}:
	default:
	}
}

func (e *Ext) runner(org, name string) *runner {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.runners[runnerKey(org, name)]
}

// modelOf is the model a hire runs with: the org's own, or else the server's.
func (e *Ext) modelOf(c hire) (Model, error) {
	switch {
	case c.Provider == prepaid:
		return c.Model, nil
	case c.ModelFrom == senderPlan:
		// A read-only harness needs a model name, never a credential.
		return Model{Provider: subWorker, Model: senderPlan}, nil
	case c.ModelFrom != "" && isSub(c.Provider):
		// As the worker serves a subscription's model, whatever kind it is.
		return Model{Provider: subWorker, Model: c.Model.Model}, nil
	case untaken(c.Provider):
		// Its conversation is still read, as a model the worker opens and never calls: config refuses its messages.
		return Model{Provider: subWorker, Model: c.Model.Model}, nil
	case c.KeySealed != "" || c.ModelFrom != "":
		return c.Model, nil
	case e.Key == "":
		return Model{}, errors.New("this server has no model of its own for hires; give a key with `cdrop hire edit NAME --key`")
	}
	return e.Default, nil
}

// config is the model and key one message of a hire's runs with. On a person's subscription, the key is what
// its provider gave them, renewed where it was running out.
func (e *Ext) config(ctx context.Context, org string, c hire) (Model, string, error) {
	if c.Provider == prepaid {
		return Model{}, "", errors.New("prepaid inference is disabled")
	}
	if c.ModelFrom == senderPlan {
		return Model{}, "", errors.New(needConsent)
	}
	if c.ModelFrom != "" && isSub(c.Provider) {
		return e.subAccess(ctx, org, c)
	}
	if untaken(c.Provider) {
		// What it kept for that provider is sent nowhere, and it is not moved to the server's model unasked.
		return Model{}, "", fmt.Errorf("it thinks with %s, which this server does not take: give it another model with `cdrop hire edit %s --key KEY`, or on its Model tab in the console", c.Provider, c.preferred())
	}
	m, err := e.modelOf(c)
	if err != nil {
		return Model{}, "", err
	}
	switch {
	case c.KeySealed != "":
		key, err := e.host.Unseal(c.KeySealed)
		return m, key, err
	case c.ModelFrom != "":
		key, err := e.savedKey(org, c)
		return m, key, err
	}
	return m, e.Key, nil
}

// ownE2B reports whether a hire's computer is on a key the org brought, its own or a saved one,
// and not on the server's account.
func (c hire) ownE2B() bool { return c.E2BSealed != "" || c.E2BFrom != "" }

// e2bKey is the key of the E2B account a hire's computer is in: its own, a saved one, or else the
// server's.
func (e *Ext) e2bKey(org string, c hire) (string, error) {
	if c.E2BSealed != "" {
		return e.host.Unseal(c.E2BSealed)
	}
	if c.E2BFrom != "" {
		return e.savedE2B(org, c)
	}
	if e.E2BKey == "" {
		return "", errors.New("this server has no E2B account for hires' computers; give a key with `cdrop hire edit NAME --e2b-key`")
	}
	return e.E2BKey, nil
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
	// ServerModel is whether it has a model for
	// orgs that bring no key, and ServerSandbox an E2B account for orgs that bring none.
	ServerModel   bool     `json:"server_model"`
	ServerSandbox bool     `json:"server_sandbox"`
	Agents        []Status `json:"agents"`
}

// status is a hire as it is shown. One on saved credentials asks whose they are.
func (e *Ext) status(org string, c hire) Status {
	ctx := context.Background()
	return e.statusWithTools(ctx, org, c, e.catalog(ctx, org))
}

// statusWithTools is status with the org's tools as tools has them.
func (e *Ext) statusWithTools(ctx context.Context, org string, c hire, tools toolCatalog) Status {
	var st orgState
	if c.ModelFrom != "" || c.E2BFrom != "" {
		st, _ = e.all(org)
	}
	return e.statusIn(ctx, st, org, c, tools)
}

// from names whose saved credentials an agent is on, for Status: "org", or the person's name.
func from(st orgState, id string) string {
	if cr := st.Creds[id]; id != "" && id != CredsOrg && cr != nil && cr.Name != "" {
		return cr.Name
	}
	return id
}

// statusIn is status, with the org's saved credentials as st has them and its tools as tools has them.
func (e *Ext) statusIn(ctx context.Context, st orgState, org string, c hire, tools toolCatalog) Status {
	out := Status{SenderPlan: c.ModelFrom == senderPlan, Name: c.preferred(), Names: c.Names, Agent: c.id(org), ByName: c.Session == "", Permissions: c.Permissions, Owner: c.OwnerName, Model: c.Model,
		OwnKey: e.hasKey(st, org, c), KeyFrom: from(st, c.ModelFrom), Machines: c.Machines, People: c.People, Channels: c.ChannelNames, Repos: c.Repos, Tools: e.agentToolsFrom(ctx, org, c, tools),
		Denied: tools.denied(c), Prompt: c.Prompt, Front: c.Front, Sandbox: c.Sandbox, OwnE2B: c.ownE2B(), E2BFrom: from(st, c.E2BFrom),
		Waiting: len(c.Pending), By: c.By, At: c.At}
	if out.SenderPlan {
		out.KeyFrom = ""
	}
	if out.Machines == nil {
		out.Machines = []string{}
	}
	if out.Channels == nil {
		out.Channels = []string{}
	}
	if out.Denied == nil {
		out.Denied = []string{}
	}
	if c.Provider != prepaid && !out.OwnKey && c.ModelFrom == "" && e.Key != "" && !untaken(c.Provider) {
		out.Model = e.Default
	}
	out.Failed = c.Failed
	// Some server runs it, perhaps another one, such as the one set aside for hires.
	out.Running = e.host.Hosted(org, Machine(c.Name))
	return out
}

func (e *Ext) list(org, revoke string) (List, error) {
	st, err := e.all(org)
	if err != nil {
		return List{}, err
	}
	out := List{RetiredID: st.Retired[revoke], ServerModel: e.Key != "", ServerSandbox: e.E2BKey != "", Agents: []Status{}}
	ctx := context.Background()
	tools := e.catalog(ctx, org)
	for _, c := range st.Agents {
		out.Agents = append(out.Agents, e.statusIn(ctx, st, org, *c, tools))
	}
	sort.Slice(out.Agents, func(i, j int) bool { return out.Agents[i].Name < out.Agents[j].Name })
	return out, nil
}

func (e *Ext) handleList(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	var in struct {
		Revoke string `json:"revoke"`
	}
	if r.ContentLength != 0 && !extensionapi.Decode(w, r, &in) {
		return
	}
	out, err := e.list(c.Org, in.Revoke)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, out)
}

// waitRunning waits a moment for this server to have a hire up.
func (e *Ext) waitRunning(ctx context.Context, org, name string, d time.Duration) {
	if e.off() {
		return
	}
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		if r := e.runner(org, name); r != nil {
			if up, _ := r.state(); up {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// remove deletes a hire and all that was its: its runner stops, its apps (its Slack bot) are
// deleted, and its computer and conversation are thrown away. One made again under its name is a new agent.
// It reports whether there was one, and, apart, why an app it had is still there.
func (e *Ext) remove(ctx context.Context, org, name string) (removed bool, apps, err error) {
	var gone *hire
	err = e.change(org, func(st *orgState) error {
		if gone = st.Agents[name]; gone == nil {
			return errNoChange
		}
		for _, alias := range gone.Names {
			if alias == name {
				continue
			}
			if st.Retired == nil {
				st.Retired = map[string]string{}
			}
			st.Retired[alias] = gone.id(org)
		}
		delete(st.Agents, name)
		return nil
	})
	if err != nil || gone == nil {
		return false, nil, err
	}
	e.forget(org)
	e.dropPhoto(org, *gone)
	e.mu.Lock()
	run := e.runners[runnerKey(org, name)]
	delete(e.runners, runnerKey(org, name))
	e.mu.Unlock()
	if run != nil {
		run.stop()
	}
	e.unhost(org, name)
	e.forgetWorker(org, *gone)
	if gone.Sandbox {
		e.throwAway(org, *gone)
	}
	// Its keys went with it; what its apps were told goes too, revoked keys' included. One made again under
	// the name meanwhile keeps its own keys' conversations; when that can't be known, only this one's go.
	switch now, err := e.get(org, name); {
	case err == nil:
		e.dropAPIExcept(org, name, now.keyIDs())
	case errors.Is(err, errNoAgent):
		e.dropAPIExcept(org, name, nil)
	default:
		e.dropAPI(org, name, gone.keyIDs()...)
	}
	if apps = e.host.RemoveApps(ctx, org, gone.id(org)); apps != nil {
		e.host.Log().Warn("hire: its apps were not removed", "org", org, "agent", name, "err", apps)
	}
	err = e.forgetSession(org, *gone)
	e.wake()
	return true, apps, err
}

// unhost takes a hire that is gone off the org's agent list, unless it has been made again meanwhile.
func (e *Ext) unhost(org, name string) {
	var err error
	for try := 0; try < 3; try++ {
		if _, err = e.get(org, name); err == nil || errors.Is(err, errNoAgent) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	switch {
	case errors.Is(err, errNoAgent):
		e.host.Unhost(org, Machine(name))
	case err != nil:
		e.host.Log().Warn("hire: a removed hire may still be listed", "org", org, "agent", name, "err", err)
	}
}

// throwAway kills a hire's computer, if it has made one, in the E2B account c had it in. The worker
// does it: it is the one that reaches E2B.
func (e *Ext) throwAway(org string, c hire) {
	key, err := e.e2bKey(org, c)
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err = e.worker(ctx, "computer/kill", map[string]string{"org": org, "agent": c.workerKey(), "key": key}, nil)
		cancel()
	}
	if err != nil {
		e.host.Log().Warn("hire: its computer was not thrown away", "org", org, "agent", c.Name, "err", err)
	}
}

// Disconnect implements extensionapi.Disconnecter: an owner removes the org's hires in the console, and
// an org that is deleted takes its hires with it.
func (e *Ext) Disconnect(ctx context.Context, org string) (bool, error) {
	if !e.ready {
		return false, nil
	}
	st, err := e.all(org)
	if err != nil {
		return false, err
	}
	removed := false
	for name := range st.Agents {
		was, _, err := e.remove(ctx, org, name)
		if err != nil {
			return removed, err
		}
		removed = removed || was
	}
	return removed, nil
}

func firstOf(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// PrepaidAvailable checks the managed computer, not the org's Team subscription.
func (e *Ext) PrepaidAvailable(ctx context.Context) bool {
	ok, err := e.prepaidComputerReady(ctx)
	return err == nil && ok
}

// Keep worker transport failures distinct from a missing capability. Before
// reservation it is safe to leave a message queued for another attempt.
func (e *Ext) prepaidComputerReady(ctx context.Context) (bool, error) {
	if e.Prepaid == nil || e.PrepaidComputer == nil || e.E2BKey == "" || e.off() {
		return false, nil
	}
	var result struct {
		Prepaid bool
		Failed  string
	}
	probe, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := e.worker(probe, "computer/check", map[string]string{"key": e.E2BKey}, &result); err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		// A probe timeout isn't the runner's turn deadline.
		return false, errors.New("prepaid computer check failed")
	}
	return result.Prepaid && result.Failed == "", nil
}

// PrepaidReady verifies both the worker and the path to the prepaid ledger.
// The probe cannot be used to open a hold or dispatch a model call.
func (e *Ext) PrepaidReady(ctx context.Context, org string) bool {
	if !e.PrepaidAvailable(ctx) {
		return false
	}
	_, proof, err := e.Prepaid(org, "", "probe", "probe", "m"+strings.Repeat("0", 40))
	return err == nil && e.PrepaidComputer(ctx, proof, "check", nil) == nil
}
