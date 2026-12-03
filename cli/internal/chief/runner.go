package chief

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// runner is one chief of staff on this server. It hosts the chief's machine while no other server
// does, takes the messages sent to its agent, and gives them to the agent one at a time. It is the
// pool.Local of that machine: the org lists, reads, and messages the chief through it.
type runner struct {
	e      *Ext
	org    string
	name   string
	cancel context.CancelFunc
	done   chan struct{}
	wake   chan struct{}

	mu      sync.Mutex
	hosting bool
	queue   []job
	busy    bool
	// restart makes the next message start the host afresh, for a changed model or tools.
	restart bool
	// starting is held while the host is started or stopped, which a message and a read may both ask for.
	starting sync.Mutex
	proc     *proc
	token    string
	since    time.Time // when this server took the chief
	active   time.Time // when it last started or finished a message, or was read
	failed   string
}

func (e *Ext) newRunner(ctx context.Context, org, name string) *runner {
	ctx, cancel := context.WithCancel(ctx)
	r := &runner{e: e, org: org, name: name, cancel: cancel, done: make(chan struct{}), wake: make(chan struct{}, 1)}
	go r.run(ctx)
	return r
}

func (r *runner) stop() {
	r.cancel()
	<-r.done
}

// reload makes the session start again with the chief's current settings before its next message.
func (r *runner) reload() {
	r.mu.Lock()
	r.restart = true
	r.mu.Unlock()
	r.poke()
}

func (r *runner) poke() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// state reports whether this server has the chief up, and why its model last failed.
func (r *runner) state() (up bool, failed string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hosting, r.failed
}

// run hosts the chief whenever no other server does, until ctx ends.
func (r *runner) run(ctx context.Context) {
	defer close(r.done)
	for ctx.Err() == nil {
		hctx, stop := context.WithCancel(ctx)
		h, err := r.e.host.HostMachine(hctx, r.org, Machine(r.name), r)
		if err == nil {
			r.serve(hctx, h)
		} else if !errors.Is(err, extensions.ErrHeld) {
			r.e.host.Log().Warn("chief", "org", r.org, "chief", r.name, "err", err)
		}
		stop()
		select {
		case <-ctx.Done():
		case <-time.After(r.e.every()):
		}
	}
}

// serve works through the chief's messages while this server hosts it.
func (r *runner) serve(ctx context.Context, h extensions.Hosting) {
	log := r.log()
	st, err := r.e.get(r.org, r.name)
	if err != nil {
		log.Warn("chief", "err", err)
		return
	}
	r.mu.Lock()
	r.hosting, r.token, r.since, r.active = true, h.Credential, time.Now(), time.Now()
	r.queue = slices.Clone(st.Pending)
	r.mu.Unlock()
	log.Info("chief up", "agent", AgentID(r.org, r.name), "waiting", len(st.Pending))
	defer func() {
		r.mu.Lock()
		r.hosting, r.queue, r.busy = false, nil, false
		r.mu.Unlock()
		r.halt()
		log.Info("chief down")
	}()
	// The host is stopped once it has had nothing to do for a while; its storage stays, and the next
	// message starts it again.
	idle := time.NewTicker(max(r.e.idleAfter()/4, time.Millisecond))
	defer idle.Stop()
	for {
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
				log.Info("another server took the chief")
				return
			case <-r.wake:
			case <-idle.C:
				r.mu.Lock()
				quiet := time.Since(r.active) >= r.e.idleAfter()
				r.mu.Unlock()
				if quiet {
					r.halt()
				}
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
	}
}

