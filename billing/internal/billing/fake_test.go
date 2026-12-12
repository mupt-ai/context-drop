package billing

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/billing/internal/billing/stripetest"
	"contextdrop.dev/billing/internal/db"
)

const (
	testKey    = stripetest.Key
	testSecret = stripetest.WebhookSecret
)

var (
	sign     = stripetest.Sign
	ev       = stripetest.Event
	subEvent = stripetest.SubscriptionEvent
)

// clock is a test's time, which it moves.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(time.Microsecond) // every reading is later than the last, as a real clock's would be
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// rig is billing against a fake Stripe, with a log a test reads.
type rig struct {
	t      *testing.T
	s      *Service
	stripe *stripetest.Fake
	clock  *clock
	db     *db.DB
	logs   *lockedWriter
	hook   *httptest.Server
	orgs   *orgList
}

// orgList is the orgs Context Drop has, as a test says.
type orgList struct {
	mu   sync.Mutex
	gone map[string]bool
}

func (o *orgList) exists(_ context.Context, org string) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return !o.gone[org], nil
}

func (o *orgList) remove(org string, gone bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.gone[org] = gone
}

func newRig(t *testing.T) *rig {
	t.Helper()
	d := testDB(t)
	f := stripetest.New(t)
	c := &clock{t: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
	f.Now = c.now
	logs := &lockedWriter{}
	orgs := &orgList{gone: map[string]bool{}}
	s, err := New(d, Config{SecretKey: testKey, WebhookSecret: testSecret, Prices: map[string]string{"team": "price_team", "pro": "price_pro"},
		API: f.URL, Now: c.now, Log: slog.New(slog.NewTextHandler(logs, nil)), OrgExists: orgs.exists})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+WebhookPath, s.Webhook)
	hook := httptest.NewServer(mux)
	t.Cleanup(hook.Close)
	return &rig{t: t, s: s, stripe: f, clock: c, db: d, logs: logs, hook: hook, orgs: orgs}
}

// testDB is a database for a test: SQLite, or a fresh Postgres database on the server
// BILLING_TEST_POSTGRES names, its CI job names.
func testDB(t *testing.T) *db.DB {
	t.Helper()
	addr := filepath.Join(t.TempDir(), "billing.db")
	if base := os.Getenv("BILLING_TEST_POSTGRES"); base != "" {
		admin, err := db.Open(base)
		if err != nil {
			t.Fatal(err)
		}
		defer admin.Close()
		name := fmt.Sprintf("cdbilling_%d", time.Now().UnixNano())
		if _, err := admin.DB.Exec("CREATE DATABASE " + name); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if a, err := db.Open(base); err == nil {
				_, _ = a.DB.Exec("DROP DATABASE " + name + " WITH (FORCE)")
				a.Close()
			}
		})
		u, err := url.Parse(base)
		if err != nil {
			t.Fatal(err)
		}
		u.Path = "/" + name
		addr = u.String()
	}
	d, err := db.Open(addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

type lockedWriter struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedWriter) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// deliver posts body to the webhook as Stripe would, signed now, and returns the status.
func (r *rig) deliver(body []byte) int {
	r.t.Helper()
	return r.deliverSigned(body, sign(testSecret, r.clock.now(), body))
}

func (r *rig) deliverSigned(body []byte, sig string) int {
	r.t.Helper()
	req, _ := http.NewRequest("POST", r.hook.URL+WebhookPath, bytes.NewReader(body))
	if sig != "" {
		req.Header.Set("Stripe-Signature", sig)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func (r *rig) entitled(org string) Entitlement {
	r.t.Helper()
	e, err := r.s.Entitlement(context.Background(), org)
	if err != nil {
		r.t.Fatal(err)
	}
	return e
}

// customerFor makes org's customer as an owner starting checkout would, and returns its ID.
func (r *rig) customerFor(org string) string {
	r.t.Helper()
	if _, err := r.s.Checkout(context.Background(), org, "team", "https://console.test/#billing"); err != nil {
		r.t.Fatal(err)
	}
	id, err := r.s.customer(context.Background(), org)
	if err != nil {
		r.t.Fatal(err)
	}
	return id
}

// paid has org's owner check out, pay for subscription id on price, and Stripe say so with a completed
// checkout.
func (r *rig) paid(org, id, price string) {
	r.t.Helper()
	plan := r.s.plans[price]
	if plan == "" {
		plan = "team"
	}
	if _, err := r.s.Checkout(context.Background(), org, plan, "https://console.test/#billing"); err != nil {
		r.t.Fatal(err)
	}
	a, _, _ := r.s.attemptOf(context.Background(), org)
	cs := r.stripe.Pay(a.session, id, r.clock.now().Add(30*24*time.Hour))
	if price != r.s.prices[plan] {
		r.stripe.Edit(id, func(m map[string]any) {
			m["items"].(map[string]any)["data"].([]any)[0].(map[string]any)["price"].(map[string]any)["id"] = price
		})
	}
	if code := r.deliver(ev("evt_paid_"+id, "checkout.session.completed", cs)); code != http.StatusOK {
		r.t.Fatalf("checkout.session.completed: %d", code)
	}
}
