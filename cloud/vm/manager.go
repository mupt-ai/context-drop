// Package cloudvm serializes Pi bootstrap, idle shutdown and permanent deletion
// across server replicas. Agent IDs are immutable and never reused.
package cloudvm

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"regexp"
	"time"
)

var (
	ErrAsleep   = errors.New("cloud agent is asleep")
	ErrKilled   = errors.New("cloud agent was killed")
	ErrConflict = errors.New("cloud agent state changed")
	validID     = regexp.MustCompile("^[a-z][a-z0-9-]{0,49}[a-z0-9]$")
)

type VM interface {
	Fresh() bool
	Exec(context.Context, []string, []byte) ([]byte, error)
}

// State contains no guest configuration or credentials. Killed is permanent.
// A crashed holder leaves a bounded lease. Dirty includes partial provisioning.
type State struct {
	Lease                                 string
	Until, Active                         time.Time
	Dirty, Ready, Killed, SnapshotPending bool
}

// Provider operations must be idempotent by ID. Load returns the zero state
// and empty revision for an unknown ID. Save compares revisions atomically,
// returning ErrConflict if the record changed. List includes partial creations.
type Provider interface {
	List(context.Context) (map[string]State, error)
	Load(context.Context, string) (State, string, error)
	Save(context.Context, string, State, string) error
	Running(ctx context.Context, id string) (VM, error)
	Wake(ctx context.Context, id string) (VM, error)
	Snapshot(ctx context.Context, id string) error
	Delete(ctx context.Context, id string) error
}

type Manager struct{ p Provider }

func New(p Provider) *Manager { return &Manager{p} }

type guest struct {
	VM
	fresh bool
}

func (g guest) Fresh() bool { return g.fresh }

func (m *Manager) Run(ctx context.Context, id string, fn func(context.Context, VM) error) error {
	return m.withLease(ctx, id, run, nil, func(ctx context.Context, s *State) error {
		ready := s.Ready
		s.Ready = false
		s.SnapshotPending = false
		vm, err := m.p.Wake(ctx, id)
		if err == nil {
			err = fn(ctx, guest{vm, !ready || vm.Fresh()})
		}
		s.Ready = err == nil
		s.Active = time.Now()
		return err
	})
}

// Kill fences subsequent sends before waiting on any running bootstrap.
func (m *Manager) Kill(ctx context.Context, id string) error {
	return m.withLease(ctx, id, kill, nil, func(ctx context.Context, s *State) error {
		if err := m.p.Delete(ctx, id); err != nil {
			return err
		}
		s.Dirty = false
		s.Ready = false
		return nil
	})
}

// Sweep skips leased agents. Failed deletions are retried even if canSleep
// no longer knows the agent.
func (m *Manager) Sweep(ctx context.Context, idle time.Duration, canSleep func(string) bool) error {
	states, err := m.p.List(ctx)
	if err != nil {
		return err
	}
	eligible := func(s State) bool {
		return s.Dirty && time.Now().After(s.Until) && (s.Killed || time.Since(s.Active) >= idle)
	}
	var errs []error
	for id, s := range states {
		if ctx.Err() != nil {
			return errors.Join(ctx.Err(), errors.Join(errs...))
		}
		if !eligible(s) {
			continue
		}
		if s.Killed {
			err = m.Kill(ctx, id)
		} else {
			err = m.withLease(ctx, id, sweep, eligible, func(ctx context.Context, s *State) error {
				if !s.SnapshotPending && canSleep != nil && !canSleep(id) {
					s.Active = time.Now()
					return nil
				}
				s.Ready = false
				s.SnapshotPending = true
				// Persist intent before taking the guest offline.
				current, rev, err := m.p.Load(ctx, id)
				if err != nil {
					return err
				}
				if current.Killed {
					return ErrKilled
				}
				if current.Lease != s.Lease {
					return ErrConflict
				}
				if err = m.p.Save(ctx, id, *s, rev); err != nil {
					return err
				}
				if err := m.p.Snapshot(ctx, id); err != nil {
					return err
				}
				s.SnapshotPending = false
				s.Dirty = false
				return nil
			})
		}
		if err != nil && !errors.Is(err, ErrKilled) {
			errs = append(errs, fmt.Errorf("%s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// Inspect serializes read-only guest calls with shutdown, without starting
// an instance or changing the last activity time.
func (m *Manager) Inspect(ctx context.Context, id string, fn func(context.Context, VM) error) error {
	return m.withLease(ctx, id, inspect, nil, func(ctx context.Context, s *State) error {
		vm, err := m.p.Running(ctx, id)
		if err != nil {
			return err
		}
		return fn(ctx, vm)
	})
}

type action int

const (
	run action = iota
	kill
	sweep
	inspect
)

func (m *Manager) withLease(ctx context.Context, id string, a action, check func(State) bool, fn func(context.Context, *State) error) (err error) {
	if !validID.MatchString(id) {
		return errors.New("invalid cloud agent ID")
	}
	token := rand.Text()
	for {
		s, rev, e := m.p.Load(ctx, id)
		if e != nil {
			return e
		}
		if s.Killed && a != kill {
			return ErrKilled
		}
		if check != nil && !check(s) {
			return nil
		}
		if a == kill && !s.Killed {
			s.Killed = true
			s.Dirty = true
			if e = m.p.Save(ctx, id, s, rev); e != nil && !errors.Is(e, ErrConflict) {
				return e
			}
			continue
		}
		if time.Now().Before(s.Until) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(250 * time.Millisecond):
				continue
			}
		}
		if a == inspect && !s.Ready {
			return ErrAsleep
		}
		op, cancel := context.WithTimeout(ctx, 4*time.Minute)
		s.Lease = token
		s.Until = time.Now().Add(5 * time.Minute)
		s.Dirty = true
		pending := s
		if a != inspect {
			pending.Ready = false
		}
		if a == run {
			pending.SnapshotPending = false
		}
		e = m.p.Save(op, id, pending, rev)
		if e != nil {
			cancel()
			if errors.Is(e, ErrConflict) {
				continue
			}
			return e
		}
		defer cancel()
		defer func() {
			release, done := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer done()
			err = errors.Join(err, m.release(release, id, s))
		}()
		return fn(op, &s)
	}
}

func (m *Manager) release(ctx context.Context, id string, s State) error {
	for {
		current, rev, err := m.p.Load(ctx, id)
		if err != nil {
			return err
		}
		if current.Lease != s.Lease {
			return errors.New("cloud VM lease lost")
		}
		// A concurrent Kill owns the tombstone and cleanup, even after a snapshot.
		killed := current.Killed && !s.Killed
		next := s
		if killed {
			next = current
		}
		next.Lease = ""
		next.Until = time.Time{}
		err = m.p.Save(ctx, id, next, rev)
		if errors.Is(err, ErrConflict) {
			continue
		}
		if killed {
			return errors.Join(ErrKilled, err)
		}
		return err
	}
}
