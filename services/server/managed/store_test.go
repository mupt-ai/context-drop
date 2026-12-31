package managed

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/services/server/db"
)

var ctx = context.Background()

// stores runs fn on a fresh store in SQLite, and in Postgres when CONTEXT_DROP_TEST_POSTGRES names one:
// the ledger's locking is the database's, and the two lock differently.
func stores(t *testing.T, fn func(t *testing.T, s *Store, clock *clock)) {
	t.Run("sqlite", func(t *testing.T) {
		d, err := db.Open(filepath.Join(t.TempDir(), "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { d.Close() })
		s, c := newStore(t, d)
		fn(t, s, c)
	})
	t.Run("postgres", func(t *testing.T) {
		base := os.Getenv("CONTEXT_DROP_TEST_POSTGRES")
		if base == "" {
			t.Skip("CONTEXT_DROP_TEST_POSTGRES is not set")
		}
		admin, err := db.Open(base)
		if err != nil {
			t.Fatal(err)
		}
		b := make([]byte, 6)
		_, _ = rand.Read(b)
		name := "cdtest_managed_" + hex.EncodeToString(b)
		if _, err := admin.DB.Exec("CREATE DATABASE " + name); err != nil {
			t.Fatal(err)
		}
		admin.Close()
		u, _ := url.Parse(base)
		u.Path = "/" + name
		d, err := db.Open(u.String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			d.Close()
			if a, err := db.Open(base); err == nil {
				_, _ = a.DB.Exec("DROP DATABASE " + name + " WITH (FORCE)")
				a.Close()
			}
		})
		s, c := newStore(t, d)
		fn(t, s, c)
	})
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) set(t time.Time) { c.mu.Lock(); c.t = t; c.mu.Unlock() }

func newStore(t *testing.T, d *db.DB) (*Store, *clock) {
	s, err := Open(d)
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{t: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
	s.now = c.now
	return s, c
}

// pilot is a policy that lets an org spend 100 on each meter, with three calls and computers at once.
var pilot = Policy{Enabled: true, ModelMicros: 100, SandboxSeconds: 100, MaxCalls: 3, MaxSandboxes: 3}

func set(t *testing.T, s *Store, org string, p Policy) {
	t.Helper()
	if err := s.SetPolicy(ctx, org, p, "operator"); err != nil {
		t.Fatal(err)
	}
}

func use(t *testing.T, s *Store, org string, m Meter) Use {
	t.Helper()
	p, _, err := s.Policy(ctx, org)
	if err != nil {
		t.Fatal(err)
	}
	u, err := s.Usage(ctx, org, Period(s.now()), p)
	if err != nil {
		t.Fatal(err)
	}
	return u[m]
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestAnOrgSpendsNothingUntilItsPolicyIsOn(t *testing.T) {
	stores(t, func(t *testing.T, s *Store, _ *clock) {
		if err := s.Hold(ctx, "acme", Model, "c1", 1); !errors.Is(err, ErrNotEnabled) {
			t.Fatalf("an org with no policy held: %v", err)
		}
		off := pilot
		off.Enabled = false
		set(t, s, "acme", off)
		if err := s.Hold(ctx, "acme", Model, "c1", 1); !errors.Is(err, ErrNotEnabled) {
			t.Fatalf("an org whose policy is off held: %v", err)
		}
		set(t, s, "acme", Policy{Enabled: true})
		if err := s.Hold(ctx, "acme", Model, "c1", 1); !errors.Is(err, ErrBusy) {
			t.Fatalf("a policy that allows no calls held one: %v", err)
		}
		set(t, s, "acme", Policy{Enabled: true, MaxCalls: 1})
		if err := s.Hold(ctx, "acme", Model, "c1", 1); !errors.Is(err, ErrOverCap) {
			t.Fatalf("a policy with no money held a call: %v", err)
		}
		set(t, s, "acme", pilot)
		must(t, s.Hold(ctx, "acme", Model, "c1", 1))
		// Turned off again, it holds nothing more.
		set(t, s, "acme", off)
		if err := s.Hold(ctx, "acme", Model, "c2", 1); !errors.Is(err, ErrNotEnabled) {
			t.Fatalf("an org turned off held: %v", err)
		}
		// What it had open still settles at what it cost.
		must(t, s.Settle(ctx, "acme", Model, "c1", 1, "r1"))
		if u := use(t, s, "acme", Model); u.Spent != 1 || u.Held != 0 {
			t.Fatalf("usage %+v", u)
		}
	})
}

func TestHoldsAndCostsStayWithinTheMonthsCap(t *testing.T) {
	stores(t, func(t *testing.T, s *Store, _ *clock) {
		set(t, s, "acme", pilot)
		must(t, s.Hold(ctx, "acme", Model, "a", 60))
		if err := s.Hold(ctx, "acme", Model, "b", 50); !errors.Is(err, ErrOverCap) {
			t.Fatalf("held past the cap: %v", err)
		}
		// Settled for less than it held, the rest is free again.
		must(t, s.Settle(ctx, "acme", Model, "a", 20, "ra"))
		must(t, s.Hold(ctx, "acme", Model, "b", 50))
		// A call that ran over its hold is counted at what it cost.
		must(t, s.Settle(ctx, "acme", Model, "b", 75, "rb"))
		if u := use(t, s, "acme", Model); u.Spent != 95 || u.Held != 0 {
			t.Fatalf("usage %+v", u)
		}
		if err := s.Hold(ctx, "acme", Model, "c", 6); !errors.Is(err, ErrOverCap) {
			t.Fatalf("held past the cap after an overrun: %v", err)
		}
		// The meters are apart: computer time is not money.
		must(t, s.Hold(ctx, "acme", Sandbox, "box", 100))
	})
}

func TestACallIsHeldOnceWhateverBecameOfIt(t *testing.T) {
	stores(t, func(t *testing.T, s *Store, _ *clock) {
		set(t, s, "acme", pilot)
		must(t, s.Hold(ctx, "acme", Model, "a", 10))
		for _, step := range []func() error{
			func() error { return nil },
			func() error { return s.Settle(ctx, "acme", Model, "a", 4, "ra") },
		} {
			must(t, step())
			for _, m := range []Meter{Model, Sandbox} {
				if err := s.Hold(ctx, "acme", m, "a", 10); !errors.Is(err, ErrDuplicate) {
					t.Fatalf("held %s call a again: %v", m, err)
				}
			}
		}
		must(t, s.Hold(ctx, "acme", Model, "b", 10))
		must(t, s.Cancel(ctx, "acme", "b"))
		if err := s.Hold(ctx, "acme", Model, "b", 10); !errors.Is(err, ErrDuplicate) {
			t.Fatalf("held a cancelled call again: %v", err)
		}
		if u := use(t, s, "acme", Model); u.Spent != 4 || u.Held != 0 {
			t.Fatalf("usage %+v", u)
		}
	})
}

func TestSettlingTwiceCountsOnce(t *testing.T) {
	stores(t, func(t *testing.T, s *Store, _ *clock) {
		set(t, s, "acme", pilot)
		must(t, s.Hold(ctx, "acme", Model, "a", 10))
		must(t, s.Settle(ctx, "acme", Model, "a", 7, "ra"))
		must(t, s.Settle(ctx, "acme", Model, "a", 7, "ra"))
		if err := s.Settle(ctx, "acme", Model, "a", 8, "ra"); !errors.Is(err, ErrConflict) {
			t.Fatalf("settled at another cost: %v", err)
		}
		must(t, s.Hold(ctx, "acme", Model, "b", 10))
		if err := s.Settle(ctx, "acme", Model, "b", 1<<62, "rb"); err == nil {
			t.Fatal("settled a call at an impossible cost")
		}
		must(t, s.Hold(ctx, "acme", Sandbox, "box", 10))
		if err := s.Settle(ctx, "acme", Sandbox, "box", MaxSeconds+1, "rbox"); err == nil {
			t.Fatal("settled a computer at more time than a month's most")
		}
		must(t, s.Cancel(ctx, "acme", "box"))
		must(t, s.Cancel(ctx, "acme", "b")) // and it is still open
		if err := s.Settle(ctx, "acme", Sandbox, "a", 7, "ra"); !errors.Is(err, ErrConflict) {
			t.Fatalf("settled on another meter: %v", err)
		}
		must(t, s.Charge(ctx, "acme", "a", "")) // a cut-off reported late changes nothing
		if err := s.Cancel(ctx, "acme", "a"); !errors.Is(err, ErrNotOpen) {
			t.Fatalf("cancelled a settled call: %v", err)
		}
		if u := use(t, s, "acme", Model); u.Spent != 7 || u.Held != 0 {
			t.Fatalf("usage %+v", u)
		}
	})
}

type costs map[string]int64 // by org and the provider's name for a call

func (c costs) Cost(_ context.Context, org string, m Meter, ref string) (int64, bool, error) {
	v, ok := c[org+"/"+string(m)+"/"+ref]
	return v, ok, nil
}

func TestACallOfUnknownCostIsChargedInFullUntilItsCostIsKnown(t *testing.T) {
	stores(t, func(t *testing.T, s *Store, clk *clock) {
		set(t, s, "acme", pilot)
		must(t, s.Hold(ctx, "acme", Model, "cut", 40))
		must(t, s.Charge(ctx, "acme", "cut", "r-cut"))
		if err := s.Cancel(ctx, "acme", "cut"); !errors.Is(err, ErrNotOpen) {
			t.Fatalf("gave back a call that may have been made: %v", err)
		}
		// Whoever held this one went away.
		must(t, s.Hold(ctx, "acme", Model, "lost", 30))
		clk.set(clk.now().Add(time.Hour))
		must(t, s.Hold(ctx, "acme", Model, "fresh", 10))
		n, err := s.Expire(ctx, clk.now().Add(-30*time.Minute))
		if err != nil || n != 1 {
			t.Fatalf("expired %d: %v", n, err)
		}
		if u := use(t, s, "acme", Model); u.Spent != 70 || u.Held != 10 || u.Open != 1 || u.Charged != 2 {
			t.Fatalf("usage %+v", u)
		}
		// The source has no record of either yet, and "lost" names no call: both stay charged.
		if n, err := s.Reconcile(ctx, costs{}); err != nil || n != 0 {
			t.Fatalf("reconciled %d: %v", n, err)
		}
		if u := use(t, s, "acme", Model); u.Spent != 70 {
			t.Fatalf("usage %+v", u)
		}
		if n, err := s.Reconcile(ctx, costs{"acme/model/r-cut": 12}); err != nil || n != 1 {
			t.Fatalf("reconciled %d: %v", n, err)
		}
		if u := use(t, s, "acme", Model); u.Spent != 42 || u.Charged != 1 {
			t.Fatalf("usage %+v", u)
		}
		// A late report of the same cost changes nothing; it is settled.
		must(t, s.Settle(ctx, "acme", Model, "cut", 12, "r-cut"))
		if u := use(t, s, "acme", Model); u.Spent != 42 {
			t.Fatalf("usage %+v", u)
		}
	})
}

func TestAnOrgReachesOnlyItsOwnLedger(t *testing.T) {
	stores(t, func(t *testing.T, s *Store, _ *clock) {
		set(t, s, "acme", pilot)
		set(t, s, "globex", pilot)
		must(t, s.Hold(ctx, "acme", Model, "same", 90))
		// The same call ID is another org's own.
		must(t, s.Hold(ctx, "globex", Model, "same", 5))
		for name, err := range map[string]error{
			"settle": s.Settle(ctx, "initech", Model, "same", 0, ""),
			"charge": s.Charge(ctx, "initech", "same", ""),
			"cancel": s.Cancel(ctx, "initech", "same"),
		} {
			if !errors.Is(err, ErrNoHold) {
				t.Errorf("%s by an org with no policy: %v", name, err)
			}
		}
		must(t, s.Cancel(ctx, "globex", "same"))
		must(t, s.Charge(ctx, "acme", "same", "r1"))
		// The source finds a call only as the org that made it.
		if n, err := s.Reconcile(ctx, costs{"globex/model/r1": 1}); err != nil || n != 0 {
			t.Fatalf("reconciled acme's call from globex's records: %d, %v", n, err)
		}
		if a, g := use(t, s, "acme", Model), use(t, s, "globex", Model); a.Spent != 90 || g.Spent != 0 || g.Held != 0 {
			t.Fatalf("acme %+v, globex %+v", a, g)
		}
		// One org at its cap leaves the other's free.
		must(t, s.Hold(ctx, "globex", Model, "g2", 100))
	})
}

func TestAHoldIsSettledInTheMonthItWasHeld(t *testing.T) {
	stores(t, func(t *testing.T, s *Store, clk *clock) {
		set(t, s, "acme", pilot)
		clk.set(time.Date(2026, 11, 30, 23, 59, 0, 0, time.UTC))
		must(t, s.Hold(ctx, "acme", Model, "late", 100))
		clk.set(time.Date(2026, 12, 1, 0, 1, 0, 0, time.UTC))
		// December has its own cap, though November's call is still open.
		must(t, s.Hold(ctx, "acme", Model, "dec", 100))
		must(t, s.Settle(ctx, "acme", Model, "late", 30, "r"))
		nov, err := s.Usage(ctx, "acme", "2026-11", pilot)
		must(t, err)
		if u := nov[Model]; u.Spent != 30 || u.Held != 0 {
			t.Fatalf("november %+v", u)
		}
		if u := use(t, s, "acme", Model); u.Spent != 0 || u.Held != 100 {
			t.Fatalf("december %+v", u)
		}
	})
}

func TestHoldsMadeAtOnceKeepToTheLimits(t *testing.T) {
	stores(t, func(t *testing.T, s *Store, _ *clock) {
		set(t, s, "acme", Policy{Enabled: true, ModelMicros: 10, MaxCalls: 1000, SandboxSeconds: 1000, MaxSandboxes: 3})
		race := func(m Meter, n int, prefix string) (held int) {
			var mu sync.Mutex
			var wg sync.WaitGroup
			for i := range n {
				wg.Add(1)
				go func() {
					defer wg.Done()
					err := s.Hold(ctx, "acme", m, fmt.Sprintf("%s%d", prefix, i), 1)
					mu.Lock()
					defer mu.Unlock()
					switch {
					case err == nil:
						held++
					case !errors.Is(err, ErrOverCap) && !errors.Is(err, ErrBusy):
						t.Errorf("hold %d: %v", i, err)
					}
				}()
			}
			wg.Wait()
			return held
		}
		if n := race(Model, 40, "m"); n != 10 {
			t.Fatalf("%d one-unit holds against a cap of 10", n)
		}
		if n := race(Sandbox, 40, "s"); n != 3 {
			t.Fatalf("%d computers open at once against a limit of 3", n)
		}
		// The same call asked for at once from many places, with room for all of them, is held once.
		set(t, s, "globex", Policy{Enabled: true, ModelMicros: 1000, MaxCalls: 1000})
		var wg sync.WaitGroup
		var mu sync.Mutex
		ok, dup := 0, 0
		for range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := s.Hold(ctx, "globex", Model, "dup", 1)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					ok++
				case errors.Is(err, ErrDuplicate):
					dup++
				default:
					t.Errorf("hold: %v", err)
				}
			}()
		}
		wg.Wait()
		if ok != 1 || dup != 19 {
			t.Fatalf("call dup was held %d times and refused as a duplicate %d times", ok, dup)
		}
	})
}

