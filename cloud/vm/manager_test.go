package cloudvm

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"testing"
	"time"
)

// The state store is shared by independent managers, like two server replicas.
type fakeProvider struct {
	mu                        sync.Mutex
	states                    map[string]State
	rev                       map[string]int
	boots, snapshots, deletes int
	online, disk, snapshot    bool
	snapshotErr, deleteErr    error
}

func fake() *fakeProvider { return &fakeProvider{states: map[string]State{}, rev: map[string]int{}} }

func (p *fakeProvider) List(context.Context) (map[string]State, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return maps.Clone(p.states), nil
}

func (p *fakeProvider) Load(_ context.Context, id string) (State, string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rev[id] == 0 {
		return State{}, "", nil
	}
	return p.states[id], fmt.Sprint(p.rev[id]), nil
}

func (p *fakeProvider) Save(_ context.Context, id string, s State, rev string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rev[id] == 0 && rev != "" || p.rev[id] != 0 && rev != fmt.Sprint(p.rev[id]) {
		return ErrConflict
	}
	p.rev[id]++
	p.states[id] = s
	return nil
}

func (p *fakeProvider) Wake(context.Context, string) (VM, error) {
	fresh := !p.online
	if fresh {
		p.boots++
	}
	p.online = true
	p.disk = true
	return guest{fresh: fresh}, nil
}

func (p *fakeProvider) Running(context.Context, string) (VM, error) {
	if !p.online {
		return nil, ErrAsleep
	}
	return guest{}, nil
}

func (p *fakeProvider) Snapshot(context.Context, string) error {
	p.snapshots++
	p.online = false
	p.snapshot = p.snapshotErr == nil
	return p.snapshotErr
}

func (p *fakeProvider) Delete(context.Context, string) error {
	p.deletes++
	if p.deleteErr != nil {
		return p.deleteErr
	}
	p.disk = false
	p.online = false
	p.snapshot = false
	return nil
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func noop(context.Context, VM) error { return nil }

func TestLifecycle(t *testing.T) {
	ctx := t.Context()
	p := fake()
	m := New(p)
	const id = "cloud-123"
	sleeping := func() {
		t.Helper()
		if err := New(p).Inspect(ctx, id, noop); !errors.Is(err, ErrAsleep) {
			t.Fatal(err)
		}
	}
	send := func(fresh bool) {
		t.Helper()
		check(t, New(p).Run(ctx, id, func(_ context.Context, v VM) error {
			if v.Fresh() != fresh {
				t.Fatalf("fresh = %v", v.Fresh())
			}
			return nil
		}))
	}
	sleeping()
	send(true)
	send(false)
	active := p.states[id].Active
	check(t, m.Inspect(ctx, id, noop))
	if p.states[id].Active != active {
		t.Fatal("inspection reset idle clock")
	}
	check(t, m.Sweep(ctx, time.Hour, nil))
	check(t, m.Sweep(ctx, 0, func(string) bool { return false }))
	if p.snapshots != 0 {
		t.Fatal("busy VM slept")
	}
	p.snapshotErr = errors.New("snapshot failed")
	if !errors.Is(m.Sweep(ctx, 0, nil), p.snapshotErr) {
		t.Fatal("lost failure")
	}
	p.snapshotErr = nil
	check(t, New(p).Sweep(ctx, 0, func(string) bool { return false }))
	sleeping()
	if p.online || !p.snapshot || !p.disk || p.boots != 1 {
		t.Fatal("bad idle state")
	}
	send(true)
	if p.boots != 2 {
		t.Fatal("did not resume")
	}
	p.deleteErr = errors.New("delete failed")
	if !errors.Is(m.Kill(ctx, id), p.deleteErr) {
		t.Fatal("lost failure")
	}
	if !errors.Is(New(p).Run(ctx, id, noop), ErrKilled) {
		t.Fatal("resurrection")
	}
	p.deleteErr = nil
	check(t, New(p).Sweep(ctx, time.Hour, nil))
	if p.snapshot || p.disk || p.online || p.deletes != 2 {
		t.Fatal("cleanup failed")
	}
	check(t, m.Kill(ctx, id))
	if !errors.Is(m.Inspect(ctx, id, noop), ErrKilled) {
		t.Fatal("inspected deleted VM")
	}
}

func TestKillWhileSending(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	p := fake()
	started, finish := make(chan struct{}), make(chan struct{})
	sent, killed := make(chan error, 1), make(chan error, 1)
	go func() {
		sent <- New(p).Run(ctx, "cloud-a", func(ctx context.Context, v VM) error {
			close(started)
			select {
			case <-finish:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	<-started
	check(t, New(p).Sweep(ctx, 0, nil))
	if p.snapshots != 0 {
		t.Fatal("swept a live lease")
	}
	go func() { killed <- New(p).Kill(ctx, "cloud-a") }()
	for {
		s, _, _ := p.Load(ctx, "cloud-a")
		if s.Killed {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	if !errors.Is(New(p).Run(ctx, "cloud-a", noop), ErrKilled) {
		t.Fatal("queued send passed tombstone")
	}
	close(finish)
	if !errors.Is(<-sent, ErrKilled) {
		t.Fatal("send succeeded after kill")
	}
	check(t, <-killed)
	if p.disk || p.online || p.boots != 1 {
		t.Fatal("leaked VM")
	}
}

func TestConcurrentWake(t *testing.T) {
	p := fake()
	ctx := t.Context()
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- New(p).Run(ctx, "cloud-a", noop) }()
	}
	check(t, <-results)
	check(t, <-results)
	if p.boots != 1 {
		t.Fatal("duplicate VM")
	}
}

func TestExpiredLeaseAndCanceledBootstrap(t *testing.T) {
	p := fake()
	check(t, p.Save(t.Context(), "cloud-a", State{Lease: "lost", Dirty: true, Until: time.Now().Add(-time.Second)}, ""))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if !errors.Is(New(p).Run(ctx, "cloud-a", func(ctx context.Context, _ VM) error { cancel(); return ctx.Err() }), context.Canceled) {
		t.Fatal("lost cancellation")
	}
	check(t, New(p).Run(t.Context(), "cloud-a", func(_ context.Context, v VM) error {
		if !v.Fresh() {
			t.Fatal("skipped bootstrap retry")
		}
		return nil
	}))
}
