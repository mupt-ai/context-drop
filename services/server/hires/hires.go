// Package hires gives an org hires: agents that are always there, on the server rather than
// on anyone's computer. An org has none until someone makes one.
//
// A hire is the org's: everyone in it messages one, and its owners make them, and choose what each is given: the
// machines whose agents it reads and messages, the channels it posts in and reads, and its tools.
// Each has a computer of its own (an E2B sandbox), and thinks on pi-durable, in the agents' worker (see
// worker.go), as one more agent in the org, `agent-<name>`, listed, read, and messaged like any other.
// A hire acts for whoever sent the message it is
// on, and reaches the org only through its tools, each checked here against what it was given. People hear
// from it only when it calls one that messages them.
//
// Nothing else in the server knows about hires. They are hosted through the Extension interface, take
// what people say through sdk.Fronter, are limited through sdk.Limiter, and live in
// presence as machines the server hosts. The console has a page of its own for them (see web.go).
package hires

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/services/server/corehost"
)

// Name is the extension's name and the start of its routes.
const Name = "agents"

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
	SenderPlans bool
	// Default is the model for hires whose org brings no key of its own, and Key its key. Without a
	// key, every org brings its own.
	Default hireapi.Model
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
	// TurnTimeout bounds the work one message sets off (default 20 minutes). One that joins a turn starts it again, up to
	// twice the time in all.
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

	// refreshing holds one lock for each subscription being renewed, by where it is kept (see subLock).
	refreshing sync.Map

	// subs are the kinds of subscription the worker signs people in to, as it last said, until subUntil.
	subMu    sync.Mutex
	subs     []hireapi.SubKind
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

// Name implements sdk.Extension.
func (e *Ext) Name() string { return Name }

// Owns implements sdk.Extension. A hire is an agent, messaged by its ID like any other, so it
// owns no kind of send target.
func (e *Ext) Owns(string) bool { return false }

// Send implements sdk.Extension.
func (e *Ext) Send(context.Context, sdk.Caller, string, string, string, string) (agentapi.SendResult, *agentapi.Error) {
	return agentapi.SendResult{}, agentapi.Errorf("unsupported", "message a hire by its agent ID")
}

// Register implements sdk.Extension.
func (e *Ext) Register(mux *http.ServeMux, h sdk.Host) error {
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
		if e.Default, err = complete(e.Default, e.Key); err != nil {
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
	mux.HandleFunc("POST /v1/{org}/agents/log/open", h.Authed(e.handleLogOpen))
	mux.HandleFunc("POST /v1/{org}/agents/log/commit", h.Authed(e.handleLogCommit))
	mux.HandleFunc("POST /v1/{org}/agents/credentials/list", h.Authed(e.handleCredsList))
	mux.HandleFunc("POST /v1/{org}/agents/credentials/set", h.Authed(e.handleCredsSet))
	mux.HandleFunc("POST /v1/{org}/agents/credentials/remove", h.Authed(e.handleCredsRemove))
	mux.HandleFunc("POST /v1/{org}/agents/credentials/connect", h.Authed(e.handleSubConnect))
	mux.HandleFunc("POST /v1/{org}/agents/credentials/connect/finish", h.Authed(e.handleSubFinish))
	e.registerWeb(mux, h)
	e.ready = true
	return nil
}

func (e *Ext) turnTimeout() time.Duration { return orDefault(e.TurnTimeout, 20*time.Minute) }
func (e *Ext) retry() time.Duration       { return orDefault(e.Retry, 10*time.Second) }
func (e *Ext) every() time.Duration       { return orDefault(e.Every, 10*time.Second) }

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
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

// Run implements sdk.Background: it runs every hire of every org, on whichever server gets to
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

// ConsoleEnabled reports whether the hire identified by full agent ID accepts new console DMs.
func (e *Ext) ConsoleEnabled(org, agent string) bool {
	st, err := e.all(org)
	if err != nil {
		return true
	}
	for _, c := range st.Agents {
		if c.id(org) == agent {
			return c.consoleEnabled()
		}
	}
	return true
}

// ActiveWebTyping returns convID -> originating web message ID for hires on a hosted runner currently running
// a turn that has a console web-DM message of userID's.
func (e *Ext) ActiveWebTyping(org, userID string) map[string]string {
	if userID == "" {
		return nil
	}
	st, err := e.all(org)
	if err != nil {
		return nil
	}
	var out map[string]string
	for _, c := range st.Agents {
		if c.Turn == "" || !e.host.Hosted(org, hireapi.Machine(c.Name)) {
			continue
		}
		t := c.turnJob()
		if t == nil {
			continue
		}
		for _, j := range c.inTurn(*t, nil) {
			if j.Sender != "website" || j.WebMessage == "" || j.Requester != userID {
				continue
			}
			if out == nil {
				out = map[string]string{}
			}
			out[agentapi.ConversationID(userID, c.id(org))] = j.WebMessage
		}
	}
	return out
}

func isConsoleOrigin(o *agentapi.Origin) bool {
	if o == nil || !o.Human || o.APIKey != "" || o.Machine != "" {
		return false
	}
	return o.Sender == "website" || (o.Message != nil && o.Message.Source == "web")
}