func TestALedgerItCannotReadRefusesEveryHold(t *testing.T) {
	stores(t, func(t *testing.T, s *Store, _ *clock) {
		set(t, s, "acme", pilot)
		s.db.Close()
		if err := s.Hold(ctx, "acme", Model, "a", 1); err == nil {
			t.Fatal("held with the database gone")
		}
	})
}

func TestAPolicyMayNotGoPastItsBounds(t *testing.T) {
	stores(t, func(t *testing.T, s *Store, _ *clock) {
		for _, p := range []Policy{{ModelMicros: -1}, {MaxCalls: -1}, {ModelMicros: MaxMicros + 1}, {SandboxSeconds: MaxSeconds + 1}, {MaxSandboxes: MaxOpen + 1}} {
			if err := s.SetPolicy(ctx, "acme", p, "operator"); !errors.Is(err, ErrBadPolicy) {
				t.Errorf("set %+v", p)
			}
		}
		if _, found, err := s.Policy(ctx, "acme"); found || err != nil {
			t.Fatalf("a refused policy was kept: %v", err)
		}
	})
}

func TestAComputersTimeIsHeldUpToWhatIsLeft(t *testing.T) {
	stores(t, func(t *testing.T, s *Store, _ *clock) {
		set(t, s, "acme", pilot)
		if got, err := s.HoldUpTo(ctx, "acme", Sandbox, "m1", 60); err != nil || got != 60 {
			t.Fatalf("held %d: %v", got, err)
		}
		// 40 of the month's 100 are left: the next message holds those.
		if got, err := s.HoldUpTo(ctx, "acme", Sandbox, "m2", 60); err != nil || got != 40 {
			t.Fatalf("held %d: %v", got, err)
		}
		if _, err := s.HoldUpTo(ctx, "acme", Sandbox, "m3", 60); !errors.Is(err, ErrOverCap) {
			t.Fatalf("held with nothing left: %v", err)
		}
		// One that ran over is counted at what it ran.
		must(t, s.Settle(ctx, "acme", Sandbox, "m2", 55, ""))
		if u := use(t, s, "acme", Sandbox); u.Spent != 55 || u.Held != 60 {
			t.Fatalf("usage: %+v", u)
		}
	})
}

