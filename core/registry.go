package core

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

type Handler func(*Call, json.RawMessage) (json.RawMessage, error)

type entry struct {
	method  Method
	owner   Identity
	local   Handler
	remote  *peer
	in, out *jsonschema.Resolved
}

func schema(raw json.RawMessage) (*jsonschema.Resolved, error) {
	// Self-contained schemas only. Limit schema complexity independently of
	// the payload limit. No loaders or recursive reference graphs.
	var value any
	if len(raw) > 16384 || json.Unmarshal(raw, &value) != nil || !simple(value, 0) {
		return nil, bad
	}
	if value == nil {
		return nil, bad
	}
	var s jsonschema.Schema
	if json.Unmarshal(raw, &s) != nil {
		return nil, bad
	}
	resolved, err := s.Resolve(nil)
	if err != nil {
		return nil, bad
	}
	return resolved, nil
}

func simple(v any, depth int) bool {
	if depth > 24 {
		return false
	}
	switch x := v.(type) {
	case map[string]any:
		for k, v := range x {
			if (strings.HasPrefix(k, "$") && strings.HasSuffix(strings.ToLower(k), "ref")) || !simple(v, depth+1) {
				return false
			}
		}
	case []any:
		for _, v := range x {
			if !simple(v, depth+1) {
				return false
			}
		}
	}
	return true
}

func valid(s *jsonschema.Resolved, b json.RawMessage) bool {
	var v any
	return json.Unmarshal(b, &v) == nil && s.Validate(v) == nil
}

// Register installs a trusted local handler. Events have no handler.
// The returned function removes only this registration.
func (r *Runtime) Register(owner Identity, m Method, h Handler) (func(), error) {
	if (h == nil) != m.Event {
		return nil, bad
	}
	owner.Provider = true
	e, err := r.add(owner, m, h, nil)
	if err != nil {
		return nil, err
	}
	return func() { r.mu.Lock(); defer r.mu.Unlock(); r.remove(e) }, nil
}

func (r *Runtime) add(owner Identity, m Method, h Handler, p *peer) (e *entry, err error) {
	defer r.protect(&err)
	if owner.ID == "" || owner.Namespace == "" || !validName.MatchString(m.Name) || (m.Event && len(m.Output) > 0) {
		return nil, bad
	}
	m.Input = slices.Clone(m.Input)
	m.Output = slices.Clone(m.Output)
	e = &entry{method: m, owner: owner, local: h, remote: p}
	if e.in, err = schema(m.Input); err != nil {
		return nil, err
	}
	if !m.Event {
		if e.out, err = schema(m.Output); err != nil {
			return nil, err
		}
	}
	k := key{owner.Namespace, m.Name}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx.Err() != nil || p != nil && (!r.peers[p] || p.ctx.Err() != nil) {
		return nil, gone
	}
	if r.methods[k] != nil {
		return nil, conflict
	}
	if len(r.methods) >= r.cfg.Limits.Methods {
		return nil, busy
	}
	r.methods[k] = e
	return e, nil
}

func (r *Runtime) remove(e *entry) {
	k := key{e.owner.Namespace, e.method.Name}
	if r.methods[k] != e {
		return
	}
	delete(r.methods, k)
	for p := range r.subs[e] {
		p.count--
	}
	delete(r.subs, e)
}

func (r *Runtime) lookup(id Identity, name string) *entry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.methods[key{id.Namespace, name}]
}

func (r *Runtime) discover(ctx context.Context, id Identity) (json.RawMessage, error) {
	r.mu.RLock()
	var list []*entry
	for k, e := range r.methods {
		if k.namespace == id.Namespace {
			list = append(list, e)
		}
	}
	r.mu.RUnlock()
	out := []Method{}
	size := 0
	for _, e := range list {
		op := "invoke"
		if e.method.Event {
			op = "subscribe"
		}
		a := Access{Action: op, Caller: id, Name: e.method.Name, Owner: e.owner}
		if r.allowed(ctx, a) {
			size += len(e.method.Input) + len(e.method.Output) + len(e.method.Name)
			if size > r.cfg.Limits.Bytes {
				return nil, busy
			}
			out = append(out, e.method)
		}
	}
	slices.SortFunc(out, func(a, b Method) int { return strings.Compare(a.Name, b.Name) })
	return json.Marshal(out)
}
