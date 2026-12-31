package core

import (
	"context"
	"encoding/json"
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
	for p := range r.subs[e] {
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
	return nil
}