func TestSettledTimeIsListedUntilItIsSent(t *testing.T) {
	stores(t, func(t *testing.T, s *Store, c *clock) {
		set(t, s, "acme", Policy{Enabled: true, ModelMicros: 100, SandboxSeconds: 100, MaxCalls: 3, MaxSandboxes: 4})
		for _, id := range []string{"m1", "m2", "m3", "m4"} {
			must(t, s.Hold(ctx, "acme", Sandbox, id, 10))
			c.set(c.now().Add(time.Second))
		}
		must(t, s.Hold(ctx, "acme", Model, "c1", 10))
		must(t, s.Settle(ctx, "acme", Model, "c1", 5, ""))
		must(t, s.Settle(ctx, "acme", Sandbox, "m1", 7, ""))
		must(t, s.Settle(ctx, "acme", Sandbox, "m2", 0, "")) // never opened its computer
		must(t, s.Charge(ctx, "acme", "m3", ""))             // its cost is not known
		must(t, s.Settle(ctx, "acme", Sandbox, "m4", 3, ""))
		must(t, s.SetPolicy(ctx, "globex", pilot, "operator"))
		must(t, s.Hold(ctx, "globex", Sandbox, "g1", 10))
		must(t, s.Settle(ctx, "globex", Sandbox, "g1", 9, ""))
		if got, _ := s.Unsent(ctx, Sandbox, "", 10); len(got) != 3 {
			t.Fatalf("every org's: %+v", got)
		}
		got, err := s.Unsent(ctx, Sandbox, "acme", 10)
		must(t, err)
		if len(got) != 2 || got[0].ID != "m1" || got[0].Cost != 7 || got[1].ID != "m4" || !got[0].At.Equal(time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)) {
			t.Fatalf("unsent: %+v", got)
		}
		must(t, s.Sent(ctx, "acme", "m1"))
		must(t, s.Sent(ctx, "acme", "m1"))
		if got, _ := s.Unsent(ctx, Sandbox, "acme", 10); len(got) != 1 || got[0].ID != "m4" {
			t.Fatalf("after one is sent: %+v", got)
		}
	})
}

