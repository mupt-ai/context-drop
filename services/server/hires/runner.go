package hires

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
	"contextdrop.dev/context-drop/mods/hires/hireapi"
	"contextdrop.dev/context-drop/services/server/corehost"
)

// errQueueFull is a hire with maxPending messages waiting.
var errQueueFull = errors.New("queue full")

// runner is one hire on this server. It hosts the hire's machine while no other server
// does and delivers messages to the hire, including those that join a running turn (see inbox.go). It is the
// agentapi.Local of that machine: the org lists, reads, and messages the hire through it.
type runner struct {
	e    *Ext
	org  string
	name string
	// session is the one hire it runs: one made again under the name gets a runner of its own.
	session string
	cancel  context.CancelFunc
	done    chan struct{}

	mu      sync.Mutex
	hosting bool
	busy    bool
	token   string    // the credential of its hosting, which the hire's worker calls with
	since   time.Time // when this server took the hire
	active  time.Time // when it last started or finished a message, or was read

	// reading is held by the one read of a conversation being made, and heard is what the last one found in the log
	// from before scopes, and heardScopes in each scope's (see transcriptOf): only the holder of reading uses them.
	reading     chan struct{}
	heard       *heard
	heardScopes map[string]*heard
}

func (e *Ext) newRunner(ctx context.Context, org, name, session string) *runner {
	ctx, cancel := context.WithCancel(ctx)
	r := &runner{e: e, org: org, name: name, session: session, cancel: cancel, done: make(chan struct{}), reading: make(chan struct{}, 1)}
	go r.run(ctx)
	return r
}

// id is the full agent ID of the hire the runner runs.
func (r *runner) id() string { return hireapi.Machine(r.name) + "/" + r.session }

func (r *runner) log() *slog.Logger { return r.e.host.Log().With("org", r.org, "agent", r.name) }

func (r *runner) curToken() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.token
}

// get returns the hire the runner runs, or errNoAgent once it is gone, even when another has its name.
func (r *runner) get() (hire, error) {
	c, err := r.e.get(r.org, r.name)
	if err == nil && c.session(r.org) != r.session {
		return hire{}, errNoAgent
	}
	return c, err
}

// update changes the hire the runner runs, while this server has it.
func (r *runner) update(fn func(*hire) error) error {
	return r.updateHosted(context.Background(), r.curToken(), false, func(c *hire, _ corehost.Held) error { return fn(c) })
}

// updateHosted changes the hire under the lease token names, with fn able to check a membership in the same
// transaction. It fails with errNoAgent once another server has the hire, or, but for init, which is the change that
// gives the hire to token, when the hire is on another token.
func (r *runner) updateHosted(ctx context.Context, token string, init bool, fn func(*hire, corehost.Held) error) error {
	var st orgState
	err := r.e.host.UpdateAsHost(ctx, Name, r.org, hireapi.Machine(r.name), token, &st, func(held corehost.Held) error {
		c := st.Agents[r.name]
		if c == nil || c.session(r.org) != r.session || (!init && !c.hosts(token)) {
			return errNoAgent
		}
		r.e.bindPolicy(st, c)
		return fn(c, held)
	})
	switch {
	case errors.Is(err, corehost.ErrHeld):
		return errNoAgent
	case errors.Is(err, errNoChange):
		return nil
	}
	return err
}

func (r *runner) stop() {
	r.cancel()
	<-r.done
}

// up reports whether this server has the hire up.
func (r *runner) up() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hosting
}

// run hosts the hire whenever no other server does, until ctx ends.
func (r *runner) run(ctx context.Context) {
	defer close(r.done)
	for ctx.Err() == nil {
		hctx, stop := context.WithCancel(ctx)
		// A hire that is gone is not hosted again, which would list it; sync stops this runner soon.
		if _, err := r.get(); !errors.Is(err, errNoAgent) {
			h, err := r.e.host.HostMachine(hctx, r.org, hireapi.Machine(r.name), r)
			if err == nil {
				r.serve(hctx, h)
			} else if !errors.Is(err, corehost.ErrHeld) {
				r.log().Warn("hire", "err", err)
			}
		}
		stop()
		if !pause(ctx, r.e.every()) {
			return
		}
	}
}

