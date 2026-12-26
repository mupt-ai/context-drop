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

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/corehost"
	"contextdrop.dev/context-drop/internal/pool"
)

// runner is one hire on this server. It hosts the hire's machine while no other server
// does, takes the messages sent to its agent, and gives them to the hire one at a time. It is the
// pool.Local of that machine: the org lists, reads, and messages the hire through it.
type runner struct {
	e    *Ext
	org  string
	name string
	// session is the one hire it runs: one made again under the name gets a runner of its own.
	session string
	cancel  context.CancelFunc
	done    chan struct{}
	wake    chan struct{}

	mu      sync.Mutex
	hosting bool
	queue   []job
	busy    bool
	token   string
	since   time.Time // when this server took the hire
	active  time.Time // when it last started or finished a message, or was read
	failed  string

	// reading is held by the one read of the conversation being made, and heard is what the last one found
	// (see transcript): only the holder of reading uses heard.
	reading chan struct{}
	heard   *heard
}

func (e *Ext) newRunner(ctx context.Context, org, name, session string) *runner {
	ctx, cancel := context.WithCancel(ctx)
	r := &runner{e: e, org: org, name: name, session: session, cancel: cancel, done: make(chan struct{}), wake: make(chan struct{}, 1), reading: make(chan struct{}, 1)}
	go r.run(ctx)
	return r
}

// id is the full agent ID of the hire the runner runs.
func (r *runner) id() string { return Machine(r.name) + "/" + r.session }

// get returns the hire the runner runs, or errNoAgent once it is gone, even when another has its name.
func (r *runner) get() (hire, error) {
	c, err := r.e.get(r.org, r.name)
	if err == nil && c.session(r.org) != r.session {
		return hire{}, errNoAgent
	}
	return c, err
}

// update changes the hire the runner runs, as get finds it.
func (r *runner) update(fn func(*hire) error) error {
	return r.e.update(r.org, r.name, func(c *hire) error {
		if c.session(r.org) != r.session {
			return errNoAgent
		}
		return fn(c)
	})
}

func (r *runner) stop() {
	r.cancel()
	<-r.done
}

func (r *runner) poke() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// state reports whether this server has the hire up, and why its model last failed.
func (r *runner) state() (up bool, failed string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hosting, r.failed
}

// run hosts the hire whenever no other server does, until ctx ends.
func (r *runner) run(ctx context.Context) {
	defer close(r.done)
	for ctx.Err() == nil {
		hctx, stop := context.WithCancel(ctx)
		// A hire that is gone is not hosted again, which would list it; sync stops this runner soon.
		if _, err := r.get(); !errors.Is(err, errNoAgent) {
			h, err := r.e.host.HostMachine(hctx, r.org, Machine(r.name), r)
			if err == nil {
				r.serve(hctx, h)
			} else if !errors.Is(err, corehost.ErrHeld) {
				r.e.host.Log().Warn("hire", "org", r.org, "agent", r.name, "err", err)
			}
		}
		stop()
		select {
		case <-ctx.Done():
		case <-time.After(r.e.every()):
		}
	}
}

// errKeyWithdrawn stops an app's message whose key was revoked while the agent worked on it.
var errKeyWithdrawn = errors.New("the API key was revoked")

