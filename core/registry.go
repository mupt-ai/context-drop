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
	method    Method
	owner     Identity
	local     Handler
	remote    *peer
	listeners map[*listener]bool
	in, out   *jsonschema.Resolved
}

// ValidateSchema checks the same constraints as registration, without installing anything.
func ValidateSchema(raw json.RawMessage) error { _, err := schema(raw); return err }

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

// Binding associates a trusted handler with a method. Events have no handler.
type Binding struct {
	Owner   Identity
	Method  Method
	Handler Handler
}

// Register installs one local binding.
func (r *Runtime) Register(owner Identity, m Method, h Handler) (func(), error) {
	remove, err := r.RegisterBatch([]Binding{{owner, m, h}})
	if err != nil {
		return nil, err
	}
	return remove[0], nil
}

// RegisterBatch makes all bindings visible in a single registry update.
// Removal functions correspond to bindings in order and are safe to repeat.
func (r *Runtime) RegisterBatch(bindings []Binding) ([]func(), error) {
	entries := make([]*entry, 0, len(bindings))
	remove := make([]func(), 0, len(bindings))
	for _, b := range bindings {
		if (b.Handler == nil) != b.Method.Event {
			return nil, bad
		}
		b.Owner.Provider = true
		e, err := r.prepare(b.Owner, b.Method, b.Handler, nil)
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
		remove = append(remove, func() { r.mu.Lock(); defer r.mu.Unlock(); r.remove(e) })
	}
	if err := r.commit(entries); err != nil {
		return nil, err
	}
	return remove, nil
}

func (r *Runtime) add(owner Identity, m Method, h Handler, p *peer) (*entry, error) {
	e, err := r.prepare(owner, m, h, p)
	if err != nil {
		return nil, err
	}
	return e, r.commit([]*entry{e})
}

func (r *Runtime) prepare(owner Identity, m Method, h Handler, p *peer) (e *entry, err error) {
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
	return e, nil
}

func (r *Runtime) commit(entries []*entry) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx.Err() != nil {
		return gone
	}
	pending := make(map[key]*entry, len(entries))
	for _, e := range entries {
		if p := e.remote; p != nil && (!r.peers[p] || p.ctx.Err() != nil) {
			return gone
		}
		k := key{e.owner.Namespace, e.method.Name}
		if r.methods[k] != nil || pending[k] != nil {
			return conflict
		}
		pending[k] = e
	}
	if len(r.methods)+len(entries) > r.cfg.Limits.Methods {
		return busy
	}
	for k, e := range pending {
		r.methods[k] = e
	}
	return nil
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
	clear(e.listeners)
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
			size += len(e.method.Input) + len(e.method.Output) + len(e.method.Name) + len(e.method.Description)
			if size > r.cfg.Limits.Bytes {
				return nil, busy
			}
			out = append(out, e.method)
		}
	}
	slices.SortFunc(out, func(a, b Method) int { return strings.Compare(a.Name, b.Name) })
	return json.Marshal(out)
}