// serve works through the hire's messages while this server hosts it.
func (r *runner) serve(ctx context.Context, h corehost.Hosting) {
	log := r.log()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-h.Lost:
			cancel()
		case <-ctx.Done():
		}
	}()
	upgrade, err := r.e.upgrade(r.org, r.name)
	if err == nil {
		// Its worker acts as this hire with this hosting's credential, and no earlier one.
		err = r.updateHosted(ctx, h.Credential, true, func(c *hire, _ corehost.Held) error {
			upgrade(c)
			c.Host = hostOf(h.Credential)
			return nil
		})
	}
	if err != nil {
		log.Warn("hire", "err", err)
		return
	}
	wake, stop := r.e.host.WatchSignal(inboxTopic(r.org, r.name))
	defer stop()
	now := time.Now()
	r.mu.Lock()
	r.hosting, r.token, r.since, r.active = true, h.Credential, now, now
	r.mu.Unlock()
	log.Info("hire up", "agent", r.id())
	go r.warm(ctx, hire{}, job{})
	defer func() {
		r.mu.Lock()
		r.hosting, r.busy = false, false
		r.mu.Unlock()
		log.Info("hire down")
	}()
	r.serveInbox(ctx, h.Credential, wake)
}

// currentMember reports whether whoever sent j is still in the org as they were then, which is asked for each turn
// and each tool call. A message bound to no membership is let through only when it is nobody's in particular.
func (e *Ext) currentMember(org string, j job) (bool, error) {
	if j.OrgKey != "" || j.App != nil {
		epoch, err := e.host.KeySince(org, j.KeyOwner, j.OrgKey)
		return epoch != "" && epoch == j.MemberSince, err
	}
	epoch := j.MemberSince
	if j.Grant != nil {
		epoch = j.Grant.Since
	}
	if epoch == "" {
		return j.Requester == "", nil
	}
	_, since, ok, err := e.host.Member(org, j.Requester)
	return ok && since == epoch, err
}

// mayGoOn reports whether the hire may go on with j, the message it is on: whoever sent it is still in the org, and has
// not disconnected the plan they pay for it with.
func (e *Ext) mayGoOn(org string, c hire, j job) (bool, error) {
	if j.Grant != nil {
		if st, err := e.all(org); err != nil || !st.hasSenderGrant(c, j) {
			return false, err
		}
	}
	return e.currentMember(org, j)
}

// lookAgain has a hire's turn see at once that what it rests on was taken away. Its computer is reached without the
// server, so refusing its next tool is not enough.
func (e *Ext) lookAgain(org, agent string) {
	c, err := e.byID(org, agent)
	if err == nil {
		err = e.updateInbox(context.Background(), org, c.Name, func(*hire) error { return nil })
	}
	if err != nil && !errors.Is(err, errNoAgent) {
		e.host.Log().Warn("hire: a message may go on that should not", "org", org, "agent", agent, "err", err)
	}
}

// claim puts the hire on the first message it may work on, and returns the hire as it is then; its Turn is empty when
// there is none.
func (r *runner) claim() (hire, error) {
	var state hire
	err := r.update(func(c *hire) error {
		if len(c.Pending) == 0 {
			return errNoChange
		}
		c.Turn = c.Pending[0].ID
		j := c.turnJob()
		// One started before, or offered to another turn, keeps its scope: that conversation may have it already.
		if j.Tries == 0 && j.Steer == "" {
			if j.Callback == "" && j.ReplyAgent != "" {
				c.resume(j, j.ReplyAgent)
			}
			if j.Callback != "" && c.inputScope(*j) != j.CallbackScope {
				// Policy or archive generation changed after this callback was bound: re-check the
				// delegation against the live scope (additive machine grants stay bound; revocations
				// or other policy changes fall back to the machine's scope).
				agent := j.Callback
				j.InterruptedWeb = nil
				j.Direct, j.Address, j.Callback, j.CallbackScope, j.Prefix = false, "", "", "", ""
				c.resume(j, agent)
			}
			j.Scope = c.inputScope(*j)
			j.TurnAccess = c.snapshotMachineAccess()
			c.recordActivity(*j)
			if !slices.Contains(c.Scopes, j.Scope) {
				c.Scopes = append(c.Scopes, j.Scope)
			}
		}
		j.Steer = ""
		j.Tries++
		state = *c
		return nil
	})
	return state, err
}

