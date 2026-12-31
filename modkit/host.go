package modkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"contextdrop.dev/context-drop/core"
)

// Host installs trusted native code into one namespace. Lifecycle operations
// are serialized. Hooks and handlers must not initiate lifecycle operations.
type Host struct {
	relay     *core.Runtime
	namespace string
	mu        sync.Mutex
	state     sync.RWMutex // List may run inside hooks while lifecycle operations hold mu
	closed    bool
	mods      map[string]*installed
	order     []string
}

func NewHost(relay *core.Runtime, namespace string) *Host {
	return &Host{relay: relay, namespace: namespace, mods: map[string]*installed{}}
}

type installed struct {
	def    Definition
	owner  Identity
	ctx    context.Context
	cancel context.CancelFunc
	ready  *atomic.Bool
	remove []func()
	mu     sync.Mutex
	calls  sync.WaitGroup
}

func (m *installed) wrap(run Handler) core.Handler {
	return func(call *core.Call, in json.RawMessage) (json.RawMessage, error) {
		m.mu.Lock()
		if !m.ready.Load() || m.ctx.Err() != nil {
			m.mu.Unlock()
			return nil, &core.Error{Code: "unavailable", Message: "mod inactive"}
		}
		m.calls.Add(1)
		m.mu.Unlock()
		defer m.calls.Done()
		scoped, cancel := call.WithCancel()
		defer cancel()
		stop := context.AfterFunc(m.ctx, cancel)
		defer stop()
		return run(&invocation{scoped.Context(), scoped, scoped.Access(), m}, in)
	}
}

func hook(fn func() error) (err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("mod lifecycle hook panicked")
		}
	}()
	return fn()
}

func (m *installed) shutdown() error {
	m.mu.Lock()
	m.cancel()
	m.mu.Unlock()
	for _, remove := range slices.Backward(m.remove) {
		remove()
	}
	m.calls.Wait()
	if m.def.Stop != nil {
		if err := hook(m.def.Stop); err != nil {
			return fmt.Errorf("stop %s: %w", m.def.Name, err)
		}
	}
	return nil
}

// Install validates the full graph before starting anything. No handler
// executes until every registration and subscription in this batch succeeds.
func (h *Host) Install(defs ...Definition) (err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.relay == nil || h.namespace == "" {
		return errors.New("closed or unconfigured mod host")
	}
	order, err := h.resolve(defs)
	if err != nil {
		return err
	}
	var batch []*installed
	var ready atomic.Bool
	defer func() {
		if !ready.Load() {
			for _, m := range slices.Backward(batch) {
				err = errors.Join(err, m.shutdown())
			}
		}
	}()
	var bindings []core.Binding
	var owners []*installed
	for _, d := range order {
		ctx, cancel := context.WithCancel(context.Background())
		m := &installed{def: d, owner: Identity{Namespace: h.namespace, ID: d.Name, Provider: true}, ctx: ctx, cancel: cancel, ready: &ready}
		batch = append(batch, m)
		if d.Start != nil {
			if err := hook(func() error { return d.Start(ctx) }); err != nil {
				return fmt.Errorf("start %s: %w", d.Name, err)
			}
		}
		for name, method := range d.Methods {
			wire := core.Method{Name: d.Name + "." + name, Input: method.Input, Output: method.Output, Description: method.Description}
			bindings = append(bindings, core.Binding{Owner: m.owner, Method: wire, Handler: m.wrap(method.Run)})
			owners = append(owners, m)
		}
		for name, event := range d.Events {
			wire := core.Method{Name: d.Name + "." + name, Event: true, Input: event.Input}
			bindings = append(bindings, core.Binding{Owner: m.owner, Method: wire})
			owners = append(owners, m)
		}
	}
	remove, err := h.relay.RegisterBatch(bindings)
	if err != nil {
		return fmt.Errorf("register: %w", err)
	}
	for i, fn := range remove {
		owners[i].remove = append(owners[i].remove, fn)
	}
	for _, m := range batch {
		for name, listener := range m.def.Subscriptions {
			handler := m.wrap(func(ctx Context, b json.RawMessage) (json.RawMessage, error) { return nil, listener(ctx, b) })
			off, err := h.relay.Listen(m.ctx, m.owner, name, handler)
			if err != nil {
				return fmt.Errorf("subscribe %s to %s: %w", m.def.Name, name, err)
			}
			m.remove = append(m.remove, off)
		}
	}
	h.state.Lock()
	defer h.state.Unlock()
	for _, m := range batch {
		h.mods[m.def.Name] = m
		h.order = append(h.order, m.def.Name)
	}
	ready.Store(true)
	return nil
}

// List returns detached metadata in startup order.
func (h *Host) List() []Manifest {
	h.state.RLock()
	defer h.state.RUnlock()
	out := make([]Manifest, 0, len(h.order))
	for _, name := range h.order {
		out = append(out, h.mods[name].def.Manifest())
	}
	return out
}

func (h *Host) Uninstall(name string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	m := h.mods[name]
	if m == nil {
		return fmt.Errorf("%s is not installed", name)
	}
	for _, other := range h.order {
		if _, ok := h.mods[other].def.Requires[name]; ok {
			return fmt.Errorf("%s requires %s", other, name)
		}
	}
	h.state.Lock()
	delete(h.mods, name)
	i := slices.Index(h.order, name)
	h.order = slices.Delete(h.order, i, i+1)
	h.state.Unlock()
	return m.shutdown()
}

// Close drains dependents before their dependencies and leaves the relay running.
func (h *Host) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	var err error
	for _, name := range slices.Backward(h.order) {
		err = errors.Join(err, h.mods[name].shutdown())
	}
	h.state.Lock()
	defer h.state.Unlock()
	clear(h.mods)
	h.order = nil
	return err
}
