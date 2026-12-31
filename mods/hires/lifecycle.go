package hires

import (
	"context"
	"sync"
)

// Keep entries only while a caller holds or waits for the hire's lock.
type hireLifecycle struct {
	mu      sync.Mutex
	entries map[string]*hireLock
}

type hireLock struct {
	held  chan struct{}
	users int
}

func (l *hireLifecycle) acquire(ctx context.Context, id string) (func(), error) {
	if !uuid.MatchString(id) {
		return nil, invalid("expected a hire UUID")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l.mu.Lock()
	if l.entries == nil {
		l.entries = make(map[string]*hireLock)
	}
	entry := l.entries[id]
	if entry == nil {
		entry = &hireLock{held: make(chan struct{}, 1)}
		l.entries[id] = entry
	}
	entry.users++
	l.mu.Unlock()

	done := func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		entry.users--
		if entry.users == 0 {
			delete(l.entries, id)
		}
	}
	select {
	case <-ctx.Done():
		done()
		return nil, ctx.Err()
	case entry.held <- struct{}{}:
		release := func() {
			<-entry.held
			done()
		}
		if err := ctx.Err(); err != nil {
			release()
			return nil, err
		}
		return release, nil
	}
}
