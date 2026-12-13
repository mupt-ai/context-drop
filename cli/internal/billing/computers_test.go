package billing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/managed"
)

var ctx = context.Background()

var made = time.Date(2026, 3, 1, 9, 30, 0, 123456789, time.UTC)

// fakeBilling is the billing service as Context Drop's server reaches it.
type fakeBilling struct {
	mu       sync.Mutex
	paid     map[string]int64 // seconds this period, by org key; missing is not paid
	usage    []map[string]any
	deleted  []string
	down     bool
	conflict bool
	asked    []string
}

func (f *fakeBilling) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer shared" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if f.down {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/entitlements/"):
		key := strings.TrimPrefix(r.URL.Path, "/v1/entitlements/") + "@" + r.URL.Query().Get("created")
		f.asked = append(f.asked, key)
		seconds, ok := f.paid[key]
		_ = json.NewEncoder(w).Encode(map[string]any{"active": ok, "sandbox_seconds": seconds})
	case r.URL.Path == "/v1/usage":
		if f.conflict {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"message":"sent before with other figures"}}`))
			return
		}
		f.usage = append(f.usage, in)
		_, _ = w.Write([]byte(`{}`))
	case r.URL.Path == "/v1/orgs/deleted":
		f.deleted = append(f.deleted, in["org"].(string)+"@"+in["created"].(string))
		_, _ = w.Write([]byte(`{}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

type rig struct {
	c      *Computers
	ledger *managed.Store
	bill   *fakeBilling
	orgs   map[string]time.Time
	logs   *bytes.Buffer
}

