package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"contextdrop.dev/context-drop/core"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// Export is a method and its handler, or an event with no handler.
type Export struct {
	Method
	Handle func(*ProviderCall, json.RawMessage) (json.RawMessage, error)
}

// ProviderCall represents one relay-authenticated invocation. Its context and
// ability to issue nested requests expire when the handler returns or is canceled.
type ProviderCall struct {
	ctx    context.Context
	s      *providerSession
	parent string
	access core.Access
}

func (c *ProviderCall) Context() context.Context { return c.ctx }

// Access returns the original caller, ordered intermediaries and destination.
func (c *ProviderCall) Access() core.Access {
	a := c.access
	a.Via = slices.Clone(a.Via)
	return a
}

// Invoke calls another method within this invocation and implements modkit.Invoker.
func (c *ProviderCall) Invoke(name string, input json.RawMessage) (json.RawMessage, error) {
	return c.request("invoke", name, input)
}

// Publish emits an event within this invocation, subject to relay policy.
func (c *ProviderCall) Publish(name string, input json.RawMessage) error {
	_, err := c.request("publish", name, input)
	return err
}

func (c *ProviderCall) request(op, name string, input json.RawMessage) (json.RawMessage, error) {
	if !json.Valid(input) {
		return nil, errors.New("sdk: expected JSON input")
	}
	out, err := c.s.exchange(c.ctx, core.Request{Op: op, Parent: c.parent, Name: name, Input: input})
	if errors.Is(err, errProviderFrameSize) {
		return nil, providerFrameError()
	}
	return out, err
}

// ProviderOptions configures the provider connection. The zero value uses the
// defaults of a standalone relay.
type ProviderOptions struct {
	// MaxFrameBytes is the relay's frame limit in either direction. Zero uses 1 MiB.
	// Set this to match any custom relay limit. Minimum: 512 bytes.
	MaxFrameBytes int
}

// ServeProvider registers exports using the client's provider bearer identity
// and serves them until ctx ends, the connection fails, or registration fails.
// Exports become visible individually; disconnect removes them all. No requests
// are retried. Call ServeProvider again to reconnect and re-register.
// Handlers run concurrently and must honor cancellation; shutdown does not wait
// for them. The SDK accepts at most 32 concurrent handlers per connection.
func (c *Client) ServeProvider(ctx context.Context, opts ProviderOptions, exports ...Export) error {
	maxFrame := opts.MaxFrameBytes
	if maxFrame == 0 {
		maxFrame = 1 << 20
	}
	if maxFrame < 512 {
		return errors.New("sdk: provider frame limit must be at least 512 bytes")
	}
	if len(exports) == 0 {
		return errors.New("sdk: expected at least one provider export")
	}
	handlers := make(map[string]Export, len(exports))
	for _, e := range exports {
		if _, exists := handlers[e.Name]; exists || e.Name == "" || e.Event != (e.Handle == nil) {
			return fmt.Errorf("sdk: invalid or duplicate export %q", e.Name)
		}
		handlers[e.Name] = e
	}

	setup, finish := context.WithTimeout(ctx, 35*time.Second)
	defer finish()
	conn, err := c.dialRelay(setup)
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(int64(maxFrame))
	run, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	s := &providerSession{
		ctx: run, stop: stop, conn: conn, handlers: handlers, maxFrame: maxFrame,
		pending: make(map[string]chan core.Response), calls: make(map[string]context.CancelFunc),
	}
	go func() { stop(s.read()) }()
	for _, e := range exports {
		if _, err := s.exchange(setup, core.Request{Op: "register", Method: &e.Method}); err != nil {
			return fmt.Errorf("sdk: register %q: %w", e.Name, err)
		}
	}
	finish()
	<-run.Done()
	return context.Cause(run)
}

type providerSession struct {
	ctx      context.Context
	stop     context.CancelCauseFunc
	conn     *websocket.Conn
	handlers map[string]Export
	maxFrame int
	next     atomic.Uint64

	mu      sync.Mutex
	pending map[string]chan core.Response
	calls   map[string]context.CancelFunc
}

