package billing

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/billing/internal/db/dbtest"
	"contextdrop.dev/billing/internal/identity"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func response(body []byte) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body))}, nil
}

type currentOrg struct{ identity.Org }

func (o currentOrg) Exists(_ context.Context, org identity.Org) (bool, error) {
	return o.Key() == org.Key(), nil
}

func TestPrepaid(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	org := identity.Org{ID: "acme", Created: now}
	raw, err := os.ReadFile("testdata/prepaid.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	headers := func(key, id string) http.Header {
		var m map[string]string
		if err := json.Unmarshal(bytes.ReplaceAll(fixture[key], fixture["id"], []byte(`"`+id+`"`)), &m); err != nil {
			t.Error(err)
		}
		h := make(http.Header)
		for k, v := range m {
			h.Set(k, v)
		}
		return h
	}
	var event []byte
	var calls atomic.Int32
	var pending, disabled bool
	c := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host {
		case "api.stripe.com":
			if r.Header.Get("Authorization") != "Bearer "+testKey {
				t.Error("wrong Stripe key")
			}
			if r.URL.Path == "/v1/checkout/sessions" {
				if r.FormValue("mode") != "payment" || r.FormValue("line_items[0][price_data][unit_amount]") != "1000" {
					t.Error("wrong pack")
				}
				return response([]byte(`{"id":"cs_1","url":"https://checkout.stripe.com/test","livemode":false}`))
			}
			if !strings.HasPrefix(r.URL.Path, "/v1/events/") {
				t.Error(r.URL.Path)
			}
			return response(event)
		case "routing.dari.dev":
			if r.Header.Get("Authorization") != "Bearer platform" {
				t.Error("wrong gateway key")
			}
			if r.URL.Path == "/v1/prepaid" {
				if disabled {
					return response([]byte(`{}`))
				}
				return response(fixture["capabilities"])
			}
			id := strings.TrimPrefix(r.URL.Path, "/v1/prepaid/")
			kind := "receipt"
			if r.Method == "POST" {
				calls.Add(1)
				id = r.Header.Get("X-Dari-Prepaid-Id")
				if len(id) != 36 || r.URL.Path != "/v1/chat/completions" {
					t.Error("bad dispatch", r.URL.Path, id)
				}
				for k, v := range headers("headers", id) {
					if r.Header.Get(k) != v[0] {
						t.Error("wrong header", k)
					}
				}
				var req map[string]any
				if json.NewDecoder(r.Body).Decode(&req) != nil || req["max_completion_tokens"] != float64(4096) || req["model"] != "openai/gpt-6-luna" || len(req) != 3 {
					t.Error("bad standard request", req)
				}
				resp, _ := response(fixture["response"])
				resp.Header = headers("response_headers", id)
				if pending {
					resp.StatusCode = http.StatusConflict
				}
				return resp, nil
			}
			if pending {
				kind = "pending"
			}
			return response(bytes.ReplaceAll(fixture[kind], fixture["id"], []byte(`"`+id+`"`)))
		}
		return nil, errInference
	})}
	i := &Inference{stripe: newStripe("", testKey, c), http: c, secret: testSecret, signingKey: strings.Repeat("s", 32), orgs: currentOrg{org}, gatewayKey: "platform", db: dbtest.Open(t)}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(i.init())
	balance := func(want int64) {
		t.Helper()
		got, err := i.Balance(ctx, org)
		must(err)
		if got != want {
			t.Fatalf("balance %d want %d", got, want)
		}
	}
	g := grant{Org: org.Key(), Hire: "a", Job: "1", Hold: "m" + strings.Repeat("1", 40), Expires: now.Add(time.Minute).Unix()}
	b, _ := json.Marshal(g)
	p := base64.RawURLEncoding.EncodeToString(b)
	mac := hmac.New(sha256.New, []byte(i.signingKey))
	mac.Write([]byte("inference-v1:" + p))
	token := p + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if i.Computer(ctx, token, "hold", nil) == nil {
		t.Fatal("zero balance admitted computer")
	}
	if i.reserve(ctx, org, g, "free", "inference") == nil || calls.Load() != 0 {
		t.Fatal("zero balance admitted paid inference")
	}
	disabled = true
	if _, err := i.Checkout(ctx, org, "test"); err == nil {
		t.Fatal("sold without capability")
	}
	disabled = false
	_, err = i.Checkout(ctx, org, "test")
	must(err)
	balance(0)
	deliver := func() error { return i.Webhook(ctx, event, sign(testSecret, now, event), now) }
	paid := map[string]any{"id": "cs_1", "payment_intent": "pi_1", "currency": "usd", "amount_total": 1000, "mode": "payment", "payment_status": "unpaid"}
	event = ev("evt_1", "checkout.session.completed", paid)
	must(deliver())
	balance(0)
	paid["payment_status"] = "paid"
	event = ev("evt_2", "checkout.session.completed", paid)
	if i.Webhook(ctx, event, "bad", now) == nil {
		t.Fatal("accepted forgery")
	}
	wrong := ev("evt_foreign", "checkout.session.completed", paid)
	if i.Webhook(ctx, wrong, sign(testSecret, now, wrong), now) == nil {
		t.Fatal("wrong account")
	}
	balance(0)
	race := func(fn func()) {
		var wg sync.WaitGroup
		for range 10 {
			wg.Go(fn)
		}
		wg.Wait()
	}
	race(func() {
		if err := deliver(); err != nil {
			t.Error(err)
		}
	})
	event = ev("evt_3", "checkout.session.async_payment_succeeded", paid)
	must(deliver())
	balance(10000000)
	other := org
	other.Created = now.Add(time.Second)
	if v, err := i.Balance(ctx, other); v != 0 || err != nil {
		t.Fatal("recycled org")
	}
	if i.Computer(ctx, token+"a", "hold", nil) == nil {
		t.Fatal("bad grant")
	}
	must(i.Computer(ctx, token, "hold", nil))
	if i.Computer(ctx, token, "hold", nil) == nil {
		t.Fatal("duplicate dispatch")
	}
	balance(10000000 - computerCost(2400))
	if i.Computer(ctx, token, "settle", nil) == nil {
		t.Fatal("missing usage")
	}
	chat := func(msg string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/", strings.NewReader(fmt.Sprintf(`{"model":%q,"stream":true,"messages":[{"role":"user","content":%q}]}`, prepaidModel, msg)))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		i.Chat(w, r)
		return w
	}
	var success atomic.Int32
	race(func() {
		w := chat("hello")
		if w.Code == 200 {
			success.Add(1)
			if !strings.Contains(w.Body.String(), "[DONE]") || !strings.Contains(w.Body.String(), "call_1") {
				t.Error("bad tool stream")
			}
		}
	})
	if calls.Load() != 1 || success.Load() < 1 {
		t.Fatalf("dispatch %d success %d", calls.Load(), success.Load())
	}
	if chat("hello").Code != 200 || calls.Load() != 1 {
		t.Fatal("lost response did not replay without another charge")
	}
	pending = true
	if chat("second").Code == 200 {
		t.Fatal("pending")
	}
	if i.reconcile(ctx) == nil {
		t.Fatal("released pending")
	}
	balance(10000000 - computerCost(2400) - 20 - holdMicros)
	pending = false
	_, err = i.db.Exec(`UPDATE inference_calls SET checked=0`)
	must(err)
	must(i.reconcile(ctx))
	sec := int64(18)
	race(func() {
		if err := i.Computer(ctx, token, "settle", &sec); err != nil {
			t.Error(err)
		}
	})
	balance(10000000 - 40 - 1000)
	if chat("hello").Code == 200 || chat("after pause").Code == 200 {
		t.Fatal("spent on closed turn")
	}
	spent, err := i.Spending(ctx, org)
	must(err)
	if spent != (Spending{Computer: 1000, Inference: 40}) {
		t.Fatal(spent)
	}
	event = ev("evt_4", "charge.refunded", map[string]any{"id": "ch", "payment_intent": "pi_1", "amount_refunded": 200})
	must(deliver())
	must(deliver())
	balance(8000000 - 1040)
	event = ev("evt_5", "charge.dispute.created", map[string]any{"id": "dp", "payment_intent": "pi_1"})
	must(deliver())
	balance(-1040)
}

