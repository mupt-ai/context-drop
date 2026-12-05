// Package chief gives an org chiefs of staff: agents that are always there, on the server rather than
// on anyone's computer. An org has none until someone makes one.
//
// A chief of staff works for the org or for one person. Whoever makes it chooses what it is given: the
// machines whose agents it reads and messages, whether it messages anyone in the org or only its person,
// the Slack channels it posts in and reads, its tools, and whether it has a computer of its own (an E2B
// sandbox). Each runs on pi-durable, Pi's durable agent harness (see host.go), as one more agent in the
// org, `chief-<name>/pi-…`, listed, read, and messaged like any other. What people say to the org's
// Slack app goes to one: a DM to the person's own chief when they have one, and anything else to the
// org's front chief. It reaches the org only through its tools, each checked here against what it was
// given, and people hear from it only when it calls one that messages them.
//
// Nothing else in the server knows about chiefs. They are hosted through the Extension interface, take
// what people say through extensions.Fronter, are limited through extensions.Limiter, and live in
// presence as machines the server hosts.
package chief

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
	"contextdrop.dev/context-drop/internal/sandbox"
)

// Name is the extension's name and the start of its routes.
const Name = "chief"

// Machine is the machine a chief of staff runs on, which the server hosts.
func Machine(name string) string { return pool.ChiefPrefix + name }

// Session is the ID of a chief on its machine. It stays the same for as long as the chief exists,
// whatever happens to the host underneath.
func Session(org, name string) string { return agents.MakeID(agents.Pi, Name+"/"+org+"/"+name) }

// AgentID is a chief as the org's agents and people name it.
func AgentID(org, name string) string { return Machine(name) + "/" + Session(org, name) }

// Ext runs the chiefs of staff of every org.
type Ext struct {
	// Deno is the Deno executable hosts run in, and Runtime the directory pi-durable is installed in.
	// Without both, no org can have a chief of staff.
	Deno, Runtime string
	// Dir holds each chief's storage, under its org's name and its own.
	Dir string
	// Default is the model for chiefs whose org brings no key of its own, and Key its key. Without a
	// key, every org brings its own.
	Default Model
	Key     string
	// Sandbox is the E2B account chiefs' computers are made in, for orgs that bring no E2B key; nil
	// when the server has none.
	Sandbox *sandbox.E2B
	// Max is how many chiefs' hosts this server runs at once (default 4). A message that would start
	// one more waits for another chief's to go idle.
	Max int
	// IdleAfter is how long a host stays up with nothing to do (default 10 minutes); its storage is on
	// disk, so the next message starts it again.
	IdleAfter time.Duration
	// TurnTimeout bounds the work one message sets off (default 20 minutes).
	TurnTimeout time.Duration
	// Every is how often the orgs' chiefs are read again, to pick up what another server changed
	// (default 10 seconds).
	Every time.Duration

	host  extensions.Host
	ready bool
	kick  chan struct{}
	slots chan struct{} // one for each running host

	mu      sync.Mutex
	runners map[string]*runner // by org and chief, as runnerKey makes them
	cache   map[string]cached  // the org's chiefs, as last read, by org
}

type cached struct {
	st orgState
	at time.Time
}

func runnerKey(org, name string) string { return org + "/" + name }

// Name implements extensions.Extension.
func (e *Ext) Name() string { return Name }

// Owns implements extensions.Extension. A chief is an agent, messaged by its ID like any other, so it
// owns no kind of send target.
func (e *Ext) Owns(string) bool { return false }

// Send implements extensions.Extension.
func (e *Ext) Send(context.Context, extensions.Caller, string, string, string, string) (pool.SendResult, *pool.Error) {
	return pool.SendResult{}, pool.Errorf("unsupported", "message a chief of staff by its agent ID")
}