// work gives the session one message and finishes it. When it returns with ctx live, the message is off
// the queue, answered or given up on, unless the chief's storage could not be written: then it stays
// queued, and serve gives it to work again after a pause.
func (r *runner) work(ctx context.Context, j job) {
	log := r.log()
	lastErr := ""
	for ctx.Err() == nil {
		// Each start is counted before it is made, so a message that stops the server every time is
		// given up on rather than started forever.
		tries, err := r.started(j)
		switch {
		case err != nil:
			// The message stays queued, and serve gives it to work again after a pause.
			log.Warn("chief", "err", err)
			pause(ctx, 5*time.Second)
			return
		case tries == 0: // the chief was removed meanwhile
			r.unqueue(j)
			return
		case tries > maxTries:
			log.Warn("chief: gave up on a message", "tries", maxTries)
			why := fmt.Sprintf("gave up on a message after starting it %d times", maxTries)
			if lastErr != "" {
				why += ": " + lastErr
			}
			r.finish(ctx, j, why)
			return
		}
		p, err := r.session(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			// Tried again, as a host that stops under a message is: a start that fails for good is given
			// up on after maxTries.
			log.Warn("chief: its host did not start", "err", err, "try", tries)
			lastErr = err.Error()
			r.mu.Lock()
			r.failed = lastErr
			r.mu.Unlock()
			pause(ctx, time.Duration(tries)*5*time.Second)
			continue
		}
		tctx, cancel := context.WithTimeout(ctx, r.e.turnTimeout())
		failed, err := p.submit(tctx, j.ID, j.Text)
		cancel()
		switch {
		case ctx.Err() != nil:
			// The server is stopping, or lost the chief. The run is left as it is: the storage
			// holds how far it got, and the next server carries on from there.
			return
		case errors.Is(err, context.DeadlineExceeded):
			log.Warn("chief: a message ran too long and was stopped", "after", r.e.turnTimeout())
			p.abort()
			wait, cancel := context.WithTimeout(ctx, 15*time.Second)
			_, err := p.submit(wait, j.ID, j.Text) // the same submission, which the abort settles
			cancel()
			if err != nil {
				r.halt()
			}
			r.save(p)
			r.finish(ctx, j, "a message ran longer than "+r.e.turnTimeout().String()+" and was stopped")
			return
		case err != nil:
			// The host stopped under the message. Its storage holds how far the run got, so a new host
			// carries on from there, and submitting the message again finds the same submission.
			log.Warn("chief: its host stopped", "err", err)
			r.halt()
		default:
			if failed != "" {
				log.Warn("chief: a message got no answer", "why", oneLine(failed, 300))
			}
			// Saved before the message is let go: a server that stops between the two leaves the
			// message to be submitted again, which finds it answered.
			r.save(p)
			r.finish(ctx, j, failed)
			return
		}
	}
}

// started counts one more start of a message, and returns how many it has had: none when the message
// is no longer the chief's to answer.
func (r *runner) started(j job) (int, error) {
	tries := 0
	err := r.e.update(r.org, r.name, func(c *chief) error {
		for i := range c.Pending {
			if c.Pending[i].ID == j.ID {
				c.Pending[i].Tries++
				tries = c.Pending[i].Tries
				return nil
			}
		}
		return errNoChange
	})
	if errors.Is(err, errNoChief) {
		return 0, nil
	}
	return tries, err
}

func (r *runner) log() *slog.Logger { return r.e.host.Log().With("org", r.org, "chief", r.name) }

func (r *runner) unqueue(j job) {
	r.mu.Lock()
	r.queue = slices.DeleteFunc(r.queue, func(p job) bool { return p.ID == j.ID })
	r.mu.Unlock()
}