func (s *providerSession) exchange(ctx context.Context, q core.Request) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	q.ID = "provider-" + strconv.FormatUint(s.next.Add(1), 10)
	reply := make(chan core.Response, 1)
	s.mu.Lock()
	s.pending[q.ID] = reply
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.pending, q.ID)
		s.mu.Unlock()
	}()
	if err := s.write(q); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, context.Cause(s.ctx)
	case f := <-reply:
		if f.Error != nil {
			return nil, f.Error
		}
		return f.Result, nil
	}
}

var errProviderFrameSize = errors.New("sdk: provider frame exceeds the configured byte limit")

func providerFrameError() *core.Error {
	return &core.Error{Code: "frame_too_large", Message: "provider frame exceeds the byte limit"}
}

func (s *providerSession) write(q core.Request) error {
	b, err := json.Marshal(q)
	if err != nil {
		return err
	}
	if len(b) > s.maxFrame {
		return errProviderFrameSize
	}
	// A caller cancellation must not interrupt a socket write and disconnect
	// unrelated calls. The connection still has a bounded write timeout.
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	if err := s.conn.Write(ctx, websocket.MessageText, b); err != nil {
		s.stop(err)
		return err
	}
	return nil
}

func (s *providerSession) read() error {
	for {
		var f core.Response
		if err := wsjson.Read(s.ctx, s.conn, &f); err != nil {
			return err
		}
		if f.ID == "" || len(f.ID) > 128 {
			return errors.New("sdk: invalid provider frame ID")
		}
		switch f.Op {
		case "result":
			s.mu.Lock()
			if ch := s.pending[f.ID]; ch != nil {
				delete(s.pending, f.ID)
				ch <- f
			}
			s.mu.Unlock()
		case "cancel":
			s.mu.Lock()
			cancel := s.calls[f.ID]
			s.mu.Unlock()
			if cancel != nil {
				cancel()
			}
		case "invoke":
			if err := s.start(f); err != nil {
				return err
			}
		default:
			return errors.New("sdk: unexpected provider frame")
		}
	}
}

func (s *providerSession) start(f core.Response) error {
	handle := s.handlers[f.Name].Handle
	if handle == nil || f.Access == nil || f.Access.Action != "invoke" || f.Access.Name != f.Name || !f.Access.Owner.Provider || !json.Valid(f.Input) {
		return errors.New("sdk: invalid provider invocation")
	}
	s.mu.Lock()
	if s.calls[f.ID] != nil {
		s.mu.Unlock()
		return errors.New("sdk: duplicate provider invocation")
	}
	if len(s.calls) >= 32 {
		s.mu.Unlock()
		return s.write(core.Request{Op: "result", ID: f.ID, Error: &core.Error{Code: "busy", Message: "provider at capacity"}})
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.calls[f.ID] = cancel
	s.mu.Unlock()
	go func() {
		defer cancel()
		defer func() {
			s.mu.Lock()
			delete(s.calls, f.ID)
			s.mu.Unlock()
		}()
		call := &ProviderCall{ctx: ctx, s: s, parent: f.ID, access: *f.Access}
		result, failure := runProviderHandler(handle, call, f.Input)
		canceled := ctx.Err() != nil
		cancel()
		if !canceled {
			if err := s.write(core.Request{Op: "result", ID: f.ID, Result: result, Error: failure}); errors.Is(err, errProviderFrameSize) {
				_ = s.write(core.Request{Op: "result", ID: f.ID, Error: providerFrameError()})
			}
		}
	}()
	return nil
}

func runProviderHandler(handle func(*ProviderCall, json.RawMessage) (json.RawMessage, error), call *ProviderCall, input json.RawMessage) (out json.RawMessage, failure *core.Error) {
	defer func() {
		if recover() != nil {
			out, failure = nil, &core.Error{Code: "internal", Message: "operation failed"}
		}
	}()
	out, err := handle(call, input)
	if err != nil {
		if !errors.As(err, &failure) || failure == nil {
			failure = &core.Error{Code: "internal", Message: "operation failed"}
		}
		return nil, failure
	}
	if !json.Valid(out) {
		return nil, &core.Error{Code: "invalid_output", Message: "provider returned invalid JSON"}
	}
	return out, nil
}