// Register implements extensions.Extension.
func (e *Ext) Register(mux *http.ServeMux, h extensions.Host) error {
	e.host = h
	e.kick = make(chan struct{}, 1)
	e.runners = map[string]*runner{}
	e.cache = map[string]cached{}
	if e.Max <= 0 {
		e.Max = 4
	}
	e.slots = make(chan struct{}, e.Max)
	if e.can() && e.Key != "" {
		var err error
		if e.Default, err = e.Default.complete(e.Key); err != nil {
			return fmt.Errorf("the server's model for chiefs of staff: %w", err)
		}
	}
	mux.HandleFunc("POST /v1/{org}/chief/create", h.Authed(e.handleCreate))
	mux.HandleFunc("POST /v1/{org}/chief/edit", h.Authed(e.handleEdit))
	mux.HandleFunc("POST /v1/{org}/chief/remove", h.Authed(e.handleRemove))
	mux.HandleFunc("POST /v1/{org}/chief/list", h.Authed(e.handleList))
	mux.HandleFunc("POST /v1/{org}/chief/tool", h.Authed(e.handleTool))
	e.ready = true
	return nil
}

func (e *Ext) idleAfter() time.Duration {
	if e.IdleAfter > 0 {
		return e.IdleAfter
	}
	return 10 * time.Minute
}

func (e *Ext) turnTimeout() time.Duration {
	if e.TurnTimeout > 0 {
		return e.TurnTimeout
	}
	return 20 * time.Minute
}

func (e *Ext) every() time.Duration {
	if e.Every > 0 {
		return e.Every
	}
	return 10 * time.Second
}

// can reports whether this server has what a chief runs on.
func (e *Ext) can() bool { return e.Deno != "" && e.Runtime != "" }

// recent returns the org's chiefs as read at most a few seconds ago: another server may have changed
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

// forget drops the org's chiefs as last read, after a change.
func (e *Ext) forget(org string) {
	e.mu.Lock()
	delete(e.cache, org)
	e.mu.Unlock()
}

// Front implements extensions.Fronter. A DM from a person goes to their own chief, when they have one;
// anything else said to the app goes to the org's front chief.
func (e *Ext) Front(org string, from extensions.Sender) (string, bool) {
	if !e.ready || !e.can() {
		return "", false
	}
	st := e.recent(org)
	names := make([]string, 0, len(st.Chiefs))
	for n := range st.Chiefs {
		names = append(names, n)
	}
	sort.Strings(names)
	pick := ""
	if from.Machine != "" && strings.HasPrefix(from.Channel, "D") {
		for _, n := range names {
			if c := st.Chiefs[n]; c.Personal && e.host.Owns(org, c.Owner, from.Machine) {
				pick = n
				break
			}
		}
	}
	if pick == "" {
		for _, n := range names {
			if c := st.Chiefs[n]; c.Front && !c.Personal {
				pick = n
				break
			}
		}
	}
	if pick == "" {
		return "", false
	}
	return AgentID(org, pick), true
}

// Reached implements extensions.Fronter: a chief may answer where it was asked, whatever channels it was
// given. This is told only of messages that were delivered to it, never of ones the app turned away.
func (e *Ext) Reached(org, agent, channel string) {
	machine, _, ok := pool.SplitID(agent)
	if !e.ready || channel == "" || !ok || !pool.IsChiefMachine(machine) {
		return
	}
	name := strings.TrimPrefix(machine, pool.ChiefPrefix)
	if c := e.recent(org).Chiefs[name]; c == nil || slices.Contains(c.Convos, channel) {
		return
	}
	err := e.update(org, name, func(c *chief) error {
		c.Convos = append(slices.DeleteFunc(c.Convos, func(ch string) bool { return ch == channel }), channel)
		if len(c.Convos) > maxConvos {
			c.Convos = c.Convos[len(c.Convos)-maxConvos:]
		}
		return nil
	})
	if err != nil {
		e.host.Log().Warn("chief", "org", org, "err", err)
	}
	e.forget(org)
}