func TestAnOrgDeletedTakesItsLedgerWithIt(t *testing.T) {
	stores(t, func(t *testing.T, s *Store, _ *clock) {
		set(t, s, "acme", pilot)
		set(t, s, "globex", pilot)
		must(t, s.Hold(ctx, "acme", Sandbox, "m1", 10))
		must(t, s.Settle(ctx, "acme", Sandbox, "m1", 7, ""))
		must(t, s.Hold(ctx, "acme", Sandbox, "m2", 10))
		must(t, s.Settle(ctx, "acme", Sandbox, "m2", 4, ""))
		must(t, s.Sent(ctx, "acme", "m2"))
		must(t, s.Hold(ctx, "acme", Sandbox, "m3", 10)) // still open
		must(t, s.Hold(ctx, "globex", Sandbox, "g1", 10))
		var unsent []Spent
		must(t, s.db.InTx(ctx, func(tx *db.Tx) error {
			var err error
			unsent, err = ForgetOrg(tx, "acme", Sandbox)
			return err
		}))
		if len(unsent) != 1 || unsent[0].ID != "m1" || unsent[0].Cost != 7 {
			t.Fatalf("unsent: %+v", unsent)
		}
		if _, found, _ := s.Policy(ctx, "acme"); found {
			t.Fatal("its policy stayed")
		}
		if u := use(t, s, "acme", Sandbox); u.Spent != 0 || u.Held != 0 || u.Open != 0 {
			t.Fatalf("its usage stayed: %+v", u)
		}
		if u := use(t, s, "globex", Sandbox); u.Held != 10 {
			t.Fatalf("another org's went: %+v", u)
		}
	})
}