func TestPrepaidSharedLastFunds(t *testing.T) {
	ctx := t.Context()
	i := Inference{db: dbtest.Open(t)}
	org := identity.Org{ID: "o", Created: time.Now()}
	g := grant{Org: org.Key(), Hire: "a", Hold: "m1"}
	if err := i.init(); err != nil {
		t.Fatal(err)
	}
	if _, err := i.db.Exec(`INSERT INTO inference_wallets VALUES(?,?)`, org.Key(), computerCost(2400)*2+holdMicros); err != nil {
		t.Fatal(err)
	}
	if err := i.reserve(ctx, org, g, g.Hold, "computer"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var spent atomic.Int64
	wg.Go(func() {
		if i.reserve(ctx, org, g, "m2", "computer") == nil {
			spent.Add(computerCost(2400))
		}
	})
	for n := range 20 {
		wg.Go(func() {
			if i.reserve(ctx, org, g, fmt.Sprint(n), "inference") == nil {
				spent.Add(holdMicros)
			}
		})
	}
	wg.Wait()
	left, err := i.Balance(ctx, org)
	if err != nil || left < 0 || left >= holdMicros || left+spent.Load() != computerCost(2400)+holdMicros {
		t.Fatal(left, err)
	}
}

func TestPrepaidUnresolved(t *testing.T) {
	ctx := t.Context()
	org := identity.Org{ID: "fresh", Created: time.Now()}
	g := grant{Org: org.Key(), Hire: "hire", Hold: "computer"}
	var missing, cancelled bool
	i := Inference{db: dbtest.Open(t), http: &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/v1/prepaid/call/cancel" && r.Method == "POST" {
			cancelled = true
			return response([]byte(`{"id":"call","status":"rejected","cost_microusd":0}`))
		}
		if missing {
			return &http.Response{StatusCode: 404, Body: http.NoBody}, nil
		}
		return response([]byte(`{"id":"late","status":"waived","cost_microusd":0}`))
	})}}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(i.init())
	exec := func(q string, args ...any) { _, err := i.db.Exec(q, args...); must(err) }
	exec(`INSERT INTO inference_wallets VALUES(?,?)`, org.Key(), 1000000)
	must(i.reserve(ctx, org, g, g.Hold, "computer"))
	must(i.reserve(ctx, org, g, "late", "inference"))
	must(i.reconcile(ctx))
	missing = true
	must(i.reserve(ctx, org, g, "call", "inference"))
	if i.reconcile(ctx) == nil || cancelled {
		t.Fatal("premature release on missing receipt")
	}
	exec(`UPDATE inference_calls SET opened=opened-601,checked=0`)
	must(i.reconcile(ctx))
	if !cancelled {
		t.Fatal("missing cancellation fence")
	}
	s, err := i.Spending(ctx, org)
	must(err)
	if s != (Spending{Held: computerCost(2400)}) {
		t.Fatal(s)
	}
	exec(`UPDATE inference_calls SET opened=opened-7200`)
	must(i.reconcile(ctx))
	cost := int64(1)
	if i.settle(ctx, org, g.Hold, &cost, "") == nil {
		t.Fatal("late settlement replaced waiver")
	}
	got, err := i.Balance(ctx, org)
	must(err)
	if got != 1000000 {
		t.Fatal(got)
	}
}