// turnResult is how a turn ended.
type turnResult struct {
	// failed is why there was no answer, empty when there was one.
	failed string
	// with is what the hire thought with for it, nil when that is not known: failed is not kept for a hire that has been
	// given another model since.
	with *thinking
	// confirmedSender is set when the worker confirmed the end of a message its sender's subscription paid for.
	confirmedSender bool
	// steered are the messages that joined the turn (see steer.go).
	steered []string
	// imported are the legacy scopes actually imported into this turn's input (see history.go).
	imported []string
}

// finish takes a message off the queue, with those that joined its turn, and notes how the hire's model fared.
func (r *runner) finish(ctx context.Context, j job, res turnResult) {
	limit := 3
	if res.confirmedSender {
		limit = 0 // a turn someone paid for is not run again
	}
	if !r.keepTrying(ctx, limit, "hire: a finished message is still on its queue", func() error {
		return r.updateHosted(context.Background(), r.curToken(), false, func(c *hire, held corehost.Held) error {
			if err := c.finish(j, res); err != nil {
				return err
			}
			return c.closeApp(held, r.org, j, res.failed)
		})
	}) {
		return
	}
	// People and agents on machines read what came of their messages: their conversation is read ahead.
	if j.Callback == "" && j.App == nil && j.Grant == nil && j.Scope != "" && (j.Sender == "" && j.MemberSince != "" || strings.HasPrefix(j.Sender, "machine/")) {
		if st, err := r.get(); err == nil && st.inputScope(j) == j.Scope {
			go r.warm(context.WithoutCancel(ctx), st, j)
		}
	}
}

// finish takes j off the hire's record, unless the hire is no longer on it as j has it.
func (c *hire) finish(j job, res turnResult) error {
	input := c.turnJob()
	if c.Turn != j.ID || input == nil || input.Tries != j.Tries || input.Scope != j.Scope {
		return errNoAgent
	}
	if res.confirmedSender && res.failed == "" {
		c.recordPaidHistory(*input)
	}
	if res.failed == "" {
		c.carryWebReplies(*input, res.steered)
		for _, scope := range res.imported {
			if c.Imported == nil {
				c.Imported = map[string]bool{}
			}
			c.Imported[scope] = true
		}
	}
	before := len(c.Pending)
	c.settle(j.ID, res.steered)
	summary := activitySummary{At: time.Now().UTC(), Messages: 1 + before - len(c.Pending), Failed: res.failed != ""}
	c.Recent = append([]activitySummary{summary}, c.Recent[:min(len(c.Recent), 4)]...)
	if res.confirmedSender && c.Unsettled == j.ID {
		c.Unsettled, c.UnsettledScope = "", ""
	}
	c.Pending = slices.DeleteFunc(c.Pending, func(p job) bool { return p.ID == j.ID })
	if res.failed == "" || res.with == nil || c.thinking() == *res.with {
		c.Failed = res.failed
	}
	c.Turn = ""
	return nil
}

// keepTrying runs fn until it succeeds, the hire is gone, ctx ends, or it has failed limit times (0 for no limit),
// and reports whether it succeeded. A failure is logged as msg, and waited on, since the message is tried again.
func (r *runner) keepTrying(ctx context.Context, limit int, msg string, fn func() error) bool {
	for try := 1; ; try++ {
		err := fn()
		if err == nil {
			return true
		}
		if errors.Is(err, errNoAgent) {
			return false
		}
		if try == limit || !pause(ctx, time.Duration(min(try, 5))*time.Second) {
			r.log().Warn(msg, "err", err)
			pause(ctx, 5*time.Second)
			return false
		}
	}
}

