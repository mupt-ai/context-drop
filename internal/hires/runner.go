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

	mu      sync.Mutex
	hosting bool
	busy    bool
	token   string
	since   time.Time // when this server took the hire
	active  time.Time // when it last started or finished a message, or was read
	failed  string

	// reading is held by the one read of the conversation being made, and heard is what the last one found
	// (see transcript): only the holder of reading uses heard.
	reading      chan struct{}
	heard        *heard
	privateHeard *heard
}

func (e *Ext) newRunner(ctx context.Context, org, name, session string) *runner {
	ctx, cancel := context.WithCancel(ctx)
	r := &runner{e: e, org: org, name: name, session: session, cancel: cancel, done: make(chan struct{}), reading: make(chan struct{}, 1)}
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

// update changes the hire only while this runner still holds its lease.
func (r *runner) update(fn func(*hire) error) error {
	r.mu.Lock()
	token := r.token
	r.mu.Unlock()
	return r.updateHosted(context.Background(), token, false, fn)
}

func (r *runner) updateHosted(ctx context.Context, token string, initializing bool, fn func(*hire) error) error {
	var st orgState
	err := r.e.host.UpdateAsHost(ctx, Name, r.org, Machine(r.name), token, &st, func() error {
		c := st.Agents[r.name]
		if c == nil || c.session(r.org) != r.session || (!initializing && !c.hosts(token)) {
			return errNoAgent
		}
		r.e.bindPolicy(st, c)
		return fn(c)
	})
	if errors.Is(err, corehost.ErrHeld) {
		return errNoAgent
	}
	if errors.Is(err, errNoChange) {
		return nil
	}
	return err
}

func (r *runner) stop() {
	r.cancel()
	<-r.done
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
	// Its worker acts as this hire with this hosting's credential, and no earlier one.
	err := r.updateHosted(ctx, h.Credential, true, func(c *hire) error {
		c.Host, c.ScopedWorker = hostOf(h.Credential), true
		return nil
	})
	if err != nil {
		log.Warn("hire", "err", err)
		return
	}
	// Subscribe before reading the inbox. Every ingress notifies after commit;
	// the listener also signals on reconnect, so no idle refill timer is needed.
	wake, stop := r.e.host.WatchSignal(steerTopic(r.org, r.name))
	defer stop()
	r.mu.Lock()
	r.hosting, r.token, r.since, r.active = true, h.Credential, time.Now(), time.Now()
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

// currentMember checks the same membership on each dispatch and tool call.
// Sender-funded jobs also verify this epoch with the subscription grant.
func (e *Ext) currentMember(org string, j job) (bool, error) {
	if j.OrgKey != "" {
		epoch, err := e.host.OrgMessageKey(org, j.KeyOwner, j.OrgKey)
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

// started counts one more start of a message, and returns how many it has had: none when the message
// is no longer the hire's to answer. The message is the hire's turn from then on.
func (r *runner) started(j job) (int, hire, error) {
	var state hire
	tries := 0
	err := r.update(func(c *hire) error {
		ready := c.runnable()
		if len(ready) == 0 || ready[0].ID != j.ID {
			return errNoChange
		}
		for i := range c.Pending {
			if c.Pending[i].ID == j.ID {
				j := &c.Pending[i]
				if j.Tries == 0 && j.Steer == "" && j.Scope == "" {
					j.Scope = c.inputScope(*j)
					if !slices.Contains(c.Scopes, j.Scope) {
						c.Scopes = append(c.Scopes, j.Scope)
					}
				}
				j.Steer = ""
				j.Tries++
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

// finish takes a message off the queue and notes how its model fared. with is what the hire thought with for
// it, where failed is said of that: a hire given another model meanwhile is not said to have failed with the
// one it had. A message that cannot be taken
// off the hire's inbox is delivered to the session again, which finds
// the same submission answered, and finish is tried again.
func (r *runner) finish(ctx context.Context, j job, failed string, with *thinking, confirmedSender bool, steered ...string) {
	// Persist the app receipt before removing the input. A retry finds the same
	// receipt, and a stale hosting lease cannot append it.
	if j.API != nil {
		var err error
		for try := 1; try <= 3; try++ {
			if err = r.apiDone(ctx, j, failed); err == nil || errors.Is(err, errNoAgent) || !pause(ctx, time.Duration(try)*time.Second) {
				break
			}
		}
		if errors.Is(err, errNoAgent) {
			return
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
			input := c.turnJob()
			if c.Turn != j.ID || input == nil || input.Tries != j.Tries || input.Scope != j.Scope {
				return errNoAgent
			}
			if confirmedSender && failed == "" {
				c.recordPaidHistory(*input)
			}
			c.settle(j.ID, steered)
			if confirmedSender && c.Unsettled == j.ID {
				c.Unsettled, c.UnsettledScope = "", ""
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
	if err == nil {
		r.mu.Lock()
		r.failed = failed
		r.mu.Unlock()
		if j.API == nil && j.Grant == nil && j.Scope != "" && (j.Sender == "" && j.MemberSince != "" || strings.HasPrefix(j.Sender, "machine/")) {
			if st, err := r.get(); err == nil && st.inputScope(j) == j.Scope {
				go r.warm(context.WithoutCancel(ctx), st, j)
			}
		}
	}
	if err != nil && !errors.Is(err, errNoAgent) {
		r.log().Warn("hire: a finished message is still on its queue", "err", err)
		pause(ctx, 5*time.Second)
		return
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
	if r.busy {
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
	msgs, err := r.transcriptFor(ctx, token, in.Origin)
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
		j.Sender = in.Origin.Sender
		if in.Origin.APIKey != "" {
			j.OrgKey, j.KeyOwner = in.Origin.APIKey, in.Origin.Owner
			epoch, err := r.e.host.OrgMessageKey(r.org, j.KeyOwner, j.OrgKey)
			if err != nil || epoch == "" || (j.Requester != "" && j.Requester != j.KeyOwner) {
				return pool.SendResult{}, pool.Errorf("forbidden", "could not verify the API key’s authority")
			}
			j.MemberSince = epoch
		}
		if j.Requester != "" && j.MemberSince == "" {
			_, epoch, member, err := r.e.host.Member(r.org, j.Requester)
			if err != nil {
				return pool.SendResult{}, pool.Errorf("forbidden", "could not verify the sender's membership")
			}
			if !member || epoch == "" {
				if in.Origin.Machine == "" {
					return pool.SendResult{}, pool.Errorf("forbidden", "could not verify the sender's membership")
				}
				// An authenticated machine can still send as itself. Do not
				// give it an unverified person's conversation or authority.
				j.Requester = ""
			} else {
				j.MemberSince = epoch
			}
		}
		if j.Sender == "" && in.Origin.Machine != "" {
			j.Sender = "machine/" + in.Origin.Machine
		}
	}
	r.mu.Lock()
	if !r.hosting {
		r.mu.Unlock()
		return pool.SendResult{}, pool.Errorf("offline", "the hire is starting; try again in a moment")
	}
	r.mu.Unlock()
	full := false
	err := r.e.updateInbox(context.Background(), r.org, r.name, func(c *hire) error {
		if c.session(r.org) != r.session {
			return errNoAgent
		}
		if len(c.Pending) >= maxPending {
			full = true
			return errNoChange
		}
		c.Pending = append(c.Pending, j)
		return nil
	})
	if errors.Is(err, errNoAgent) {
		return pool.SendResult{}, pool.Errorf("not_found", "the hire was removed")
	}
	if err != nil {
		return pool.SendResult{}, err
	}
	if full {
		return pool.SendResult{}, pool.Errorf("busy", "the hire has %d messages waiting; try again later", maxPending)
	}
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
