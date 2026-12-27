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

var errQueueFull = errors.New("queue full")

type runner struct {
	e       *Ext
	org     string
	name    string
	session string
	cancel  context.CancelFunc
	done    chan struct{}

	mu      sync.Mutex
	hosting bool
	busy    bool
	token   string
	since   time.Time
	active  time.Time
	failed  string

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

func (r *runner) id() string        { return Machine(r.name) + "/" + r.session }
func (r *runner) log() *slog.Logger { return r.e.host.Log().With("org", r.org, "agent", r.name) }
func (r *runner) stop()             { r.cancel(); <-r.done }

func (r *runner) curToken() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.token
}

func (r *runner) state() (bool, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hosting, r.failed
}

func (r *runner) get() (hire, error) {
	c, err := r.e.get(r.org, r.name)
	if err == nil && c.session(r.org) != r.session {
		return hire{}, errNoAgent
	}
	return c, err
}

func (r *runner) update(fn func(*hire) error) error {
	return r.updateHosted(context.Background(), r.curToken(), false, func(c *hire, _ corehost.CheckMembership) error { return fn(c) })
}

func (r *runner) updateHosted(ctx context.Context, token string, init bool, fn func(*hire, corehost.CheckMembership) error) error {
	var st orgState
	err := r.e.host.UpdateAsHost(ctx, Name, r.org, Machine(r.name), token, &st, func(check corehost.CheckMembership) error {
		c := st.Agents[r.name]
		if c == nil || c.session(r.org) != r.session || (!init && !c.hosts(token)) {
			return errNoAgent
		}
		r.e.bindPolicy(st, c)
		return fn(c, check)
	})
	if errors.Is(err, corehost.ErrHeld) {
		return errNoAgent
	}
	if errors.Is(err, errNoChange) {
		return nil
	}
	return err
}

