package core

import (
	"context"
	"encoding/json"
	"slices"
)

// Call carries an immutable server-owned invocation path. Children inherit
// the deadline and cancellation of the parent.
type Call struct {
	r      *Runtime
	ctx    context.Context
	access Access
}

// WithCancel adds a cancellation boundary for this call and all its children.
// It never replaces the original deadline or provenance.
func (c *Call) WithCancel() (*Call, context.CancelFunc) {
	child := *c
	ctx, cancel := context.WithCancel(c.ctx)
	child.ctx = ctx
	return &child, cancel
}

func (c *Call) Context() context.Context { return c.ctx }
func (c *Call) Access() Access {
	a := c.access
	a.Via = slices.Clone(a.Via)
	return a
}
func (c *Call) Invoke(name string, input json.RawMessage) (json.RawMessage, error) {
	return c.r.route(c.ctx, c.access.Caller, c, "invoke", name, input)
}
func (c *Call) Publish(name string, input json.RawMessage) error {
	_, err := c.r.route(c.ctx, c.access.Caller, c, "publish", name, input)
	return err
}

func (r *Runtime) route(ctx context.Context, id Identity, parent *Call, op, name string, input json.RawMessage) (result json.RawMessage, err error) {
	defer r.protect(&err)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if len(input) > r.cfg.Limits.Bytes || !validName.MatchString(name) {
		return nil, bad
	}
	if parent != nil {
		id = parent.access.Caller
	}
	e := r.lookup(id, name)
	if e == nil || e.method.Event != (op == "publish") {
		return nil, denied
	}
	a := Access{Action: op, Name: name, Caller: id, Owner: e.owner}
	if parent != nil {
		a.Via = append(slices.Clone(parent.access.Via), parent.access.Owner)
		if len(a.Via) >= r.cfg.Limits.Depth {
			return nil, &Error{"depth", "invocation depth exceeded"}
		}
	}
	if !r.allowed(ctx, a) {
		return nil, denied
	}
	if !valid(e.in, input) {
		return nil, &Error{"invalid_input", "input does not match schema"}
	}
	if e.method.Event {
		return nil, r.publish(ctx, e, a, input)
	}
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	call := &Call{r, child, a}
	if e.remote != nil {
		result, err = e.remote.forward(call, input)
	} else {
		result, err = r.local(call, e.local, input)
	}
	if err != nil {
		return nil, err
	}
	if len(result) > r.cfg.Limits.Bytes || !valid(e.out, result) {
		return nil, &Error{"invalid_output", "result does not match schema"}
	}
	return result, nil
}

// A non-cooperative trusted handler keeps its slot until it returns, even
// after the caller times out. Never run untrusted code in-process.
func (r *Runtime) local(c *Call, h Handler, input json.RawMessage) (json.RawMessage, error) {
	slots := r.handlers[len(c.access.Via)]
	select {
	case slots <- struct{}{}:
	default:
		return nil, busy
	}
	type reply struct {
		data json.RawMessage
		err  error
	}
	done := make(chan reply, 1)
	go func() {
		var answer reply
		defer func() { <-slots; done <- answer }()
		defer r.protect(&answer.err)
		answer.data, answer.err = h(c, input)
	}()
	select {
	case <-c.ctx.Done():
		return nil, c.ctx.Err()
	case a := <-done:
		return a.data, a.err
	}
}

func (r *Runtime) dispatch(ctx context.Context, p *peer, id Identity, q Request) (out json.RawMessage, err error) {
	defer r.protect(&err)
	switch q.Op {
	case "discover":
		return r.discover(ctx, id)
	case "register":
		if p == nil || !id.Provider || q.Method == nil {
			return nil, denied
		}
		a := Access{Action: q.Op, Name: q.Method.Name, Caller: id, Owner: id}
		if !r.allowed(ctx, a) {
			return nil, denied
		}
		_, err = r.add(id, *q.Method, nil, p)
		return nil, err
	case "unregister":
		r.mu.Lock()
		defer r.mu.Unlock()
		e := r.methods[key{id.Namespace, q.Name}]
		if p == nil || e == nil || e.remote != p {
			return nil, denied
		}
		r.remove(e)
		return nil, nil
	case "subscribe", "unsubscribe":
		if p == nil || id.Provider {
			return nil, denied
		}
		return nil, r.subscribe(ctx, p, q.Name, q.Op == "subscribe")
	case "invoke", "publish":
		var parent *Call
		if q.Parent != "" {
			if p == nil {
				return nil, denied
			}
			parent = p.parent(q.Parent)
			if parent == nil || parent.ctx.Err() != nil {
				return nil, denied
			}
			var cancel context.CancelFunc
			request := ctx
			ctx, cancel = context.WithCancel(parent.ctx)
			stop := context.AfterFunc(request, cancel)
			defer stop()
			defer cancel()
		} else if id.Provider {
			return nil, denied
		}
		return r.route(ctx, id, parent, q.Op, q.Name, q.Input)
	default:
		return nil, bad
	}
}

// WithProvider starts a host-only call under a local provider's own identity.
// The runtime owner supplies the identity. This entry point is never available
// to a remote peer. Nested calls retain their normal policy and depth checks.
func (r *Runtime) WithProvider(ctx context.Context, owner Identity, action, name string, fn func(*Call) error) (err error) {
	defer r.protect(&err)
	if !owner.Provider || owner.ID == "" || owner.Namespace == "" || fn == nil {
		return bad
	}
	if !r.tryWork(0) {
		return busy
	}
	defer func() { <-r.work[0] }()
	ctx, cancel := context.WithTimeout(ctx, r.cfg.Limits.Timeout)
	defer cancel()
	stop := context.AfterFunc(r.ctx, cancel)
	defer stop()
	a := Access{Action: action, Name: name, Caller: owner, Owner: owner}
	if !r.allowed(ctx, a) {
		return denied
	}
	return fn(&Call{r, ctx, a})
}