// AsApp implements extensions.Fronter: chiefs post as the org's app itself.
func (e *Ext) AsApp(org, agent string) bool {
	if !e.ready {
		return false
	}
	machine, _, ok := pool.SplitID(agent)
	if !ok || !pool.IsChiefMachine(machine) {
		return false
	}
	name := strings.TrimPrefix(machine, pool.ChiefPrefix)
	return e.recent(org).Chiefs[name] != nil && agent == AgentID(org, name)
}

// MayReach implements extensions.Limiter: a chief posts in and reads only the channels it was given,
// the conversations people reached it in, and DMs with the people it may message.
func (e *Ext) MayReach(org, machine string, r extensions.Reach) error {
	if !e.ready || !pool.IsChiefMachine(machine) || r.Kind != "slack" {
		return nil
	}
	name := strings.TrimPrefix(machine, pool.ChiefPrefix)
	c, err := e.get(org, name)
	if err != nil {
		return fmt.Errorf("%s is not a chief of staff here", name)
	}
	tool := "message_slack"
	if r.Read {
		tool = "read_slack"
	}
	switch {
	case !c.has(tool):
		return fmt.Errorf("%s was not given %s", name, tool)
	case slices.Contains(c.Channels, All), slices.Contains(c.Channels, r.Channel), slices.Contains(c.Convos, r.Channel):
		return nil
	case r.User != "" && c.People == PeopleOrg:
		return nil
	case r.User != "" && r.UserMachine != "" && c.Owner != "" && e.host.Owns(org, c.Owner, r.UserMachine):
		return nil
	case r.User != "":
		return fmt.Errorf("%s messages only %s directly, and Slack user %s is not them", name, firstOf(c.OwnerName, "the person it works for"), r.User)
	}
	return fmt.Errorf("%s was not given Slack channel %s: it posts and reads only in the channels it was given and where people messaged it", name, r.Channel)
}