// finish takes a message off the queue and notes how its model fared. A message that cannot be taken
// off the chief's stored queue stays on this one too, so it is given to the session again, which finds
// the same submission answered, and finish is tried again.
func (r *runner) finish(ctx context.Context, j job, failed string) {
	var err error
	for try := 1; ; try++ {
		err = r.e.update(r.org, r.name, func(c *chief) error {
			c.Pending = slices.DeleteFunc(c.Pending, func(p job) bool { return p.ID == j.ID })
			return nil
		})
		if err == nil || errors.Is(err, errNoChief) || try == 3 || !pause(ctx, time.Duration(try)*time.Second) {
			break
		}
	}
	r.mu.Lock()
	r.failed = failed
	r.mu.Unlock()
	if err != nil && !errors.Is(err, errNoChief) {
		r.log().Warn("chief: a finished message is still on its queue", "err", err)
		pause(ctx, 5*time.Second)
		return
	}
	r.unqueue(j)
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

// session returns the running host, starting it when there is none. A server runs only so many hosts at
// once, so starting one may wait for another chief's to go idle.
func (r *runner) session(ctx context.Context) (*proc, error) {
	r.starting.Lock()
	defer r.starting.Unlock()
	r.mu.Lock()
	p, restart, token := r.proc, r.restart, r.token
	r.restart = false
	r.mu.Unlock()
	if p != nil && p.alive() && !restart {
		return p, nil
	}
	r.stopHost()
	st, err := r.e.get(r.org, r.name)
	if err != nil {
		return nil, err
	}
	model, key, err := r.e.config(st)
	if err != nil {
		return nil, err
	}
	if err := r.e.acquire(ctx, r); err != nil {
		return nil, err
	}
	l := r.e.launch(r.org, r.name)
	l.Model, l.Key, l.System, l.Tools = model, key, systemPrompt(r.org, st), st.tools()
	l.API, l.Org, l.Token = r.e.host.Loopback(), r.org, token
	p, err = l.start(r)
	if err != nil {
		r.e.release()
		return nil, err
	}
	r.mu.Lock()
	r.proc = p
	r.mu.Unlock()
	return p, nil
}

// halt stops the chief's host, if it has one, which frees its place for another chief's. Whatever it was in
// the middle of is in its storage, and the next host carries on with it.
func (r *runner) halt() {
	r.starting.Lock()
	defer r.starting.Unlock()
	r.stopHost()
}

// stopHost is halt for a caller that holds r.starting.
func (r *runner) stopHost() {
	r.mu.Lock()
	p := r.proc
	r.proc = nil
	r.mu.Unlock()
	if p == nil {
		return
	}
	if p.alive() {
		r.save(p)
	}
	p.stop()
	r.e.release()
}

// yield halts the chief's host if it has nothing to do, for a chief that is waiting for a place.
func (r *runner) yield() {
	// A chief whose host is being started or stopped is not idle, and may itself be waiting for a place:
	// waiting on it here would leave each waiting on the other.
	if !r.starting.TryLock() {
		return
	}
	defer r.starting.Unlock()
	r.mu.Lock()
	idle := !r.busy && len(r.queue) == 0
	r.mu.Unlock()
	if idle {
		r.stopHost()
	}
}

// The conversation is kept in the server's database, not on the disk of the server that runs it: every
// commit pi-durable makes is added to a log there before the host makes it to its file. A server that
// stops without warning, or loses its disk, therefore loses nothing that was committed, and whichever
// server runs the chief next carries on from the last commit.
//
// A whole copy of the storage is saved there too, after every message and whenever the host is stopped,
// and the log is cut back to it: a server with no file starts from the copy and runs the commits since.

// open implements keeper.
func (r *runner) open(seq int64, id string, restored bool) (opened, error) {
	entries, err := r.e.host.Entries(logName(r.name), r.org, seq)
	if err != nil {
		return opened{}, err
	}
	// A file is a beginning of the log when the log has the file's last commit, which the log is never
	// cut back past. A file with no commit is one too when there is no saved copy to start from instead,
	// and so is whatever the server just said to start from.
	known := len(entries) > 0 && entries[0].Seq == seq && entries[0].ID == id
	if len(entries) > 0 && entries[0].Seq == seq {
		entries = entries[1:]
	}
	if !known && !restored {
		raw, _, err := r.e.loadSession(r.org, r.name)
		if err != nil {
			return opened{}, err
		}
		if seq != 0 || raw != nil {
			return r.replace(raw)
		}
	}
	if len(entries) > 0 && entries[0].Seq != seq+1 {
		// What the log holds cannot be run on the file, so the conversation goes on from the file.
		r.log().Warn("chief: its log does not go on from its saved copy; the commits since are lost", "commits", len(entries))
		if err := r.e.host.Trim(logName(r.name), r.org, math.MaxInt64); err != nil {
			return opened{}, err
		}
		entries = nil
	}
	out := opened{Entries: make([]committed, len(entries))}
	for i, e := range entries {
		out.Entries[i] = committed{Seq: e.Seq, ID: e.ID, Data: e.Data}
	}
	return out, nil
}

// replace answers a host whose file is not a beginning of the log with what to start from instead: the
// saved copy, or nothing when there is none.
func (r *runner) replace(raw []byte) (opened, error) {
	path := ""
	if raw != nil {
		path = filepath.Join(r.e.dir(r.org, r.name), "restore.sqlite")
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			return opened{}, err
		}
	}
	return opened{Replace: &path}, nil
}

