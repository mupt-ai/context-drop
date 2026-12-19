package pool

import (
	"context"
	"fmt"
	"sync"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
)

// Scans lets everything a daemon does share its scans of the machine: its own report every few
// seconds, and each read, send, ask and seen it answers for the org. One scan runs at a time, and a
// request that comes in while one runs waits for it, so a burst of requests costs one scan, not one
// each: requests arriving faster than scans finish used to pile up without end (#168).
type Scans struct {
	// Reuse is how long after a scan began its result still answers a request; zero is a second.
	Reuse time.Duration
	// Timeout bounds a scan; zero is 30 seconds. Every request waits on the one running, so a command
	// that hangs (ps, lsof, a multiplexer) must not hold it for good: what discovery runs stops when
	// the scan's context ends.
	Timeout time.Duration

	mu      sync.Mutex
	running *scan
	last    *scan // the last that finished without an error
}

// scan is one look at the machine: what Machine.Agents reports, and what was found to report it.
type scan struct {
	began     time.Time
	done      chan struct{}
	env       *agents.Env
	providers []agents.Provider
	idx       agents.Index
	list      []Agent
	waiting   map[string]*blockedWait
	err       error
}

type freshKey struct{}

// fresh asks for a scan that began after now: one that sees a session that may have started since
// the last. A request whose session is not found looks again this way before it says so.
func fresh(ctx context.Context) context.Context {
	return context.WithValue(ctx, freshKey{}, time.Now())
}

// get returns a scan from run, sharing it with the other callers.
func (c *Scans) get(ctx context.Context, run func(context.Context) *scan) (*scan, error) {
	reuse := c.Reuse
	if reuse <= 0 {
		reuse = time.Second
	}
	after, isFresh := ctx.Value(freshKey{}).(time.Time)
	usable := func(s *scan) bool {
		if isFresh {
			return !s.began.Before(after)
		}
		return time.Since(s.began) < reuse
	}
	for {
		c.mu.Lock()
		if s := c.last; s != nil && usable(s) {
			c.mu.Unlock()
			return s, nil
		}
		if s := c.running; s != nil {
			c.mu.Unlock()
			select {
			case <-s.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			// A fresh caller waits out a scan that began before it asked, then looks again.
			if !isFresh || !s.began.Before(after) {
				return s, s.err
			}
			continue
		}
		s := &scan{began: time.Now(), done: make(chan struct{})}
		c.running = s
		c.mu.Unlock()
		// The scan is shared, so one caller giving up does not end it for the others.
		timeout := c.Timeout
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		scanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		got := run(scanCtx)
		s.env, s.providers, s.idx, s.list, s.err = got.env, got.providers, got.idx, got.list, got.err
		if s.err == nil && scanCtx.Err() != nil {
			// Cut short, it may be missing sessions: an error, not a list to report or reuse.
			s.err = fmt.Errorf("scanning this machine took over %v: %w", timeout, scanCtx.Err())
		}
		cancel()
		c.mu.Lock()
		c.running = nil
		if s.err == nil {
			s.trackWaits(c.last)
			c.last = s
		}
		c.mu.Unlock()
		close(s.done)
		return s, s.err
	}
}