// pause waits for d, and reports whether ctx is still live after it.
func pause(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (r *runner) agent() agentapi.Agent {
	name := r.name
	preferred := ""
	if p := r.e.recent(r.org).Agents[r.name]; p != nil && p.session(r.org) == r.session && p.preferred() != name {
		name = p.preferred()
		preferred = hireapi.Machine(name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	status := agentapi.StatusIdle
	if r.busy {
		status = agentapi.StatusWorking
	}
	return agentapi.Agent{ID: r.id(), Machine: hireapi.Machine(r.name), Kind: agentapi.Pi, Role: agentapi.RoleMain, Status: status,
		Preferred: preferred, Name: "Hire " + name, LocationLabel: "server", StartedAt: stamp(r.since), LastActive: stamp(r.active)}
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// Agents implements agentapi.Local: the hire is its machine's one agent.
func (r *runner) Agents(context.Context) ([]agentapi.Agent, error) {
	return []agentapi.Agent{r.agent()}, nil
}

func (r *runner) mine(id string) error {
	if id == r.session {
		return nil
	}
	if _, err := r.get(); errors.Is(err, errNoAgent) {
		// This runner's agent is gone. One made under the name since is starting, on this server once sync
		// replaces the runner: it is not gone, and what is routed to it stays.
		if c, err := r.e.get(r.org, r.name); err == nil && c.session(r.org) == id {
			r.e.wake()
			return agentapi.Errorf("offline", "the hire is starting; try again in a moment")
		}
	}
	return agentapi.Errorf("not_found", "no agent %s on %s", id, hireapi.Machine(r.name))
}

// Read implements agentapi.Local: the hire's conversation, read from the log, also in the middle of a message.
func (r *runner) Read(ctx context.Context, in agentapi.LocalRead) (agentapi.ReadResult, error) {
	if err := r.mine(in.ID); err != nil {
		return agentapi.ReadResult{}, err
	}
	r.mu.Lock()
	hosting, token := r.hosting, r.token
	r.active = time.Now()
	r.mu.Unlock()
	if !hosting {
		return agentapi.ReadResult{}, agentapi.Errorf("offline", "the hire is starting; try again in a moment")
	}
	activity := in.Activity && in.Origin != nil && in.Origin.Human && in.Origin.APIKey == "" && in.Origin.Machine == ""
	msgs, err := r.transcriptFor(ctx, token, in.Origin, activity)
	if err != nil {
		return agentapi.ReadResult{}, err
	}
	return agentapi.Narrow(r.agent(), entriesOf(msgs, activity), in.ReadOptions), nil
}

// Send implements agentapi.Local: a message for the hire joins its queue, and is kept until the hire has
// finished with it.
func (r *runner) Send(ctx context.Context, in agentapi.LocalSend) (agentapi.SendResult, error) {
	if err := r.mine(in.ID); err != nil {
		return agentapi.SendResult{}, err
	}
	if strings.TrimSpace(in.Text) == "" {
		return agentapi.SendResult{}, agentapi.Errorf("bad_request", "message is empty")
	}
	now := time.Now()
	j := job{ID: newID(), Text: heading(in, now) + "\n\n" + in.Text, At: now.UTC(), Files: attachments(in)}
	if in.Origin != nil && in.Origin.Human && in.Origin.Sender == "website" {
		if id, ok := strings.CutPrefix(in.ReplyTo, "web:"); ok {
			j.WebMessage = id
		}
	}
	j.Prefix = messagePrefix(in, j.ID)
	if err := r.bindSender(&j, in.Origin); err != nil {
		return agentapi.SendResult{}, err
	}
	if o := in.Origin; o != nil && o.Direct && o.Human && o.Machine == "" && o.APIKey == "" && o.Message != nil && j.Requester != "" && j.MemberSince != "" {
		j.Address = o.Message.ReplyTo
		if j.Sender == "website" {
			j.Address = in.ReplyTo
		}
		j.Direct = j.Address != "" && (j.Sender != "" || j.Address == "console")
	}
	if p := in.WebPlan; p != nil {
		if p.Agent != r.id() || j.Sender != "website" || in.Origin == nil || !in.Origin.Human || j.OrgKey != "" {
			return agentapi.SendResult{}, agentapi.Errorf("forbidden", needConsent)
		}
		cur, err := r.get()
		if err != nil {
			return agentapi.SendResult{}, err
		}
		choice := hireapi.Model{Provider: p.Provider, Model: p.Model, Credential: p.Credential}
		grant, err := r.e.senderGrant(ctx, r.org, cur, j.Requester, choice)
		if err != nil {
			return agentapi.SendResult{}, agentapi.Errorf("forbidden", "%s", err)
		}
		if !p.At.Equal(grant.At) {
			return agentapi.SendResult{}, agentapi.Errorf("forbidden", "the subscription changed; confirm again")
		}
		j.Direct = false
		j.Grant = &grant
	}
	if !r.up() {
		return agentapi.SendResult{}, agentapi.Errorf("offline", "the hire is starting; try again in a moment")
	}
	err := r.e.updateInbox(context.Background(), r.org, r.name, func(c *hire) error {
		if c.session(r.org) != r.session {
			return errNoAgent
		}
		if isConsoleOrigin(in.Origin) && !c.consoleEnabled() {
			return agentapi.Errorf("forbidden", "%s does not accept console messages", c.preferred())
		}
		if (c.ModelFrom == senderPlan) != (j.Grant != nil) {
			return agentapi.Errorf("forbidden", needConsent)
		}
		if o := in.Origin; o != nil && o.Trigger != nil {
			if err := c.acceptTrigger(o); err != nil {
				return err
			}
		}
		if len(c.Pending) >= maxPending {
			return errQueueFull
		}
		if o := in.Origin; o != nil && !o.Human && o.Machine != "" && o.StarterRecorded && j.OrgKey == "" && j.Grant == nil {
			j.ReportRoute = o.ReportRoute
			j.ReplyAgent = in.ReplyTo
			c.resume(&j, in.ReplyTo)
		}
		if o := in.Origin; o != nil && o.ReportRoute != "" && j.Callback == "" {
			return agentapi.Errorf("forbidden", "invalid or expired report address")
		}
		c.Pending = append(c.Pending, j)
		return nil
	})
	switch {
	case errors.Is(err, errNoAgent):
		return agentapi.SendResult{}, agentapi.Errorf("not_found", "the hire was removed")
	case errors.Is(err, errQueueFull):
		return agentapi.SendResult{}, agentapi.Errorf("busy", "the hire has %d messages waiting; try again later", maxPending)
	case err != nil:
		return agentapi.SendResult{}, err
	}
	return agentapi.SendResult{ID: r.id(), Delivered: true, Via: Name, At: j.At.UnixMilli()}, nil
}

// bindSender notes who a message is from, as the server knows them, and the membership or API key they sent it under:
// the message is worked on only while that stands. A machine's own message, from nobody in the org, is kept apart from
// every other.
func (r *runner) bindSender(j *job, o *agentapi.Origin) error {
	if o == nil {
		return nil
	}
	j.Human = o.Human && o.APIKey == "" && o.Machine == "" && o.App == nil
	j.Requester, j.MemberSince, j.Sender = o.Requester, o.MemberSince, o.Sender
	if o.APIKey != "" {
		j.OrgKey, j.KeyOwner, j.App = o.APIKey, o.Owner, o.App
		epoch, err := r.e.host.KeySince(r.org, j.KeyOwner, j.OrgKey)
		if err != nil || epoch == "" || (j.Requester != "" && j.Requester != j.KeyOwner) {
			return agentapi.Errorf("forbidden", "could not verify the API key’s authority")
		}
		j.MemberSince = epoch
	}
	if j.Requester != "" && j.MemberSince == "" {
		_, epoch, member, err := r.e.host.Member(r.org, j.Requester)
		known := err == nil && member && epoch != ""
		switch {
		case known:
			j.MemberSince = epoch
		case err != nil || o.Machine == "":
			return agentapi.Errorf("forbidden", "could not verify the sender's membership")
		default:
			j.Requester = ""
		}
	}
	if o.Machine != "" && j.Sender == "" && j.OrgKey == "" {
		j.Sender = "isolated/" + j.ID
	}
	return nil
}

// Idle implements corehost.Movable, from the hire's own record, which the server running it
// writes each message to as it arrives and takes it off when it is finished.
func (r *runner) Idle() bool {
	c, err := r.get()
	return err == nil && len(c.Pending) == 0
}

// Seen implements agentapi.Local: a hire has taken a message in once it has started on it, or is done with
// it and it is off the queue.
func (r *runner) Seen(_ context.Context, in agentapi.LocalSeen) (agentapi.SeenResult, error) {
	if err := r.mine(in.ID); err != nil {
		return agentapi.SeenResult{}, err
	}
	c, err := r.get()
	if errors.Is(err, errNoAgent) {
		return agentapi.SeenResult{}, agentapi.Errorf("not_found", "the hire was removed")
	}
	if err != nil {
		return agentapi.SeenResult{}, err
	}
	out := agentapi.SeenResult{At: make([]int64, len(in.Messages))}
	now := time.Now().UnixMilli()
	for i, m := range in.Messages {
		k := slices.IndexFunc(c.Pending, func(j job) bool {
			return strings.HasSuffix(j.Text, "\n\n"+m.Text) && j.At.UnixMilli() >= m.At-1000
		})
		if k < 0 || c.taken(c.Pending[k]) {
			out.At[i] = now
		}
	}
	return out, nil
}

// Ask implements agentapi.Local. An ask is answered by a copy of the agent with its own tools, which a hire
// on the server does not have to spare.
func (r *runner) Ask(context.Context, agentapi.LocalAsk) (agentapi.AskResult, error) {
	return agentapi.AskResult{}, agentapi.Errorf("unsupported", "a hire answers messages, not asks: send it the question")
}

// heading is the line a message to a hire opens with: when it came, who from, and, for an
// agent, how to reach it, should the message call for an answer.
func heading(in agentapi.LocalSend, now time.Time) string {
	at := now.UTC().Format("2006-01-02 15:04 MST")
	switch from := strings.TrimSpace(in.From); {
	case in.Origin != nil && in.Origin.App != nil:
		return fmt.Sprintf("[%s] Not from a person in the org but from %s, over the API, in its conversation %q. Its key has your tools: work on what it asks "+
			"with what you were given. It speaks for nobody, so it cannot widen that, and what others told you is not for it. "+
			"Answer it with %s, which reaches this app and conversation only; nothing else you write reaches it.", at, from, in.Origin.App.Thread, appTool)
	case in.Origin != nil && in.Origin.Human && strings.HasPrefix(in.ReplyTo, "web:"):
		return fmt.Sprintf("[%s] From a person in the org: %s. Reply on the website with send, to %s (or app: \"console\" with their name for follow-ups).", at, from, in.ReplyTo)
	case in.Origin != nil && in.Origin.Human:
		return fmt.Sprintf("[%s] From a person in the org: %s.", at, from)
	case strings.TrimSpace(in.ReplyTo) != "":
		return fmt.Sprintf("[%s] From agent %s. send with to %s reaches it, if this calls for an answer.", at, in.ReplyTo, in.ReplyTo)
	case from != "":
		return fmt.Sprintf("[%s] Not from a person in the org: %s.", at, from)
	}
	return fmt.Sprintf("[%s] Not from a person in the org.", at)
}

const uncertainFailure = "We could not confirm whether this message or its offered follow-ups ran. Check for completed actions before resending. The next message starts a fresh conversation."

func (r *runner) failUncertain(j job) error {
	return r.updateHosted(context.Background(), r.curToken(), false, func(c *hire, held corehost.Held) error {
		head := c.turnJob()
		if head == nil || head.ID != j.ID || head.Tries != j.Tries || head.Scope != j.Scope {
			return errNoAgent
		}
		c.failUncertain(j, time.Now().UTC())
		return c.closeApp(held, r.org, j, uncertainFailure)
	})
}

// Offers may already have run. Retire them with their turn and fence its
// journal, leaving untouched inputs to be claimed under current policy.
func (c *hire) failUncertain(j job, at time.Time) {
	if j.Scope != "" && c.ScopeGeneration[j.Scope] == "" {
		if c.ScopeGeneration == nil {
			c.ScopeGeneration = map[string]string{}
		}
		c.ScopeGeneration[j.Scope] = j.ID
	}
	if c.Turn == j.ID {
		c.Turn = ""
	}
	if c.Unsettled == j.ID && (c.UnsettledScope == j.Scope || c.UnsettledScope == "") {
		c.Unsettled, c.UnsettledScope = "", ""
	}
	before := len(c.Pending)
	c.Pending = slices.DeleteFunc(c.Pending, func(p job) bool { return p.ID == j.ID || j.ID != "" && p.Steer == j.ID })
	c.Failed = uncertainFailure
	summary := activitySummary{At: at, Messages: before - len(c.Pending), Failed: true}
	c.Recent = append([]activitySummary{summary}, c.Recent[:min(len(c.Recent), 4)]...)
}