func (r *runner) run(ctx context.Context) {
	defer close(r.done)
	for ctx.Err() == nil {
		hctx, stop := context.WithCancel(ctx)
		if _, err := r.get(); !errors.Is(err, errNoAgent) {
			if h, err := r.e.host.HostMachine(hctx, r.org, Machine(r.name), r); err == nil {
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
	if err := r.updateHosted(ctx, h.Credential, true, func(c *hire, _ corehost.CheckMembership) error {
		c.Host = hostOf(h.Credential)
		return nil
	}); err != nil {
		log.Warn("hire", "err", err)
		return
	}
	wake, stop := r.e.host.WatchSignal(steerTopic(r.org, r.name))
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

func (r *runner) claim() (hire, error) {
	var state hire
	err := r.update(func(c *hire) error {
		ready := c.runnable()
		if len(ready) == 0 {
			return errNoChange
		}
		c.Turn = ready[0].ID
		j := c.turnJob()
		if j.Tries == 0 && j.Steer == "" {
			j.Scope = c.inputScope(*j)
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

func (r *runner) finish(ctx context.Context, j job, failed string, with *thinking, confirmedSender bool, steered ...string) {
	retry := func(limit int, msg string, fn func() error) bool {
		var err error
		for try := 1; ; try++ {
			if err = fn(); err == nil || errors.Is(err, errNoAgent) || (limit > 0 && try == limit) || !pause(ctx, time.Duration(min(try, 5))*time.Second) {
				break
			}
		}
		if err != nil {
			if !errors.Is(err, errNoAgent) {
				r.log().Warn(msg, "err", err)
				pause(ctx, 5*time.Second)
			}
			return false
		}
		return true
	}
	if j.API != nil && !retry(3, "hire: an app was not told its message is done", func() error { return r.apiDone(ctx, j, failed) }) {
		return
	}
	limit := 3
	if confirmedSender {
		limit = 0
	}
	if !retry(limit, "hire: a finished message is still on its queue", func() error {
		return r.update(func(c *hire) error {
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
			c.Turn = ""
			if j.API != nil && !slices.Contains(c.APIDone, j.ID) {
				c.APIDone = append(c.APIDone, j.ID)
				if len(c.APIDone) > maxAPIDone {
					c.APIDone = c.APIDone[len(c.APIDone)-maxAPIDone:]
				}
			}
			return nil
		})
	}) {
		return
	}
	r.mu.Lock()
	r.failed = failed
	r.mu.Unlock()
	if j.API == nil && j.Grant == nil && j.Scope != "" && (j.Sender == "" && j.MemberSince != "" || strings.HasPrefix(j.Sender, "machine/")) {
		if st, err := r.get(); err == nil && st.inputScope(j) == j.Scope {
			go r.warm(context.WithoutCancel(ctx), st, j)
		}
	}
}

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
	name, preferred := r.name, ""
	if p := r.e.recent(r.org).Agents[r.name]; p != nil && p.session(r.org) == r.session && p.preferred() != name {
		name, preferred = p.preferred(), Machine(p.preferred())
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

func (r *runner) Agents(context.Context) ([]pool.Agent, error) { return []pool.Agent{r.agent()}, nil }
func (r *runner) Idle() bool                                   { c, err := r.get(); return err == nil && len(c.runnable()) == 0 }

func (r *runner) mine(id string) error {
	if id == r.session {
		return nil
	}
	if _, err := r.get(); errors.Is(err, errNoAgent) {
		if c, err := r.e.get(r.org, r.name); err == nil && c.session(r.org) == id {
			r.e.wake()
			return pool.Errorf("offline", "the hire is starting; try again in a moment")
		}
	}
	return pool.Errorf("not_found", "no agent %s on %s", id, Machine(r.name))
}

func (r *runner) Read(ctx context.Context, in pool.LocalRead) (pool.ReadResult, error) {
	if err := r.mine(in.ID); err != nil {
		return pool.ReadResult{}, err
	}
	if err := r.reads(in.Origin); err != nil {
		return pool.ReadResult{}, err
	}
	r.mu.Lock()
	hosting, token := r.hosting, r.token
	r.active = time.Now()
	r.mu.Unlock()
	if !hosting {
		return pool.ReadResult{}, pool.Errorf("offline", "the hire is starting; try again in a moment")
	}
	msgs, err := r.transcriptFor(ctx, token, in.Origin)
	if err != nil {
		return pool.ReadResult{}, err
	}
	return pool.Narrow(r.agent(), pool.FromMessages(msgs), in.ReadOptions), nil
}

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
	if o := in.Origin; o != nil {
		j.Requester, j.MemberSince, j.Sender = o.Requester, o.MemberSince, o.Sender
		if o.APIKey != "" {
			j.OrgKey, j.KeyOwner = o.APIKey, o.Owner
			epoch, err := r.e.host.OrgMessageKey(r.org, j.KeyOwner, j.OrgKey)
			if err != nil || epoch == "" || (j.Requester != "" && j.Requester != j.KeyOwner) {
				return pool.SendResult{}, pool.Errorf("forbidden", "could not verify the API key’s authority")
			}
			j.MemberSince = epoch
		}
		if j.Requester != "" && j.MemberSince == "" {
			_, epoch, member, err := r.e.host.Member(r.org, j.Requester)
			if err != nil || ((!member || epoch == "") && o.Machine == "") {
				return pool.SendResult{}, pool.Errorf("forbidden", "could not verify the sender's membership")
			}
			if !member || epoch == "" {
				j.Requester = ""
			} else {
				j.MemberSince = epoch
			}
		}
		if o.Machine != "" && j.Sender == "" && j.OrgKey == "" {
			j.Sender = "isolated/" + j.ID
		}
	}
	if hosting, _ := r.state(); !hosting {
		return pool.SendResult{}, pool.Errorf("offline", "the hire is starting; try again in a moment")
	}
	err := r.e.updateInbox(context.Background(), r.org, r.name, func(c *hire) error {
		if c.session(r.org) != r.session {
			return errNoAgent
		}
		if len(c.Pending) >= maxPending {
			return errQueueFull
		}
		c.Pending = append(c.Pending, j)
		return nil
	})
	switch {
	case errors.Is(err, errNoAgent):
		return pool.SendResult{}, pool.Errorf("not_found", "the hire was removed")
	case errors.Is(err, errQueueFull):
		return pool.SendResult{}, pool.Errorf("busy", "the hire has %d messages waiting; try again later", maxPending)
	case err != nil:
		return pool.SendResult{}, err
	}
	return pool.SendResult{ID: r.id(), Delivered: true, Via: Name, At: j.At.UnixMilli()}, nil
}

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
		if k := slices.IndexFunc(c.Pending, func(j job) bool {
			return strings.HasSuffix(j.Text, "\n\n"+m.Text) && j.At.UnixMilli() >= m.At-1000
		}); k < 0 || c.taken(c.Pending[k]) {
			out.At[i] = now
		}
	}
	return out, nil
}

func (r *runner) reads(o *pool.Origin) error {
	c, err := r.e.get(r.org, r.name)
	if err != nil || !c.PrivateHistory || (o != nil && c.Owner != "" && (o.Owner == c.Owner || (o.Machine != "" && r.e.host.Owns(r.org, c.Owner, o.Machine)))) {
		return err
	}
	return pool.Errorf("forbidden", "hire %s is %s's own: only they read its conversation", r.name, firstOf(c.OwnerName, "the person it works for"))
}

func (r *runner) admits(o *pool.Origin) error {
	c, err := r.get()
	if err != nil {
		return err
	}
	if c.ModelFrom == senderPlan {
		return pool.Errorf("forbidden", needConsent)
	}
	if c.People != PeopleOwner || o == nil ||
		(o.Machine != "" && c.Owner != "" && r.e.host.Owns(r.org, c.Owner, o.Machine)) ||
		(o.Owner != "" && o.Owner == c.Owner) ||
		(o.Owner == "" && ((o.Person != "" && o.Person == c.OwnerName) || (o.Machine == "" && o.Person == ""))) {
		return nil
	}
	return pool.Errorf("forbidden", "hire %s takes messages only from %s and their machines", r.name, firstOf(c.OwnerName, "the person it works for"))
}

func (r *runner) Ask(context.Context, pool.LocalAsk) (pool.AskResult, error) {
	return pool.AskResult{}, pool.Errorf("unsupported", "a hire answers messages, not asks: send it the question")
}

func heading(in pool.LocalSend, now time.Time) string {
	at := now.UTC().Format("2006-01-02 15:04 MST")
	if reply := strings.TrimSpace(in.ReplyTo); reply != "" {
		return fmt.Sprintf("[%s] From agent %s. message_agent with id %s reaches it, if this calls for an answer.", at, reply, reply)
	}
	if from := strings.TrimSpace(in.From); from != "" {
		return fmt.Sprintf("[%s] From %s.", at, from)
	}
	return fmt.Sprintf("[%s] From someone in the org.", at)
}
