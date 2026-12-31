package core

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// Config is immutable after New. Missing authentication or policy denies
// external access. Hooks are trusted, concurrent and must respect cancellation.
type Config struct {
	Authenticate func(context.Context, string) (Identity, error)
	// Authorize is called for the original caller and separately for every
	// intermediary. Every subject must be allowed to perform the action.
	Authorize func(ctx context.Context, subject Identity, request Access) bool
	// Connection observes authenticated opens and closes, without exposing tokens.
	Connection func(id string, who Identity, open bool)
	Logger     *slog.Logger
	Limits     Limits
}

type Limits struct {
	Connections, Concurrent, PerConnection, Queue, Methods, Subscriptions, Depth, Bytes int
	Timeout, Heartbeat                                                                  time.Duration
}

func fallback[T ~int | ~int64](v, def T) T {
	if v > 0 {
		return v
	}
	return def
}

type key struct{ namespace, name string }

type Runtime struct {
	cfg      Config
	ctx      context.Context
	cancel   context.CancelFunc
	work     []chan struct{}
	handlers []chan struct{}
	sockets  chan struct{}
	mu       sync.RWMutex
	peers    map[*peer]bool
	methods  map[key]*entry
	subs     map[*entry]map[*peer]bool
}

func New(cfg Config) *Runtime {
	l := &cfg.Limits
	l.Connections = fallback(l.Connections, 1024)
	l.Concurrent = fallback(l.Concurrent, 256)
	l.PerConnection = fallback(l.PerConnection, 32)
	l.Queue = fallback(l.Queue, 64)
	l.Methods = fallback(l.Methods, 1024)
	l.Subscriptions = fallback(l.Subscriptions, 128)
	l.Depth = fallback(l.Depth, 8)
	l.Bytes = fallback(l.Bytes, 1<<20)
	l.Timeout = fallback(l.Timeout, 30*time.Second)
	l.Heartbeat = fallback(l.Heartbeat, 30*time.Second)
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	// A parent waiting for a nested local method cannot consume its child's slot.
	work := make([]chan struct{}, l.Depth)
	handlers := make([]chan struct{}, l.Depth)
	for i := range handlers {
		work[i] = make(chan struct{}, l.Concurrent)
		handlers[i] = make(chan struct{}, l.Concurrent)
	}
	return &Runtime{
		cfg: cfg, ctx: ctx, cancel: cancel,
		work:     work,
		handlers: handlers,
		sockets:  make(chan struct{}, l.Connections),
		peers:    make(map[*peer]bool),
		methods:  make(map[key]*entry),
		subs:     make(map[*entry]map[*peer]bool),
	}
}

// Disconnect closes a principal's current sockets. The host must also
// invalidate its credential to prevent new sessions.
func (r *Runtime) Disconnect(namespace, id string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for p := range r.peers {
		if p.who.Namespace == namespace && p.who.ID == id {
			p.stop()
		}
	}
}

// Close cancels active requests and socket handlers, including hijacked connections.
func (r *Runtime) Close() { r.cancel() }

// Run serves plain HTTP until shutdown. Use ServeHTTP to embed behind TLS.
func (r *Runtime) Run(ctx context.Context, addr string) error {
	s := &http.Server{
		Addr: addr, Handler: r,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       r.cfg.Limits.Timeout,
		WriteTimeout:      r.cfg.Limits.Timeout + 5*time.Second,
		IdleTimeout:       time.Minute,
	}
	defer r.Close()
	stop := context.AfterFunc(ctx, r.Close)
	defer stop()
	done := make(chan struct{})
	go func() {
		<-r.ctx.Done()
		drain, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if s.Shutdown(drain) != nil {
			_ = s.Close()
		}
		close(done)
	}()
	err := s.ListenAndServe()
	if err == http.ErrServerClosed {
		<-done
		return nil
	}
	return err
}

func (r *Runtime) allowed(ctx context.Context, a Access) bool {
	if ctx.Err() != nil || r.ctx.Err() != nil || r.cfg.Authorize == nil {
		return false
	}
	check := func(subject Identity) bool {
		request := a
		request.Via = append([]Identity(nil), a.Via...)
		return r.cfg.Authorize(ctx, subject, request)
	}
	if !check(a.Caller) {
		return false
	}
	for _, subject := range a.Via {
		if !check(subject) {
			return false
		}
	}
	return ctx.Err() == nil
}

func (r *Runtime) tryWork(depth int) bool {
	select {
	case r.work[depth] <- struct{}{}:
		return true
	default:
		return false
	}
}

func (r *Runtime) protect(err *error) {
	if recover() != nil {
		r.cfg.Logger.Error("relay callback panicked")
		*err = failure
	}
}
