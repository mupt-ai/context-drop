package local

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/agents"
)

// scanProvider is a harness whose sessions are set by the test, and which counts its scans. A scan
// waits on gate when gate is set.
type scanProvider struct {
	mu       sync.Mutex
	sessions []agents.Session
	scans    atomic.Int32
	entered  chan struct{}
	gate     chan struct{}
}

func (*scanProvider) Kind() string { return agentapi.Pi }
func (p *scanProvider) Discover(context.Context, *agents.Env) ([]agents.Session, error) {
	p.scans.Add(1)
	if p.entered != nil {
		select {
		case p.entered <- struct{}{}:
		default:
		}
	}
	if p.gate != nil {
		<-p.gate
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]agents.Session(nil), p.sessions...), nil
}
func (*scanProvider) Transcript(context.Context, *agents.Env, agents.Session) ([]agents.Message, error) {
	return nil, nil
}
func (*scanProvider) Send(context.Context, *agents.Env, agents.Session, string, agents.SendOptions) (agents.Delivery, error) {
	return agents.Delivery{}, nil
}

func (p *scanProvider) start(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sessions = append(p.sessions, agents.Session{ID: id, Agent: agentapi.Pi, NativeID: id, Status: agentapi.StatusIdle})
}

func scanMachine(p *scanProvider) Machine {
	return Machine{
		Name: "devbox",
		NewEnv: func() (*agents.Env, error) {
			return &agents.Env{
				Home:      "/nonexistent",
				Getenv:    func(string) string { return "" },
				Processes: func(context.Context) (map[int]agents.Process, error) { return map[int]agents.Process{}, nil },
				Run: func(context.Context, []byte, string, ...string) ([]byte, error) {
					return nil, errors.New("no multiplexer here")
				},
			}, nil
		},
		Providers: func() []agents.Provider { return []agents.Provider{p} },
		Scans:     &Scans{},
	}
}

// Requests that come in while a scan runs wait for it instead of each starting their own.
func TestRequestsShareTheScanThatIsRunning(t *testing.T) {
	p := &scanProvider{entered: make(chan struct{}, 1), gate: make(chan struct{})}
	p.start("pi-0000000a")
	m := scanMachine(p)
	var wg sync.WaitGroup
	wg.Go(func() { m.Agents(context.Background()) })
	<-p.entered
	errs := make(chan error, 20)
	for range 10 {
		wg.Go(func() {
			_, err := m.Agents(context.Background())
			errs <- err
		})
		wg.Go(func() {
			_, err := m.Read(context.Background(), agentapi.LocalRead{ID: "pi-0000000a"})
			errs <- err
		})
	}
	time.Sleep(50 * time.Millisecond) // let them all reach the running scan
	close(p.gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := p.scans.Load(); n != 1 {
		t.Fatalf("%d scans for 21 requests during one, want 1", n)
	}
}

// A request for a session that started after the scan it was given looks again before it says the
// session is not there; one for a session that is not there costs one more scan, not more.
func TestARequestLooksAgainForASessionTheScanMissed(t *testing.T) {
	p := &scanProvider{}
	m := scanMachine(p)
	if _, err := m.Agents(context.Background()); err != nil {
		t.Fatal(err)
	}
	p.start("pi-0000000b")
	shared := Shared{Local: m, Added: func() []string { return []string{"pi-0000000b"} }, Folders: func() []string { return nil }}
	if _, err := shared.Read(context.Background(), agentapi.LocalRead{ID: "pi-0000000b"}); err != nil {
		t.Fatalf("a session started after the last scan: %v", err)
	}
	if n := p.scans.Load(); n != 2 {
		t.Fatalf("%d scans, want 2: the first, and one look again", n)
	}
	var e *agentapi.Error
	if _, err := m.Read(context.Background(), agentapi.LocalRead{ID: "pi-0000000c"}); !errors.As(err, &e) || e.Code != "not_found" {
		t.Fatalf("a session that is not there: %v", err)
	}
	if n := p.scans.Load(); n != 3 {
		t.Fatalf("%d scans, want 3: one more for the missing session", n)
	}
}

// A request that gives up does not end the scan the others are waiting for.
func TestAScanOutlivesTheRequestThatStartedIt(t *testing.T) {
	p := &scanProvider{entered: make(chan struct{}, 1), gate: make(chan struct{})}
	p.start("pi-0000000a")
	m := scanMachine(p)
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := m.Agents(ctx)
		first <- err
	}()
	<-p.entered
	second := make(chan []agentapi.Agent, 1)
	go func() {
		list, _ := m.Agents(context.Background())
		second <- list
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	close(p.gate)
	<-first
	if list := <-second; len(list) != 1 {
		t.Fatalf("the waiting request got %v", list)
	}
}

// A scan that hangs ends at its timeout, so the requests waiting on it, and the next scan, go on.
func TestAHungScanEndsAtItsTimeout(t *testing.T) {
	p := &hangingProvider{}
	m := scanMachine(&scanProvider{})
	m.Providers = func() []agents.Provider { return []agents.Provider{p} }
	m.Scans.Timeout = 50 * time.Millisecond
	done := make(chan struct{})
	go func() {
		m.Agents(context.Background())
		m.Agents(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("requests still waiting on a hung scan")
	}
	if n := p.scans.Load(); n < 2 {
		t.Fatalf("%d scans: the one after the hung scan never ran", n)
	}
}

// hangingProvider's first scan waits until its context ends, as a command that hangs does.
type hangingProvider struct{ scanProvider }

func (p *hangingProvider) Discover(ctx context.Context, env *agents.Env) ([]agents.Session, error) {
	if p.scans.Add(1) == 1 {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, nil
}
