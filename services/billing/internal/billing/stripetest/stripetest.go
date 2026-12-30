// Package stripetest is a fake of the few Stripe calls billing makes, and signs webhook events as
// Stripe does, so tests pay for nothing and reach no Stripe.
package stripetest

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Key and WebhookSecret are the fake's secrets, which look like Stripe's test ones.
const (
	Key           = "sk_test_" + "fake-key-never-sent" // split, and not shaped like a real key, so no secret scanner takes it for one
	WebhookSecret = "whsec_fakeSigningSecretNeverLogged"
)

// Fake is Stripe, as far as billing calls it: customers, checkout and portal sessions, and reading
// subscriptions, which a test sets.
type Fake struct {
	URL string
	// Now is Stripe's clock, by which a new session's expires_at must be 30 minutes to 24 hours off, as
	// Stripe requires; nil checks nothing.
	Now func() time.Time

	mu        sync.Mutex
	subs      map[string]map[string]any
	sessions  map[string]map[string]any
	order     []string // session IDs, oldest first
	keys      map[string]*keyed
	customers int
	calls     []Call
	fail      int
	lose      int
	hold      chan chan struct{}
	page      int  // sessions to a list page; 0 is 100
	endless   bool // every list page says there are more
	meter     []MeterEvent
	meterIDs  map[string]bool
	// counted is how many of the meter events the meter has counted, as its summaries and invoices show
	// them; lag keeps it from counting new ones until Count.
	counted int
	lag     bool
	// bundled is the flat monthly price each price's subscriptions also pay, when Set makes them.
	bundled map[string]string
}

// MeterEvent is usage Stripe's meter took.
type MeterEvent struct {
	Name, Identifier, Customer string
	Value, Timestamp           int64
}

// keyed is what Stripe keeps for an idempotency key: the request it was first used for and its answer.
type keyed struct {
	path, form string
	done       bool
	status     int
	body       []byte
}

// Call is one call the fake took.
type Call struct {
	Method, Path string
	Form         map[string]string
	Header       http.Header
}