// watchKey stops an app's message, by withdraw, once its key is revoked, until ctx ends. A tool call through the
// server is refused then anyway (mayCallNow), but the agent's computer the worker reaches itself, so the message
// is stopped rather than left to use it. It watches every app's message from its start, checking at once and then
// every few seconds, so a key revoked before the first check is caught as well. A read that fails is no reason to
// stop the message, or to stop watching it.
func (r *runner) watchKey(ctx context.Context, ref apiRef, withdraw context.CancelCauseFunc) {
	every := min(r.e.every(), 2*time.Second)
	for {
		c, err := r.get()
		if errors.Is(err, errNoAgent) {
			return // the agent itself is gone: the runner stops
		}
		if err == nil && c.key(ref.Key) == nil {
			withdraw(errKeyWithdrawn)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// serve works through the hire's messages while this server hosts it.
func (r *runner) serve(ctx context.Context, h corehost.Hosting) {
	log := r.log()
	// Its worker acts as this hire with this hosting's credential, and no earlier one.
	err := r.update(func(c *hire) error {
		c.Host = hostOf(h.Credential)
		return nil
	})
	if err != nil {
		log.Warn("hire", "err", err)
		return
	}
	st, err := r.get()
	if err != nil {
		log.Warn("hire", "err", err)
		return
	}
	r.mu.Lock()
	r.hosting, r.token, r.since, r.active = true, h.Credential, time.Now(), time.Now()
	r.queue = slices.Clone(st.Pending)
	r.mu.Unlock()
	log.Info("hire up", "agent", r.id(), "waiting", len(st.Pending))
	go r.warm(ctx)
	defer func() {
		r.mu.Lock()
		r.hosting, r.queue, r.busy = false, nil, false
		r.mu.Unlock()
		log.Info("hire down")
	}()
	tick := time.NewTicker(r.e.every())
	defer tick.Stop()
	for {
		// Some messages are queued in the hire's record alone, by whichever server took them (an
		// app's, see api.go): they join this queue here, between messages, never in the middle of one.
		r.refill()
		r.mu.Lock()
		var next job
		waiting := len(r.queue) > 0
		if waiting {
			next, r.busy = r.queue[0], true
		}
		r.mu.Unlock()
		if !waiting {
			select {
			case <-ctx.Done():
				return
			case <-h.Lost:
				log.Info("another server took the hire")
				return
			case <-r.wake:
			case <-tick.C:
			}
			continue
		}
		r.work(ctx, next)
		r.mu.Lock()
		r.busy, r.active = false, time.Now()
		r.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		go r.warm(ctx)
	}
}

// currentMember checks the same membership on each dispatch and tool call.
// Sender-funded jobs also verify this epoch with the subscription grant.
func (e *Ext) currentMember(org string, j job) (bool, error) {
	epoch := j.MemberSince
	if j.Grant != nil {
		epoch = j.Grant.Since
	}
	if epoch == "" {
		return true, nil
	}
	_, since, ok, err := e.host.Member(org, j.Requester)
	return ok && since == epoch, err
}

// work gives the hire one message and finishes it. When it returns with ctx live, the message is off
// the queue, answered or given up on, unless the hire's storage could not be written: then it stays
// queued, and serve gives it to work again after a pause.
func (r *runner) work(ctx context.Context, j job) {
	log := r.log()
	// Each start is counted before it is made, so a message that stops the server every time is given up
	// on rather than started forever.
	tries, state, err := r.started(j)
	switch {
	case err != nil:
		// The message stays queued, and serve gives it to work again after a pause.
		log.Warn("hire", "err", err)
		pause(ctx, 5*time.Second)
		return
	case tries == 0: // the hire was removed meanwhile
		r.unqueue(j)
		return
	}
	r.mu.Lock()
	token := r.token
	r.mu.Unlock()
	j = *state.turnJob()
	if state.ModelFrom == senderPlan && state.Unsettled != "" && r.reconcileSender(ctx, state, j, token) {
		return
	}
	if tries > maxTries {
		log.Warn("hire: gave up on a message", "tries", maxTries)
		why := fmt.Sprintf("gave up on a message after starting it %d times", maxTries)
		r.finish(ctx, j, why, nil, false)
		return
	}
	wctx, withdraw := context.WithCancelCause(ctx)
	tctx, cancel := context.WithTimeout(wctx, r.e.turnTimeout())
	if j.API != nil {
		go r.watchKey(tctx, *j.API, withdraw)
	}
	failed, with, confirmedSender, steered, err := r.turn(tctx, j, token, tries)
	cancel()
	withdraw(nil)
	switch {
	case confirmedSender:
		// The worker confirmed durable completion. Retry only the queue write,
		// not the model call or grant resolution, even if the sender disconnects.
		r.finish(ctx, j, failed, &with, true)
	case ctx.Err() != nil:
		// The server is stopping, or lost the hire. The turn is left as it is: the log holds how far it
		// got, and the next server carries on from there.
		return
	case err != nil && errors.Is(context.Cause(wctx), errKeyWithdrawn):
		log.Info("hire: an app's message was stopped: its key was revoked")
		r.finish(ctx, j, "the API key this message came with was revoked, so the message was stopped", nil, false)
	case errors.Is(err, context.DeadlineExceeded):
		log.Warn("hire: a message ran too long and was stopped", "after", r.e.turnTimeout())
		r.finish(ctx, j, "a message ran longer than "+r.e.turnTimeout().String()+" and was stopped", nil, false)
	case errors.Is(err, extensionapi.ErrWritten):
		// Another server wrote the conversation's next place: it has the hire now.
		log.Warn("hire: another server is writing its conversation")
		pause(ctx, r.e.every())
	case err != nil:
		// The worker was not there, or failed; it picks the message up from the log. Each try is counted, so
		// the wait grows with them: a worker that is starting or being replaced gets some time.
		log.Warn("hire: a message was not finished", "err", err, "try", tries)
		pause(ctx, time.Duration(tries)*r.e.retry())
	default:
		if failed != "" {
			log.Warn("hire: a message got no answer", "why", oneLine(failed, 300))
		}
		r.finish(ctx, j, failed, &with, false, steered...)
	}
}

// refill adds to the queue the messages in the hire's record that are not on it. Only serve
// calls it, between messages, so a message finish took off the record is never put back.
func (r *runner) refill() {
	st, err := r.e.get(r.org, r.name)
	if err != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queue = inOrder(st.Pending, r.queue)
}

// inOrder is the queue in the record's order, which is the order its messages came in, whichever server
// took them: an app's message waiting there is answered before one sent here after it. One queued here
// since the record was read goes last.
func inOrder(record, queue []job) []job {
	out := slices.Clone(record)
	for _, j := range queue {
		if !slices.ContainsFunc(out, func(q job) bool { return q.ID == j.ID }) {
			out = append(out, j)
		}
	}
	return out
}

// started counts one more start of a message, and returns how many it has had: none when the message
// is no longer the hire's to answer. The message is the hire's turn from then on.
func (r *runner) started(j job) (int, hire, error) {
	var state hire
	tries := 0
	err := r.update(func(c *hire) error {
		for i := range c.Pending {
			if c.Pending[i].ID == j.ID {
				c.Pending[i].Steer = ""
				c.Pending[i].Tries++
				tries = c.Pending[i].Tries
				c.Turn = j.ID
				state = *c
				return nil
			}
		}
		return errNoChange
	})
	if errors.Is(err, errNoAgent) {
		return 0, hire{}, nil
	}
	return tries, state, err
}

func (r *runner) log() *slog.Logger { return r.e.host.Log().With("org", r.org, "agent", r.name) }

func (r *runner) unqueue(j job, joined ...string) {
	r.mu.Lock()
	r.queue = slices.DeleteFunc(r.queue, func(p job) bool { return p.ID == j.ID || slices.Contains(joined, p.ID) })
	r.mu.Unlock()
}

// finish takes a message off the queue and notes how its model fared. with is what the hire thought with for
// it, where failed is said of that: a hire given another model meanwhile is not said to have failed with the
// one it had. A message that cannot be taken
// off the hire's stored queue stays on this one too, so it is given to the session again, which finds
// the same submission answered, and finish is tried again.
func (r *runner) finish(ctx context.Context, j job, failed string, with *thinking, confirmedSender bool, steered ...string) {
	// The app hears that its message is done before the message is off the record: a server that stops in
	// between leaves it there, to be finished again, and the app may hear it twice but never not at all.
	if j.API != nil {
		var err error
		for try := 1; try <= 3; try++ {
			if err = r.e.apiDone(r.org, r.name, j, failed); err == nil || !pause(ctx, time.Duration(try)*time.Second) {
				break
			}
		}
		if err != nil {
			// It stays queued, and is finished again: the worker finds it answered.
			r.log().Warn("hire: an app was not told its message is done", "err", err)
			pause(ctx, 5*time.Second)
			return
		}
	}
	var err error
	for try := 1; ; try++ {
		err = r.update(func(c *hire) error {
			c.settle(j.ID, steered)
			if confirmedSender && c.Unsettled == j.ID {
				c.Unsettled = ""
			}
			c.Pending = slices.DeleteFunc(c.Pending, func(p job) bool { return p.ID == j.ID })
			if failed == "" || with == nil || c.thinking() == *with {
				c.Failed = failed
			}
			// Only its own message's: a server that finished one late, after another server started the
			// next, leaves the next its turn. Workers' calls never change it.
			if c.Turn == j.ID {
				c.Turn = ""
			}
			if j.API != nil && !slices.Contains(c.APIDone, j.ID) {
				c.APIDone = append(c.APIDone, j.ID)
				if len(c.APIDone) > maxAPIDone {
					c.APIDone = c.APIDone[len(c.APIDone)-maxAPIDone:]
				}
			}
			return nil
		})
		if err == nil || errors.Is(err, errNoAgent) || (!confirmedSender && try == 3) || !pause(ctx, time.Duration(min(try, 5))*time.Second) {
			break
		}
	}
	r.mu.Lock()
	r.failed = failed
	r.mu.Unlock()
	if err != nil && !errors.Is(err, errNoAgent) {
		r.log().Warn("hire: a finished message is still on its queue", "err", err)
		pause(ctx, 5*time.Second)
		return
	}
	r.unqueue(j, steered...)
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

func (r *runner) agent() pool.Agent {
	name := r.name
	preferred := ""
	if p := r.e.recent(r.org).Agents[r.name]; p != nil && p.session(r.org) == r.session && p.preferred() != name {
		name = p.preferred()
		preferred = Machine(name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	status := agents.StatusIdle
	if r.busy || len(r.queue) > 0 {
		status = agents.StatusWorking
	}
	return pool.Agent{ID: r.id(), Machine: Machine(r.name), Kind: agents.Pi, Role: pool.RoleMain, Status: status,
		Preferred: preferred, Name: "Hire " + name, LocationLabel: "server", StartedAt: stamp(r.since), LastActive: stamp(r.active)}
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// Agents implements pool.Local: the hire is its machine's one agent.
func (r *runner) Agents(context.Context) ([]pool.Agent, error) {
	return []pool.Agent{r.agent()}, nil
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
			return pool.Errorf("offline", "the hire is starting; try again in a moment")
		}
	}
	return pool.Errorf("not_found", "no agent %s on %s", id, Machine(r.name))
}

// Read implements pool.Local: the hire's conversation, read from the log, also in the middle of a message.
func (r *runner) Read(ctx context.Context, in pool.LocalRead) (pool.ReadResult, error) {
	if err := r.mine(in.ID); err != nil {
		return pool.ReadResult{}, err
	}
	if err := r.reads(in.Origin); err != nil {
		return pool.ReadResult{}, err
	}
	r.mu.Lock()
	hosting := r.hosting
	r.active = time.Now()
	r.mu.Unlock()
	if !hosting {
		return pool.ReadResult{}, pool.Errorf("offline", "the hire is starting; try again in a moment")
	}
	r.mu.Lock()
	token := r.token
	r.mu.Unlock()
	msgs, err := r.transcript(ctx, token)
	if err != nil {
		return pool.ReadResult{}, err
	}
	return pool.Narrow(r.agent(), pool.FromMessages(msgs), in.ReadOptions), nil
}

// Send implements pool.Local: a message for the hire joins its queue, and is kept until the hire has
// finished with it.
func (r *runner) Send(_ context.Context, in pool.LocalSend) (pool.SendResult, error) {
	if err := r.mine(in.ID); err != nil {
		return pool.SendResult{}, err
	}
	if err := r.admits(in.Origin); err != nil {
		return pool.SendResult{}, err
	}
	if strings.TrimSpace(in.Text) == "" {
		return pool.SendResult{}, pool.Errorf("bad_request", "message is empty")
	}
	now := time.Now()
	j := job{ID: newID(), Text: heading(in, now) + "\n\n" + in.Text, At: now.UTC(), Files: attachments(in)}
	if in.Origin != nil {
		j.Requester = in.Origin.Requester
		j.MemberSince = in.Origin.MemberSince
		if j.Requester == "" {
			j.Sender = in.Origin.Sender
			if j.Sender == "" && in.Origin.Machine != "" {
				j.Sender = "machine/" + in.Origin.Machine
			}
		}
	}
	r.mu.Lock()
	if !r.hosting {
		r.mu.Unlock()
		return pool.SendResult{}, pool.Errorf("offline", "the hire is starting; try again in a moment")
	}
	r.mu.Unlock()
	full := false
	var st orgState
	err := r.e.host.UpdateAndSignal(context.Background(), Name, r.org, &st, steerTopic(r.org, r.name), func() error {
		c := st.Agents[r.name]
		if c == nil || c.session(r.org) != r.session {
			return errNoAgent
		}
		if len(c.Pending) >= maxPending {
			full = true
			return errNoChange
		}
		c.Pending = append(c.Pending, j)
		return nil
	})
	if errors.Is(err, errNoChange) {
		err = nil
	}
	if errors.Is(err, errNoAgent) {
		return pool.SendResult{}, pool.Errorf("not_found", "the hire was removed")
	}
	if err != nil {
		return pool.SendResult{}, err
	}
	if full {
		return pool.SendResult{}, pool.Errorf("busy", "the hire has %d messages waiting; try again later", maxPending)
	}
	r.mu.Lock()
	// serve may have put it on the queue already, from the record.
	if !slices.ContainsFunc(r.queue, func(q job) bool { return q.ID == j.ID }) {
		r.queue = append(r.queue, j)
	}
	r.mu.Unlock()
	r.poke()
	return pool.SendResult{ID: r.id(), Delivered: true, Via: Name, At: j.At.UnixMilli()}, nil
}

// Idle implements corehost.Movable, from the hire's own record, which the server running it
// writes each message to as it arrives and takes it off when it is finished.
func (r *runner) Idle() bool {
	c, err := r.get()
	return err == nil && len(c.Pending) == 0
}

// Seen implements pool.Local: a hire has taken a message in once it has started on it, or is done with
// it and it is off the queue.
func (r *runner) Seen(_ context.Context, in pool.LocalSeen) (pool.SeenResult, error) {
	if err := r.mine(in.ID); err != nil {
		return pool.SeenResult{}, err
	}
	c, err := r.get()
	if errors.Is(err, errNoAgent) {
		return pool.SeenResult{}, pool.Errorf("not_found", "the hire was removed")
	}
	if err != nil {
		return pool.SeenResult{}, err
	}
	out := pool.SeenResult{At: make([]int64, len(in.Messages))}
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

// Restricted transcripts are only readable by their creator or their machines.
func (r *runner) reads(o *pool.Origin) error {
	c, err := r.e.get(r.org, r.name)
	switch {
	case err != nil:
		return err
	case !c.PrivateHistory:
		return nil
	case o == nil || c.Owner == "":
	case o.Owner != "" && o.Owner == c.Owner:
		return nil
	case o.Machine != "" && r.e.host.Owns(r.org, c.Owner, o.Machine):
		return nil
	}
	return pool.Errorf("forbidden", "hire %s is %s's own: only they read its conversation", r.name, firstOf(c.OwnerName, "the person it works for"))
}

// admits refuses a message from someone a hire that hears only from its person does not hear from: an
// agent on a machine they did not add, or another person's agent. People arriving through a messaging
// extension have already been routed to the appropriate agent.
func (r *runner) admits(o *pool.Origin) error {
	c, err := r.get()
	if c.ModelFrom == senderPlan {
		return pool.Errorf("forbidden", needConsent)
	}
	if err != nil || c.People != PeopleOwner || o == nil {
		return nil
	}
	switch {
	case o.Machine != "" && c.Owner != "" && r.e.host.Owns(r.org, c.Owner, o.Machine):
		return nil
	case o.Owner != "":
		// A delegated caller speaking for someone is told by who they are, not by their name.
		if o.Owner == c.Owner {
			return nil
		}
	case o.Person != "" && o.Person == c.OwnerName:
		return nil
	case o.Machine == "" && o.Person == "":
		return nil
	}
	return pool.Errorf("forbidden", "hire %s takes messages only from %s and their machines", r.name, firstOf(c.OwnerName, "the person it works for"))
}

// Ask implements pool.Local. An ask is answered by a copy of the agent with its own tools, which a hire
// on the server does not have to spare.
func (r *runner) Ask(context.Context, pool.LocalAsk) (pool.AskResult, error) {
	return pool.AskResult{}, pool.Errorf("unsupported", "a hire answers messages, not asks: send it the question")
}

// heading is the line a message to a hire opens with: when it came, who from, and, for an
// agent, how to reach it, should the message call for an answer.
func heading(in pool.LocalSend, now time.Time) string {
	at := now.UTC().Format("2006-01-02 15:04 MST")
	switch from := strings.TrimSpace(in.From); {
	case strings.TrimSpace(in.ReplyTo) != "":
		return fmt.Sprintf("[%s] From agent %s. message_agent with id %s reaches it, if this calls for an answer.", at, in.ReplyTo, in.ReplyTo)
	case from != "":
		return fmt.Sprintf("[%s] From %s.", at, from)
	}
	return fmt.Sprintf("[%s] From someone in the org.", at)
}