// A refund can race ahead of the paid event. A subsequent delivery can't
// undo that refund or turn an already disputed payment back into credit.
func TestPrepaidReversalBeforeCheckoutDelivery(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	org := identity.Org{ID: "late", Created: now}
	var event []byte
	c := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) { return response(event) })}
	i := Inference{db: dbtest.Open(t), stripe: newStripe("", testKey, c), secret: testSecret}
	if err := i.init(); err != nil {
		t.Fatal(err)
	}
	if _, err := i.db.Exec(`INSERT INTO inference_checkouts(session,org) VALUES(?,?)`, "cs_late", org.Key()); err != nil {
		t.Fatal(err)
	}
	deliver := func(b []byte, want int64) {
		t.Helper()
		event = b
		if err := i.Webhook(ctx, event, sign(testSecret, now, event), now); err != nil {
			t.Fatal(err)
		}
		got, err := i.Balance(ctx, org)
		if err != nil || got != want {
			t.Fatalf("balance %d, want %d: %v", got, want, err)
		}
	}
	refund := ev("evt_refund", "charge.refunded", map[string]any{"id": "ch", "payment_intent": "pi_late", "amount_refunded": 300})
	paid := ev("evt_late", "checkout.session.completed", map[string]any{"id": "cs_late", "payment_intent": "pi_late", "mode": "payment", "currency": "usd", "payment_status": "paid", "amount_total": 1000})
	deliver(refund, 0)
	deliver(paid, 7000000)
	deliver(refund, 7000000)
	deliver(ev("evt_dispute", "charge.dispute.created", map[string]any{"id": "dp", "payment_intent": "pi_late"}), 0)
	deliver(paid, 0)
}

func TestPrepaidRequiresWinnerHeaders(t *testing.T) {
	for _, tc := range []struct {
		id    string
		costs []string
	}{
		{"wrong", []string{"20"}}, {"id", nil}, {"id", []string{"0"}}, {"id", []string{"20.5"}}, {"id", []string{"265573"}}, {"id", []string{"20", "21"}},
	} {
		i := Inference{http: &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
			resp, _ := response([]byte(`{"usage":{"total_tokens":120}}`))
			resp.Header = http.Header{"X-Dari-Prepaid-Id": {tc.id}, "X-Dari-Cost-Microusd": tc.costs}
			return resp, nil
		})}}
		if _, err := i.dispatch(t.Context(), "id", []byte(`{}`)); err == nil {
			t.Errorf("accepted untrusted charge: %+v", tc)
		}
	}
}