// New starts a fake Stripe for the length of the test.
func New(t testing.TB) *Fake {
	f := &Fake{subs: map[string]map[string]any{}, sessions: map[string]map[string]any{}, keys: map[string]*keyed{}, meterIDs: map[string]bool{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	f.URL = srv.URL
	return f
}

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	c := Call{Method: r.Method, Path: r.URL.Path, Form: map[string]string{}, Header: r.Header.Clone()}
	params := r.PostForm
	if r.Method == "DELETE" {
		params = r.URL.Query()
	}
	for k := range params {
		c.Form[k] = params.Get(k)
	}
	f.mu.Lock()
	f.calls = append(f.calls, c)
	failing := f.fail > 0
	if failing {
		f.fail--
	}
	losing := f.lose > 0
	if losing {
		f.lose--
	}
	hold := f.hold
	f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+Key {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if failing {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"error":{"type":"api_error"}}`)
		return
	}
	var status int
	var body []byte
	if r.Method == "POST" {
		status, body = f.idempotent(r, c)
	} else {
		status, body = f.answer(r, c, hold)
	}
	if losing {
		// Stripe did it, and what came back was a gateway's error, not its answer. (A dropped
		// connection is retried by Go's client, since the request has an idempotency key.)
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	w.WriteHeader(status)
	w.Write(body)
}

// idempotent answers a POST as Stripe does with an idempotency key: the same request with the same key
// is answered as the first was, a different one is refused, and one while the first is running conflicts.
func (f *Fake) idempotent(r *http.Request, c Call) (int, []byte) {
	key := r.Header.Get("Idempotency-Key")
	fp := r.PostForm.Encode()
	f.mu.Lock()
	k, seen := f.keys[key]
	switch {
	case key == "":
	case seen && !k.done:
		f.mu.Unlock()
		return http.StatusConflict, []byte(`{"error":{"type":"idempotency_error","code":"idempotency_key_in_use"}}`)
	case seen && (k.path != r.URL.Path || k.form != fp):
		f.mu.Unlock()
		return http.StatusBadRequest, []byte(`{"error":{"type":"idempotency_error"}}`)
	case seen:
		f.mu.Unlock()
		return k.status, k.body
	default:
		k = &keyed{path: r.URL.Path, form: fp}
		f.keys[key] = k
	}
	f.mu.Unlock()
	status, body := f.answer(r, c, nil)
	f.mu.Lock()
	if key != "" {
		k.done, k.status, k.body = true, status, body
	}
	f.mu.Unlock()
	return status, body
}

func jsonOf(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

var notFound = []byte(`{"error":{"type":"invalid_request_error","code":"resource_missing"}}`)

func (f *Fake) answer(r *http.Request, c Call, hold chan chan struct{}) (int, []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := r.URL.Path
	switch {
	case r.Method == "POST" && path == "/v1/customers":
		f.customers++
		return 200, jsonOf(map[string]any{"id": "cus_" + strconv.Itoa(f.customers), "object": "customer"})
	case r.Method == "POST" && path == "/v1/checkout/sessions":
		if f.Now != nil {
			at, err := strconv.ParseInt(c.Form["expires_at"], 10, 64)
			if left := time.Unix(at, 0).Sub(f.Now()); err != nil || left < 30*time.Minute || left > 24*time.Hour {
				return 400, []byte(`{"error":{"type":"invalid_request_error","param":"expires_at"}}`)
			}
		}
		// The first price is metered, which a checkout gives no quantity; a second is a flat fee, bought once.
		if _, ok := c.Form["line_items[0][quantity]"]; ok {
			return 400, []byte(`{"error":{"type":"invalid_request_error","param":"line_items[0][quantity]"}}`)
		}
		if _, ok := c.Form["line_items[1][price]"]; ok && c.Form["line_items[1][quantity]"] != "1" {
			return 400, []byte(`{"error":{"type":"invalid_request_error","param":"line_items[1][quantity]"}}`)
		}
		id := "cs_test_" + strconv.Itoa(len(f.sessions)+1)
		meta := map[string]string{}
		for k, v := range c.Form {
			if strings.HasPrefix(k, "metadata[") {
				meta[strings.TrimSuffix(strings.TrimPrefix(k, "metadata["), "]")] = v
			}
		}
		f.sessions[id] = map[string]any{"id": id, "object": "checkout.session", "status": "open", "mode": c.Form["mode"],
			"url": "https://checkout.stripe.test/c/pay/" + id, "customer": c.Form["customer"], "subscription": nil,
			"client_reference_id": c.Form["client_reference_id"], "metadata": meta, "price": c.Form["line_items[0][price]"],
			"fee": c.Form["line_items[1][price]"]}
		f.order = append(f.order, id)
		return 200, jsonOf(f.sessions[id])
	case r.Method == "POST" && strings.HasPrefix(path, "/v1/checkout/sessions/") && strings.HasSuffix(path, "/expire"):
		cs, ok := f.sessions[strings.TrimSuffix(strings.TrimPrefix(path, "/v1/checkout/sessions/"), "/expire")]
		if !ok {
			return 404, notFound
		}
		if cs["status"] != "open" {
			return 400, []byte(`{"error":{"type":"invalid_request_error","code":"checkout_session_not_open"}}`)
		}
		cs["status"] = "expired"
		return 200, jsonOf(cs)
	case r.Method == "GET" && path == "/v1/checkout/sessions":
		// Newest first, as Stripe lists them, from after starting_after.
		q := r.URL.Query()
		size := f.page
		if size == 0 {
			size = 100
		}
		var data []any
		started := q.Get("starting_after") == ""
		more := false
		for i := len(f.order) - 1; i >= 0; i-- {
			cs := f.sessions[f.order[i]]
			if !started {
				started = cs["id"] == q.Get("starting_after")
				continue
			}
			if cs["customer"] != q.Get("customer") || (q.Get("status") != "" && cs["status"] != q.Get("status")) {
				continue
			}
			if len(data) == size {
				more = true
				break
			}
			data = append(data, cs)
		}
		return 200, jsonOf(map[string]any{"object": "list", "data": data, "has_more": more || f.endless})
	case r.Method == "GET" && strings.HasPrefix(path, "/v1/checkout/sessions/"):
		cs, ok := f.sessions[strings.TrimPrefix(path, "/v1/checkout/sessions/")]
		if !ok {
			return 404, notFound
		}
		return 200, jsonOf(cs)
	case r.Method == "POST" && path == "/v1/billing/meter_events":
		value, err1 := strconv.ParseInt(c.Form["payload[value]"], 10, 64)
		ts, err2 := strconv.ParseInt(c.Form["timestamp"], 10, 64)
		if c.Form["event_name"] == "" || c.Form["payload[stripe_customer_id]"] == "" || err1 != nil || err2 != nil {
			return 400, []byte(`{"error":{"type":"invalid_request_error"}}`)
		}
		if f.Now != nil && (time.Unix(ts, 0).Before(f.Now().Add(-35*24*time.Hour)) || time.Unix(ts, 0).After(f.Now().Add(5*time.Minute))) {
			return 400, []byte(`{"error":{"type":"invalid_request_error","param":"timestamp"}}`)
		}
		// The meter counts an identifier once, and refuses it again as Stripe does.
		id := c.Form["identifier"]
		if f.meterIDs[id] {
			return 400, jsonOf(map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": "An event already exists with identifier " + id + "."}})
		}
		f.meterIDs[id] = true
		f.meter = append(f.meter, MeterEvent{Name: c.Form["event_name"], Identifier: id, Customer: c.Form["payload[stripe_customer_id]"], Value: value, Timestamp: ts})
		if !f.lag {
			f.counted = len(f.meter)
		}
		return 200, jsonOf(map[string]any{"object": "billing.meter_event", "identifier": c.Form["identifier"]})
	case r.Method == "DELETE" && strings.HasPrefix(path, "/v1/subscriptions/"):
		sub, ok := f.subs[strings.TrimPrefix(path, "/v1/subscriptions/")]
		if !ok {
			return 404, notFound
		}
		sub["status"] = "canceled"
		sub["invoiced_now"] = c.Form["invoice_now"] == "true"
		// The last invoice has what the meter has counted.
		sub["invoiced_seconds"] = f.countedFor(sub["customer"].(string), 0, 1<<62)
		return 200, jsonOf(sub)
	case r.Method == "GET" && strings.HasPrefix(path, "/v1/billing/meters/") && strings.HasSuffix(path, "/event_summaries"):
		if strings.TrimSuffix(strings.TrimPrefix(path, "/v1/billing/meters/"), "/event_summaries") != "mtr_test_sandbox" {
			return 404, notFound
		}
		q := r.URL.Query()
		start, err1 := strconv.ParseInt(q.Get("start_time"), 10, 64)
		end, err2 := strconv.ParseInt(q.Get("end_time"), 10, 64)
		if q.Get("customer") == "" || err1 != nil || err2 != nil || start >= end {
			return 400, []byte(`{"error":{"type":"invalid_request_error"}}`)
		}
		sum := map[string]any{"object": "billing.meter_event_summary", "aggregated_value": f.countedFor(q.Get("customer"), start, end), "start_time": start, "end_time": end}
		return 200, jsonOf(map[string]any{"object": "list", "data": []any{sum}, "has_more": false})
	case r.Method == "POST" && path == "/v1/billing_portal/sessions":
		return 200, jsonOf(map[string]any{"id": "bps_1", "url": "https://billing.stripe.test/p/session/bps_1"})
	case r.Method == "GET" && strings.HasPrefix(path, "/v1/subscriptions/"):
		sub, ok := f.subs[strings.TrimPrefix(path, "/v1/subscriptions/")]
		var body []byte
		if ok {
			body = jsonOf(sub)
		}
		if hold != nil {
			f.mu.Unlock()
			let := make(chan struct{})
			hold <- let
			<-let
			f.mu.Lock()
		}
		if !ok {
			return 404, notFound
		}
		return 200, body
	}
	return 404, notFound
}

// Sessions are the checkout sessions the fake has made, oldest first.
func (f *Fake) Sessions() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, id := range f.order {
		cs := map[string]any{}
		for k, v := range f.sessions[id] {
			cs[k] = v
		}
		out = append(out, cs)
	}
	return out
}

// Payable are the sessions that could still be paid.
func (f *Fake) Payable() []string {
	var out []string
	for _, cs := range f.Sessions() {
		if cs["status"] == "open" {
			out = append(out, cs["id"].(string))
		}
	}
	return out
}

// Pay completes session id, as its payer would, making subscription sub; it returns the session, for
// the event that says so.
func (f *Fake) Pay(id, sub string, end time.Time) map[string]any {
	return f.pay(id, sub, "active", end)
}

// PayPending completes session id with a payment that has not cleared, as a bank debit does: the
// subscription it makes is incomplete until the money arrives.
func (f *Fake) PayPending(id, sub string, end time.Time) map[string]any {
	return f.pay(id, sub, "incomplete", end)
}

func (f *Fake) pay(id, sub, status string, end time.Time) map[string]any {
	f.mu.Lock()
	cs := f.sessions[id]
	cs["status"], cs["subscription"] = "complete", sub
	customer, price, fee := cs["customer"].(string), cs["price"].(string), cs["fee"].(string)
	meta := map[string]string{"context_drop_org": cs["client_reference_id"].(string)}
	f.mu.Unlock()
	f.SetPaying(sub, customer, status, price, fee, end, meta)
	return f.Sessions()[indexOf(f.order, id)]
}

// Expired adds n expired sessions of customer, made after every one before, as old checkouts are.
func (f *Fake) Expired(customer string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for range n {
		id := "cs_test_" + strconv.Itoa(len(f.sessions)+1)
		f.sessions[id] = map[string]any{"id": id, "object": "checkout.session", "status": "expired", "customer": customer, "metadata": map[string]string{}}
		f.order = append(f.order, id)
	}
}

// Forget makes Stripe answer that it has no subscription sub.
func (f *Fake) Forget(sub string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.subs, sub)
}

// Pages makes a list of sessions come n to a page; endless makes every page say more follow.
func (f *Fake) Pages(n int, endless bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.page, f.endless = n, endless
}

// ExpireSession expires session id, as Stripe does once its time is up.
func (f *Fake) ExpireSession(id string) map[string]any {
	f.mu.Lock()
	f.sessions[id]["status"] = "expired"
	f.mu.Unlock()
	return f.Sessions()[indexOf(f.order, id)]
}

func indexOf(list []string, s string) int {
	for i, x := range list {
		if x == s {
			return i
		}
	}
	return -1
}

// Lose makes Stripe do the next n requests and lose their answers.
func (f *Fake) Lose(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lose = n
}

// Bundle makes the subscriptions Set puts on price also pay fee, a flat monthly price, as a checkout of
// both would.
func (f *Fake) Bundle(price, fee string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.bundled == nil {
		f.bundled = map[string]string{}
	}
	f.bundled[price] = fee
}

// Set makes subscription id be customer's, in status, on one of price, and the fee Bundle gave price if
// any, paid until end.
func (f *Fake) Set(id, customer, status, price string, end time.Time, meta map[string]string) {
	f.mu.Lock()
	fee := f.bundled[price]
	f.mu.Unlock()
	f.SetPaying(id, customer, status, price, fee, end, meta)
}

// SetPaying is Set with the flat monthly price the subscription pays besides, FeeCents a month, or none
// for "".
func (f *Fake) SetPaying(id, customer, status, price, fee string, end time.Time, meta map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	items := []any{map[string]any{
		"current_period_start": end.AddDate(0, -1, 0).Unix(), "current_period_end": end.Unix(),
		"price": map[string]any{"id": price, "billing_scheme": "tiered", "tiers_mode": "graduated", "transform_quantity": nil,
			"recurring": map[string]any{"usage_type": "metered", "meter": "mtr_test_sandbox", "interval": "month", "interval_count": 1},
			"tiers": []any{
				map[string]any{"up_to": FreeSeconds, "unit_amount_decimal": "0", "flat_amount": nil},
				map[string]any{"up_to": nil, "unit_amount_decimal": CentsPerSecond, "flat_amount": nil},
			}},
	}}
	if fee != "" {
		items = append(items, map[string]any{
			"current_period_start": end.AddDate(0, -1, 0).Unix(), "current_period_end": end.Unix(), "quantity": 1,
			"price": map[string]any{"id": fee, "billing_scheme": "per_unit", "unit_amount": FeeCents, "currency": "usd", "transform_quantity": nil,
				"recurring": map[string]any{"usage_type": "licensed", "interval": "month", "interval_count": 1}},
		})
	}
	f.subs[id] = map[string]any{
		"id": id, "object": "subscription", "customer": customer, "status": status, "livemode": false,
		"cancel_at_period_end": false, "metadata": meta,
		"items": map[string]any{"has_more": false, "data": items},
	}
}

// FeeCents, FreeSeconds and CentsPerSecond are the fake's prices: a $20 monthly fee, and sandbox time
// with 100 hours included, then $0.20 an hour, by the second.
const (
	FeeCents       = 2000
	FreeSeconds    = 360000
	CentsPerSecond = "0.005555555555"
)

// ForgetKeys forgets every idempotency key, as Stripe does after a day.
func (f *Fake) ForgetKeys() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys = map[string]*keyed{}
}

// countedFor is the value the meter has counted for customer, from start until end. f.mu is held.
func (f *Fake) countedFor(customer string, start, end int64) int64 {
	var n int64
	for _, e := range f.meter[:f.counted] {
		if e.Customer == customer && e.Timestamp >= start && e.Timestamp < end {
			n += e.Value
		}
	}
	return n
}

// Lag has the meter take usage without counting it, as Stripe's does for a while: its summaries, and an
// invoice made meanwhile, leave it out until Count.
func (f *Fake) Lag() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lag = true
}

// Count counts all the usage the meter took, and stops it lagging.
func (f *Fake) Count() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lag, f.counted = false, len(f.meter)
}

// MeterEvents are the usage the meter took, in order.
func (f *Fake) MeterEvents() []MeterEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]MeterEvent(nil), f.meter...)
}

// Edit changes a subscription the fake has, as Stripe would answer with it.
func (f *Fake) Edit(id string, fn func(map[string]any)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f.subs[id])
}

// Fail answers the next n calls with a server error.
func (f *Fake) Fail(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = n
}

// Hold makes each subscription read wait, once it has read what it answers, until the test closes the
// channel it is sent on hold; nil stops holding them.
func (f *Fake) Hold(hold chan chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hold = hold
}

// Calls are the calls the fake has taken, in order.
func (f *Fake) Calls() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Call(nil), f.calls...)
}

// Reads is how many things were read.
func (f *Fake) Reads() int {
	n := 0
	for _, c := range f.Calls() {
		if c.Method == "GET" {
			n++
		}
	}
	return n
}

// Posts are the calls that made something at path.
func (f *Fake) Posts(path string) []Call {
	var out []Call
	for _, c := range f.Calls() {
		if c.Method == "POST" && c.Path == path {
			out = append(out, c)
		}
	}
	return out
}

// Sign is the Stripe-Signature header for body, signed with secret at t.
func Sign(secret string, t time.Time, body []byte) string {
	ts := strconv.FormatInt(t.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "."))
	mac.Write(body)
	return "t=" + ts + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}

// Event is a test-mode Stripe event of type typ about object.
func Event(id, typ string, object map[string]any) []byte {
	b, _ := json.Marshal(map[string]any{"id": id, "object": "event", "type": typ, "livemode": false, "data": map[string]any{"object": object}})
	return b
}

// SubscriptionEvent is an event of type typ about subscription sub of customer.
func SubscriptionEvent(id, typ, sub, customer string) []byte {
	return Event(id, typ, map[string]any{"id": sub, "object": "subscription", "customer": customer})
}