// A change to part of a policy keeps the rest as it is when it is made, even one made a moment before.
func TestAPolicyUpdateKeepsWhatItDoesNotChange(t *testing.T) {
	stores(t, func(t *testing.T, s *Store, _ *clock) {
		sandbox := func(p *Policy) { p.Enabled, p.SandboxSeconds, p.MaxSandboxes = true, 50, 2 }
		if err := s.UpdatePolicy(ctx, "fresh", sandbox, "billing"); err != nil {
			t.Fatal(err)
		}
		if p, _, _ := s.Policy(ctx, "fresh"); p != (Policy{Enabled: true, SandboxSeconds: 50, MaxSandboxes: 2}) {
			t.Errorf("an org with no policy got %+v", p)
		}
		set(t, s, "acme", pilot)
		set(t, s, "acme", Policy{Enabled: true, ModelMicros: 7, MaxCalls: 1, SandboxSeconds: 100, MaxSandboxes: 3})
		if err := s.UpdatePolicy(ctx, "acme", sandbox, "billing"); err != nil {
			t.Fatal(err)
		}
		if p, _, _ := s.Policy(ctx, "acme"); p != (Policy{Enabled: true, ModelMicros: 7, MaxCalls: 1, SandboxSeconds: 50, MaxSandboxes: 2}) {
			t.Errorf("the operator's model limits were not kept: %+v", p)
		}
		if err := s.UpdatePolicy(ctx, "acme", func(p *Policy) { p.SandboxSeconds = -1 }, "billing"); err == nil {
			t.Error("a change past a policy's bounds was taken")
		}
	})
}