func newRig(t *testing.T) *rig {
	d, err := db.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	ledger, err := managed.Open(d)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeBilling{paid: map[string]int64{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	r := &rig{ledger: ledger, bill: f, orgs: map[string]time.Time{"acme": made}, logs: &bytes.Buffer{}}
	r.c = &Computers{
		Billing: &Client{URL: srv.URL, Token: "shared"},
		Ledger:  ledger,
		Created: func(org string) (time.Time, bool, error) { at, ok := r.orgs[org]; return at, ok, nil },
		Log:     slog.New(slog.NewTextHandler(r.logs, nil)),
	}
	return r
}

func (r *rig) pay(org string, seconds int64) {
	r.bill.mu.Lock()
	r.bill.paid[org+"@"+stamp(r.orgs[org])] = seconds
	r.bill.mu.Unlock()
}

func TestAMessageHoldsComputerTimeOnlyAsPaidFor(t *testing.T) {
	r := newRig(t)
	if err := r.c.Hold(ctx, "nobody", "m1"); !errors.Is(err, ErrNoOrg) {
		t.Fatalf("an org the server does not have: %v", err)
	}
	if err := r.c.Hold(ctx, "acme", "m1"); !errors.Is(err, ErrNotPaid) {
		t.Fatalf("an org that has not paid: %v", err)
	}
	if got := r.bill.asked; len(got) != 1 || got[0] != "acme@2026-03-01T09:30:00.123456789Z" {
		t.Fatalf("billing was asked about %v", got)
	}
	r.bill.down = true
	if err := r.c.Hold(ctx, "acme", "m1"); err == nil || !strings.Contains(err.Error(), "billing could not be reached") {
		t.Fatalf("billing down: %v", err)
	}
	r.bill.down = false
	r.pay("acme", 3000)
	if err := r.c.Hold(ctx, "acme", "m1"); err != nil {
		t.Fatal(err)
	}
	// 600 of the 3000 seconds are left: the next message holds them, and the one after is refused.
	if err := r.c.Hold(ctx, "acme", "m2"); err != nil {
		t.Fatal(err)
	}
	if err := r.c.Hold(ctx, "acme", "m3"); !errors.Is(err, ErrUsedUp) {
		t.Fatalf("with nothing left: %v", err)
	}
	u, err := r.ledger.Usage(ctx, "acme", managed.Period(time.Now()), managed.Policy{SandboxSeconds: 3000})
	if err != nil || u[managed.Sandbox].Held != 3000 {
		t.Fatalf("held: %+v %v", u, err)
	}
	// An owner raising the limit lets the next message through.
	r.pay("acme", 10000)
	if err := r.c.Hold(ctx, "acme", "m3"); err != nil {
		t.Fatal(err)
	}
	// A subscription that ended refuses the next one, whatever is left.
	r.bill.mu.Lock()
	delete(r.bill.paid, "acme@"+stamp(made))
	r.bill.mu.Unlock()
	if err := r.c.Hold(ctx, "acme", "m4"); !errors.Is(err, ErrNotPaid) {
		t.Fatalf("after the subscription ended: %v", err)
	}
}

func TestSettledComputerTimeIsSentToBillingOnce(t *testing.T) {
	r := newRig(t)
	r.pay("acme", 100000)
	for _, id := range []string{"m1", "m2", "m3"} {
		if err := r.c.Hold(ctx, "acme", id); err != nil {
			t.Fatal(err)
		}
	}
	must(t, r.c.Settle(ctx, "acme", "m1", 42))
	must(t, r.c.Settle(ctx, "acme", "m2", 0))
	must(t, r.c.Charge(ctx, "acme", "m3"))
	// Billing down keeps it to send again.
	r.bill.down = true
	if err := r.c.Send(ctx, ""); err == nil {
		t.Fatal("sent with billing down")
	}
	r.bill.down = false
	must(t, r.c.Send(ctx, ""))
	must(t, r.c.Send(ctx, ""))
	if len(r.bill.usage) != 1 {
		t.Fatalf("sent %v", r.bill.usage)
	}
	u := r.bill.usage[0]
	if u["org"] != "acme" || u["created"] != stamp(made) || u["id"] != "m1" || u["seconds"] != float64(42) {
		t.Fatalf("sent %v", u)
	}
	if at, err := time.Parse(time.RFC3339Nano, u["at"].(string)); err != nil || time.Since(at) > time.Minute {
		t.Fatalf("at %v: %v", u["at"], err)
	}
	// Billing refusing it for good sets it aside, loudly.
	must(t, r.c.Hold(ctx, "acme", "m4"))
	must(t, r.c.Settle(ctx, "acme", "m4", 5))
	r.bill.conflict = true
	must(t, r.c.Send(ctx, ""))
	if left, _ := r.ledger.Unsent(ctx, managed.Sandbox, "", 10); len(left) != 0 || !strings.Contains(r.logs.String(), "billing refused computer time") {
		t.Fatalf("left %v; logs %s", left, r.logs)
	}
}

func TestADeletedOrgsTimeIsSentBeforeBillingIsToldItIsGone(t *testing.T) {
	r := newRig(t)
	r.orgs["globex"] = made.Add(time.Hour)
	r.pay("acme", 100000)
	r.pay("globex", 100000)
	must(t, r.c.Hold(ctx, "acme", "a1"))
	must(t, r.c.Settle(ctx, "acme", "a1", 30))
	must(t, r.c.Hold(ctx, "globex", "g1"))
	must(t, r.c.Settle(ctx, "globex", "g1", 20))
	// The org is gone from the server by the time billing is told.
	delete(r.orgs, "acme")
	must(t, r.c.OrgDeleted(ctx, "acme", made))
	if len(r.bill.usage) != 1 || r.bill.usage[0]["id"] != "a1" || r.bill.usage[0]["created"] != stamp(made) {
		t.Fatalf("sent %v", r.bill.usage)
	}
	if len(r.bill.deleted) != 1 || r.bill.deleted[0] != "acme@"+stamp(made) {
		t.Fatalf("deleted %v", r.bill.deleted)
	}
	// Time of an org gone before it was sent can't be billed, and is set aside, loudly.
	delete(r.orgs, "globex")
	must(t, r.c.Send(ctx, ""))
	if len(r.bill.usage) != 1 || !strings.Contains(r.logs.String(), "an org that is gone") {
		t.Fatalf("sent %v; logs %s", r.bill.usage, r.logs)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