// Run implements extensions.Background: it runs every chief of every org, on whichever server gets to
// each first, until ctx ends.
func (e *Ext) Run(ctx context.Context) {
	if !e.ready || !e.can() {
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

// sync starts a runner for each chief, and stops the runners of chiefs that are gone.
func (e *Ext) sync(ctx context.Context) {
	live := map[string][2]string{}
	err := e.host.Each(Name, func(org string, data json.RawMessage) error {
		var st orgState
		if json.Unmarshal(data, &st) == nil && e.host.HasOrg(org) {
			for name := range st.Chiefs {
				live[runnerKey(org, name)] = [2]string{org, name}
			}
		}
		return nil
	})
	if err != nil {
		e.host.Log().Warn("chief", "err", err)
		return
	}
	var stopped []*runner
	e.mu.Lock()
	for k, r := range e.runners {
		if _, ok := live[k]; !ok {
			stopped = append(stopped, r)
			delete(e.runners, k)
		}
	}
	for k, on := range live {
		if e.runners[k] == nil && ctx.Err() == nil {
			e.runners[k] = e.newRunner(ctx, on[0], on[1])
		}
	}
	e.mu.Unlock()
	for _, r := range stopped {
		r.stop()
	}
}

// acquire takes a place for one more host, waiting for one when the server runs as many as it may.
// Chiefs whose host has nothing to do give theirs up.
func (e *Ext) acquire(ctx context.Context, asker *runner) error {
	for {
		select {
		case e.slots <- struct{}{}:
			return nil
		default:
		}
		e.mu.Lock()
		others := make([]*runner, 0, len(e.runners))
		for _, r := range e.runners {
			if r != asker {
				others = append(others, r)
			}
		}
		e.mu.Unlock()
		for _, r := range others {
			r.yield()
		}
		select {
		case e.slots <- struct{}{}:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (e *Ext) release() { <-e.slots }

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

// config is the model and key a chief runs with: the org's own, or else the server's.
func (e *Ext) config(c chief) (Model, string, error) {
	if c.KeySealed != "" {
		key, err := e.host.Unseal(c.KeySealed)
		return c.Model, key, err
	}
	if e.Key == "" {
		return Model{}, "", errors.New("this server has no model of its own for chiefs of staff; give a key with `context-drop chief edit NAME --key`")
	}
	return e.Default, e.Key, nil
}

// e2b is the E2B account a chief's computer is in: the org's own, or else the server's.
func (e *Ext) e2b(c chief) (*sandbox.E2B, error) {
	if c.E2BSealed != "" {
		key, err := e.host.Unseal(c.E2BSealed)
		if err != nil {
			return nil, err
		}
		own := sandbox.E2B{}
		if e.Sandbox != nil {
			own = *e.Sandbox
		}
		own.Key = key
		return &own, nil
	}
	if e.Sandbox == nil || e.Sandbox.Key == "" {
		return nil, errors.New("this server has no E2B account for chiefs' computers; give a key with `context-drop chief edit NAME --e2b-key`")
	}
	return e.Sandbox, nil
}

func (e *Ext) dir(org, name string) string { return filepath.Join(e.Dir, org, name) }

// launch is how a chief's host is started, before the model and the rest are filled in.
func (e *Ext) launch(org, name string) launch {
	// Org names do not begin with a dot, so the cache is no org's directory.
	return launch{Deno: e.Deno, Runtime: e.Runtime, Dir: e.dir(org, name), Cache: filepath.Join(e.Dir, ".cache")}
}

// Status is a chief of staff as `chief list` shows it.
type Status struct {
	Name string `json:"name"`
	// Agent is its ID in the org, and Running whether a server has it up now.
	Agent   string `json:"agent"`
	Running bool   `json:"running"`
	// Personal is set when it works for one person, Owner; Owner made it either way.
	Personal bool   `json:"personal"`
	Owner    string `json:"owner,omitempty"`
	Model
	// OwnKey is set when the org gave its own key for the model.
	OwnKey bool `json:"own_key"`
	// Machines are the machines it reads and messages agents on: "*" for every one, "mine" for its
	// person's.
	Machines []string `json:"machines"`
	People   string   `json:"people"`
	// Channels are the Slack channels it was given, as they were given.
	Channels []string `json:"channels"`
	Tools    []string `json:"tools"`
	Denied   []string `json:"denied"`
	Front    bool     `json:"front"`
	// Sandbox is set when it has a computer of its own; Box is the E2B sandbox once made.
	Sandbox bool   `json:"sandbox"`
	Box     string `json:"box,omitempty"`
	OwnE2B  bool   `json:"own_e2b"`
	// Waiting counts the messages it has not finished with, and Failed is why its model could not answer
	// the last one, if it could not.
	Waiting int       `json:"waiting"`
	Failed  string    `json:"failed,omitempty"`
	By      string    `json:"by,omitempty"`
	At      time.Time `json:"at,omitzero"`
}

// List is what `chief list` returns.
type List struct {
	// Available is whether this server can run chiefs of staff; ServerModel whether it has a model for
	// orgs that bring no key, and ServerSandbox an E2B account for orgs that bring none.
	Available     bool     `json:"available"`
	ServerModel   bool     `json:"server_model"`
	ServerSandbox bool     `json:"server_sandbox"`
	Chiefs        []Status `json:"chiefs"`
}

func (e *Ext) status(org string, c chief) Status {
	out := Status{Name: c.Name, Agent: AgentID(org, c.Name), Personal: c.Personal, Owner: c.OwnerName, Model: c.Model,
		OwnKey: c.KeySealed != "", Machines: c.Machines, People: c.People, Channels: c.ChannelNames, Tools: c.tools(),
		Denied: c.Denied, Front: c.Front, Sandbox: c.Sandbox, Box: c.Box, OwnE2B: c.E2BSealed != "",
		Waiting: len(c.Pending), By: c.By, At: c.At}
	if out.Machines == nil {
		out.Machines = []string{All}
		if c.Personal {
			out.Machines = []string{"mine"}
		}
	}
	if out.Channels == nil {
		out.Channels = []string{}
	}
	if out.Denied == nil {
		out.Denied = []string{}
	}
	if !out.OwnKey && e.Key != "" {
		out.Model = e.Default
	}
	if r := e.runner(org, c.Name); r != nil {
		out.Running, out.Failed = r.state()
	}
	return out
}

func (e *Ext) list(org string) (List, error) {
	st, err := e.all(org)
	if err != nil {
		return List{}, err
	}
	out := List{Available: e.can(), ServerModel: e.Key != "", ServerSandbox: e.Sandbox != nil && e.Sandbox.Key != "", Chiefs: []Status{}}
	for _, c := range st.Chiefs {
		out.Chiefs = append(out.Chiefs, e.status(org, *c))
	}
	sort.Slice(out.Chiefs, func(i, j int) bool { return out.Chiefs[i].Name < out.Chiefs[j].Name })
	return out, nil
}

func (e *Ext) handleList(w http.ResponseWriter, _ *http.Request, c extensions.Caller) {
	if !extensions.MachinesOnly(w, c) {
		return
	}
	out, err := e.list(c.Org)
	if err != nil {
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	extensions.WriteJSON(w, http.StatusOK, out)
}

// waitRunning waits a moment for this server to have a chief up.
func (e *Ext) waitRunning(ctx context.Context, org, name string, d time.Duration) {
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

// remove deletes a chief: its runner stops, its computer is thrown away, and with forget its
// conversation too. It reports whether there was one.
func (e *Ext) remove(org, name string, forget bool) (bool, error) {
	var gone *chief
	err := e.change(org, func(st *orgState) error {
		if gone = st.Chiefs[name]; gone == nil {
			return errNoChange
		}
		delete(st.Chiefs, name)
		return nil
	})
	if err != nil || gone == nil {
		return false, err
	}
	e.forget(org)
	e.mu.Lock()
	run := e.runners[runnerKey(org, name)]
	delete(e.runners, runnerKey(org, name))
	e.mu.Unlock()
	if run != nil {
		run.stop()
	}
	if gone.Box != "" {
		e.throwAway(org, *gone, gone.Box)
	}
	if forget {
		if err := e.forgetSession(org, name); err != nil {
			return true, err
		}
		_ = os.RemoveAll(e.dir(org, name))
	}
	e.wake()
	return true, nil
}

// throwAway kills a chief's computer, in the E2B account c had it in.
func (e *Ext) throwAway(org string, c chief, box string) {
	acct, err := e.e2b(c)
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err = acct.Kill(ctx, box)
		cancel()
	}
	if err != nil {
		e.host.Log().Warn("chief: its computer was not thrown away", "org", org, "chief", c.Name, "box", box, "err", err)
	}
}

// Disconnect implements extensions.Disconnecter: an owner removes the org's chiefs in the console, and
// an org that is deleted takes its chiefs with it.
func (e *Ext) Disconnect(_ context.Context, org string) (bool, error) {
	if !e.ready {
		return false, nil
	}
	st, err := e.all(org)
	if err != nil {
		return false, err
	}
	removed := false
	for name := range st.Chiefs {
		was, err := e.remove(org, name, true)
		if err != nil {
			return removed, err
		}
		removed = removed || was
	}
	return removed, nil
}

// Summary implements extensions.Summarizer, for the console.
func (e *Ext) Summary(_ context.Context, org string) extensions.Summary {
	out := extensions.Summary{Title: "Chiefs of Staff"}
	if !e.ready || !e.can() {
		out.Detail = "This server has no pi-durable to run them on."
		return out
	}
	l, err := e.list(org)
	if err != nil {
		out.Detail = "Could not read the org's chiefs of staff."
		return out
	}
	if len(l.Chiefs) == 0 {
		out.Setup = "context-drop chief create ops"
		return out
	}
	out.Connected = true
	var parts []string
	for _, c := range l.Chiefs {
		part := c.Name
		if c.Personal {
			part += " (" + c.Owner + "'s)"
		}
		if c.Failed != "" {
			part += ", whose model failed: " + oneLine(c.Failed, 80)
		}
		parts = append(parts, part)
	}
	out.Detail = strings.Join(parts, " · ")
	return out
}

func firstOf(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