// commit implements keeper.
func (r *runner) commit(seq int64, id, data string) error {
	return r.e.host.Append(logName(r.name), r.org, extensions.Entry{Seq: seq, ID: id, Data: data})
}

// save keeps a whole copy of the storage in the database, and cuts the log back to it.
func (r *runner) save(p *proc) {
	l := r.e.launch(r.org, r.name)
	copied := filepath.Join(l.Dir, "snapshot.sqlite")
	defer os.Remove(copied)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	seq, err := p.snapshot(ctx, copied)
	var raw []byte
	if err == nil {
		raw, err = os.ReadFile(copied)
	}
	if err == nil && len(raw) > maxSession {
		err = fmt.Errorf("it is %d MB, more than the %d MB a server keeps a copy of", len(raw)>>20, maxSession>>20)
	}
	if err == nil {
		err = r.e.saveSession(r.org, r.name, raw, seq)
	}
	if err == nil {
		// The copy's own commit stays in the log, so a file made from the copy is found to be the log's.
		err = r.e.host.Trim(logName(r.name), r.org, seq)
	}
	if err != nil {
		r.log().Warn("chief: a copy of its conversation was not saved; its log is kept whole", "err", err)
	}
}

func (r *runner) agent() pool.Agent {
	r.mu.Lock()
	defer r.mu.Unlock()
	status := agents.StatusIdle
	if r.busy || len(r.queue) > 0 {
		status = agents.StatusWorking
	}
	return pool.Agent{ID: AgentID(r.org, r.name), Machine: Machine(r.name), Kind: agents.Pi, Role: pool.RoleMain, Status: status,
		Name: "Chief of staff " + r.name, LocationLabel: "server", StartedAt: stamp(r.since), LastActive: stamp(r.active)}
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// Agents implements pool.Local: the chief is its machine's one agent.
func (r *runner) Agents(context.Context) ([]pool.Agent, error) {
	return []pool.Agent{r.agent()}, nil
}

func (r *runner) mine(id string) error {
	if id != Session(r.org, r.name) {
		return pool.Errorf("not_found", "no agent %s on %s; the chief of staff is %s", id, Machine(r.name), AgentID(r.org, r.name))
	}
	return nil
}

// Read implements pool.Local: the chief's transcript, which its host reads out of the storage,
// also in the middle of a message.
func (r *runner) Read(ctx context.Context, in pool.LocalRead) (pool.ReadResult, error) {
	if err := r.mine(in.ID); err != nil {
		return pool.ReadResult{}, err
	}
	r.mu.Lock()
	hosting := r.hosting
	r.active = time.Now()
	r.mu.Unlock()
	if !hosting {
		return pool.ReadResult{}, pool.Errorf("offline", "the chief of staff is starting; try again in a moment")
	}
	p, err := r.session(ctx)
	if err != nil {
		return pool.ReadResult{}, err
	}
	msgs, err := p.transcript(ctx)
	if err != nil {
		return pool.ReadResult{}, err
	}
	return pool.Narrow(r.agent(), pool.FromMessages(msgs), in.ReadOptions), nil
}

// Send implements pool.Local: a message for the chief joins its queue, and is kept until the chief has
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
	j := job{ID: newID(), Text: heading(in, time.Now()) + "\n\n" + in.Text, At: time.Now().UTC()}
	r.mu.Lock()
	if !r.hosting {
		r.mu.Unlock()
		return pool.SendResult{}, pool.Errorf("offline", "the chief of staff is starting; try again in a moment")
	}
	r.mu.Unlock()
	full := false
	err := r.e.update(r.org, r.name, func(c *chief) error {
		if full = len(c.Pending) >= maxPending; full {
			return errNoChange
		}
		c.Pending = append(c.Pending, j)
		return nil
	})
	if errors.Is(err, errNoChief) {
		return pool.SendResult{}, pool.Errorf("offline", "the chief of staff was removed")
	}
	if err != nil {
		return pool.SendResult{}, err
	}
	if full {
		return pool.SendResult{}, pool.Errorf("busy", "the chief of staff has %d messages waiting; try again later", maxPending)
	}
	r.mu.Lock()
	r.queue = append(r.queue, j)
	r.mu.Unlock()
	r.poke()
	return pool.SendResult{ID: AgentID(r.org, r.name), Delivered: true, Via: Name, At: j.At.UnixMilli()}, nil
}

