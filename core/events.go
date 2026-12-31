package core

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
)

func (r *Runtime) subscribe(ctx context.Context, p *peer, name string, on bool) error {
	e := r.lookup(p.who, name)
	if e == nil || !e.method.Event {
		return denied
	}
	if on && !r.allowed(ctx, Access{Action: "subscribe", Name: name, Caller: p.who, Owner: e.owner}) {
		return denied
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.peers[p] || r.methods[key{p.who.Namespace, name}] != e {
		return gone
	}
	if r.subs[e][p] == on {
		return nil
	}
	if !on {
		delete(r.subs[e], p)
		p.count--
		return nil
	}
	if p.count >= r.cfg.Limits.Subscriptions {
		return busy
	}
	if r.subs[e] == nil {
		r.subs[e] = make(map[*peer]bool)
	}
	r.subs[e][p] = true
	p.count++
	return nil
}

func (r *Runtime) publish(ctx context.Context, e *entry, a Access, input json.RawMessage) error {
	r.mu.RLock()
	var peers []*peer
	var listeners []*listener
	target, private := ctx.Value(recipientKey{}).(Identity)
	for l := range e.listeners {
		if private {
			break
		}
		listeners = append(listeners, l)
	}
	for p := range r.subs[e] {
		if private && p.who != target {
			continue
		}
		peers = append(peers, p)
	}
	r.mu.RUnlock()
	for _, p := range peers {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !r.allowed(ctx, Access{Action: "subscribe", Name: a.Name, Caller: p.who, Owner: e.owner}) {
			continue
		}
		r.mu.RLock()
		active := r.subs[e][p]
		r.mu.RUnlock()
		if active {
			p.send(Response{Op: "event", Name: a.Name, Input: input, Access: &a})
		}
	}
	var failures error
	for _, l := range listeners {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !r.allowed(ctx, Access{Action: "subscribe", Name: a.Name, Caller: l.owner, Owner: e.owner}) {
			continue
		}
		r.mu.RLock()
		active := e.listeners[l]
		r.mu.RUnlock()
		if !active {
			continue
		}
		delivered := a
		delivered.Action = "event"
		delivered.Owner = l.owner
		child, cancel := context.WithCancel(ctx)
		_, err := r.local(&Call{r, child, delivered}, l.handler, slices.Clone(input))
		cancel()
		failures = errors.Join(failures, err)
	}
	return failures
}

type listener struct {
	owner   Identity
	handler Handler
}

// Listen attaches a trusted local consumer to this event registration. Delivery
// is synchronous and retains the publisher's path, deadline and depth budget.
func (r *Runtime) Listen(ctx context.Context, owner Identity, name string, h Handler) (remove func(), err error) {
	defer r.protect(&err)
	if owner.ID == "" || h == nil {
		return nil, bad
	}
	owner.Provider = true
	e := r.lookup(owner, name)
	if e == nil || !e.method.Event || !r.allowed(ctx, Access{Action: "subscribe", Name: name, Caller: owner, Owner: e.owner}) {
		return nil, denied
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.methods[key{owner.Namespace, name}] != e {
		return nil, gone
	}
	if len(e.listeners) >= r.cfg.Limits.Subscriptions {
		return nil, busy
	}
	if e.listeners == nil {
		e.listeners = make(map[*listener]bool)
	}
	l := &listener{owner, h}
	e.listeners[l] = true
	return func() { r.mu.Lock(); defer r.mu.Unlock(); delete(e.listeners, l) }, nil
}

// PublishTo restricts event fan-out to subscribed sockets for one principal
// in the caller's namespace. A remote publisher cannot supply this filter.
func (c *Call) PublishTo(id, name string, input json.RawMessage) error {
	if id == "" {
		return bad
	}
	target := Identity{Namespace: c.access.Caller.Namespace, ID: id}
	_, err := c.r.route(context.WithValue(c.ctx, recipientKey{}, target), c.access.Caller, c, "publish", name, input)
	return err
}

type recipientKey struct{}