// Seen implements pool.Local: a chief has taken a message in once it has started on it, or is done with
// it and it is off the queue.
func (r *runner) Seen(_ context.Context, in pool.LocalSeen) (pool.SeenResult, error) {
	if err := r.mine(in.ID); err != nil {
		return pool.SeenResult{}, err
	}
	c, err := r.e.get(r.org, r.name)
	if errors.Is(err, errNoChief) {
		return pool.SeenResult{}, pool.Errorf("not_found", "the chief of staff was removed")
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
		if k < 0 || c.Pending[k].Tries > 0 {
			out.At[i] = now
		}
	}
	return out, nil
}

// admits refuses a message from someone a chief that hears only from its person does not hear from: an
// agent on a machine they did not add, or another person's agent. A person on Slack has been told
// apart already, by whom the app hands their message to.
func (r *runner) admits(o *pool.Origin) error {
	c, err := r.e.get(r.org, r.name)
	if err != nil || c.People != PeopleOwner || o == nil {
		return nil
	}
	switch {
	case o.Machine != "" && c.Owner != "" && r.e.host.Owns(r.org, c.Owner, o.Machine):
		return nil
	case o.Person != "" && o.Person == c.OwnerName:
		return nil
	case o.Machine == "" && o.Person == "":
		return nil
	}
	return pool.Errorf("forbidden", "chief of staff %s takes messages only from %s and their machines", r.name, firstOf(c.OwnerName, "the person it works for"))
}

// Ask implements pool.Local. An ask is answered by a copy of the agent with its own tools, which a chief
// on the server does not have to spare.
func (r *runner) Ask(context.Context, pool.LocalAsk) (pool.AskResult, error) {
	return pool.AskResult{}, pool.Errorf("unsupported", "a chief of staff answers messages, not asks: send it the question")
}

// heading is the line a message to a chief opens with: when it came, who from, and, for an
// agent, where an answer goes.
func heading(in pool.LocalSend, now time.Time) string {
	at := now.UTC().Format("2006-01-02 15:04 MST")
	switch from := strings.TrimSpace(in.From); {
	case strings.TrimSpace(in.ReplyTo) != "":
		return fmt.Sprintf("[%s] From agent %s. To answer it, call message_agent with id %s.", at, in.ReplyTo, in.ReplyTo)
	case from != "":
		return fmt.Sprintf("[%s] From %s.", at, from)
	}
	return fmt.Sprintf("[%s] From someone in the org.", at)
}
