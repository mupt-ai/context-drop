package billing

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/billing/internal/db"
)

// WebhookPath is where Stripe delivers events.
const WebhookPath = "/v1/billing/stripe"

// Tolerance is how far an event's signed time may be from the server's clock: an event replayed
// later than this is refused even with a good signature.
const Tolerance = 5 * time.Minute

// eventsKept is how long an event's ID is kept to know it again. Stripe retries an event for three days.
const eventsKept = 7 * 24 * time.Hour

// verify checks a Stripe-Signature header against the body: a v1 signature, with the webhook secret, of
// the signed time and the body, at a time within Tolerance of now.
func verify(secret []byte, header string, body []byte, now time.Time) bool {
	var ts string
	var sigs []string
	for part := range strings.SplitSeq(header, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch k {
		case "t":
			ts = v
		case "v1":
			sigs = append(sigs, v)
		}
	}
	t, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || len(sigs) == 0 {
		return false
	}
	if d := now.Sub(time.Unix(t, 0)); d > Tolerance || d < -Tolerance {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(ts))
	mac.Write([]byte("."))
	mac.Write(body)
	want := mac.Sum(nil)
	ok := false
	for _, s := range sigs {
		got, err := hex.DecodeString(s)
		if err == nil && hmac.Equal(got, want) {
			ok = true
		}
	}
	return ok
}

// event is what this server reads of a Stripe event.
type event struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Livemode bool   `json:"livemode"`
	Data     struct {
		Object json.RawMessage `json:"object"`
	} `json:"data"`
}

// Webhook takes the events Stripe delivers. It answers 2xx once an event is dealt with, or needs no
// dealing with, and 5xx when Stripe should send it again.
func (s *Service) Webhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "too large", http.StatusRequestEntityTooLarge)
		return
	}
	if !verify(s.secret, r.Header.Get("Stripe-Signature"), body, s.now()) {
		s.log.Warn("billing: webhook signature refused")
		http.Error(w, "bad signature", http.StatusBadRequest)
		return
	}
	var ev event
	if err := json.Unmarshal(body, &ev); err != nil || ev.ID == "" {
		http.Error(w, "bad event", http.StatusBadRequest)
		return
	}
	if err := s.handle(r.Context(), ev); err != nil {
		s.log.Warn("billing: event not handled; Stripe will send it again", "event", ev.ID, "type", ev.Type, "err", err)
		http.Error(w, "try again", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// handle deals with one verified event: it reads the subscription the event is about from Stripe, and
// keeps what Stripe says of it now. An error means Stripe should send it again.
func (s *Service) handle(ctx context.Context, ev event) error {
	if ev.Livemode != s.live {
		s.log.Warn("billing: event ignored: its mode is not the key's", "event", ev.ID, "livemode", ev.Livemode)
		return nil
	}
	var seen int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM billing_events WHERE id = ?`, ev.ID).Scan(&seen); err != nil {
		return err
	}
	if seen > 0 {
		return nil
	}
	subID, customer, org, ok := about(ev)
	kept := false
	if ok && subID != "" {
		var err error
		if kept, err = s.sync(ctx, subID, customer, org); err != nil {
			return err
		}
	}
	// A checkout that was paid or expired can't be paid through again. A paid one's attempt is let go
	// only once its subscription is kept above, since that is what stops a second being sold. While it
	// is not, the attempt is marked paid, so nobody is sent to its page and another checkout reads the
	// session from Stripe again first, and Stripe is asked to send the event again.
	var cs session
	switch ev.Type {
	case "checkout.session.expired":
		if json.Unmarshal(ev.Data.Object, &cs) == nil {
			if err := s.checkoutEnded(ctx, cs.ID, cs.Metadata["context_drop_attempt"]); err != nil {
				return err
			}
		}
	case "checkout.session.completed", "checkout.session.async_payment_succeeded", "checkout.session.async_payment_failed":
		if json.Unmarshal(ev.Data.Object, &cs) == nil && cs.Metadata["context_drop_attempt"] != "" {
			if !kept {
				s.log.Error("billing: a paid checkout's subscription was not kept; its checkout stays open", "event", ev.ID, "subscription", subID)
				if err := s.checkoutPaid(ctx, cs.ID, cs.Metadata["context_drop_attempt"]); err != nil {
					return err
				}
				return errors.New("billing: a paid checkout's subscription was not kept")
			}
			if err := s.checkoutEnded(ctx, cs.ID, cs.Metadata["context_drop_attempt"]); err != nil {
				return err
			}
		}
	default:
		if !ok {
			return nil // not an event billing keeps
		}
	}
	return s.remember(ctx, ev.ID)
}

// remember keeps an event's ID, to know it when it comes again, and forgets those old enough that it
// won't.
func (s *Service) remember(ctx context.Context, id string) error {
	now := s.now()
	return s.db.InTx(ctx, func(tx *db.Tx) error {
		if _, err := tx.Exec(`INSERT INTO billing_events (id, received) VALUES (?, ?) ON CONFLICT (id) DO NOTHING`, id, now.Unix()); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM billing_events WHERE received < ?`, now.Add(-eventsKept).Unix())
		return err
	})
}

// about is the subscription an event is about, the customer the event names, and the org a checkout
// says it was for; ok is false for an event about none.
func about(ev event) (subID, customer, org string, ok bool) {
	switch ev.Type {
	case "checkout.session.completed", "checkout.session.async_payment_succeeded", "checkout.session.async_payment_failed":
		var cs struct {
			Mode              string `json:"mode"`
			Customer          ref    `json:"customer"`
			Subscription      ref    `json:"subscription"`
			ClientReferenceID string `json:"client_reference_id"`
		}
		if json.Unmarshal(ev.Data.Object, &cs) != nil || cs.Mode != "subscription" {
			return "", "", "", false
		}
		// A checkout this server started names its org; one without is someone else's.
		if cs.ClientReferenceID == "" {
			return "", "", "", false
		}
		return string(cs.Subscription), string(cs.Customer), cs.ClientReferenceID, true
	case "customer.subscription.created", "customer.subscription.updated", "customer.subscription.deleted",
		"customer.subscription.paused", "customer.subscription.resumed", "customer.subscription.pending_update_applied",
		"customer.subscription.pending_update_expired":
		var x struct {
			ID       string `json:"id"`
			Customer ref    `json:"customer"`
		}
		if json.Unmarshal(ev.Data.Object, &x) != nil || x.ID == "" {
			return "", "", "", false
		}
		return x.ID, string(x.Customer), "", true
	case "invoice.paid", "invoice.payment_succeeded", "invoice.payment_failed", "invoice.payment_action_required",
		"invoice.marked_uncollectible", "invoice.voided":
		var in struct {
			Customer     ref `json:"customer"`
			Subscription ref `json:"subscription"` // before 2025-03-31
			Parent       struct {
				SubscriptionDetails struct {
					Subscription ref `json:"subscription"`
				} `json:"subscription_details"`
			} `json:"parent"`
		}
		if json.Unmarshal(ev.Data.Object, &in) != nil {
			return "", "", "", false
		}
		id := in.Subscription
		if id == "" {
			id = in.Parent.SubscriptionDetails.Subscription
		}
		if id == "" {
			return "", "", "", false // an invoice for no subscription
		}
		return string(id), string(in.Customer), "", true
	}
	return "", "", "", false
}

// sync reads a subscription from Stripe and keeps it for the org whose customer it is. customer is the
// customer the event named, and org the org it named, when it named one: a subscription whose
// customer is not the one named, or is no org's, or whose org differs from one named, is not kept.
// Two reads racing each other keep whichever started later, so an old answer never replaces a newer one:
// each takes a number from the database before it asks Stripe, so the order holds across servers
// whatever their clocks say. kept is whether billing has the subscription for org's customer now.
func (s *Service) sync(ctx context.Context, id, customer, org string) (kept bool, err error) {
	if !strings.HasPrefix(id, "sub_") || strings.ContainsAny(id, "/?#%") {
		s.log.Warn("billing: not a subscription ID", "subscription", id)
		return false, nil
	}
	seq, err := s.nextRead(ctx)
	if err != nil {
		return false, err
	}
	var x subscription
	if err := s.stripe.get(ctx, "/v1/subscriptions/"+url.PathEscape(id)+"?expand[]=items.data.price.tiers", &x); err != nil {
		if notFound(err) {
			s.log.Warn("billing: no such subscription at Stripe", "subscription", id)
			return false, nil
		}
		return false, err
	}
	owner, known, err := s.orgOf(ctx, string(x.Customer))
	if err != nil {
		return false, err
	}
	switch {
	case x.ID != id || x.Object != "subscription":
		s.log.Warn("billing: Stripe answered with another object", "subscription", id)
		return false, nil
	case x.Livemode != s.live:
		s.log.Warn("billing: subscription ignored: its mode is not the key's", "subscription", id)
		return false, nil
	case !known:
		s.log.Warn("billing: subscription ignored: its customer is no org's", "subscription", id)
		return false, nil
	case customer != "" && customer != string(x.Customer),
		org != "" && org != owner,
		x.Metadata["context_drop_org"] != "" && x.Metadata["context_drop_org"] != owner:
		s.log.Warn("billing: subscription ignored: it names another customer or org", "subscription", id, "org", owner)
		return false, nil
	}
	bought := x.sold()
	price, steps := bought.price, bought.steps
	if price != "" {
		if plan, ok := s.plans[price]; !ok {
			s.log.Warn("billing: subscription is on a price this server does not offer", "subscription", id, "org", owner)
		} else if bought.fee != s.fees[plan] {
			s.log.Warn("billing: subscription does not pay its plan's fee", "subscription", id, "org", owner, "plan", plan)
		}
	} else {
		s.log.Warn("billing: subscription is not one this server sold", "subscription", id, "org", owner)
	}
	cancel := 0
	if x.CancelAtPeriodEnd {
		cancel = 1
	}
	tiers := ""
	if steps != nil {
		tiers = tiersJSON(steps)
	}
	now := s.now().Unix()
	err = s.db.InTx(ctx, func(tx *db.Tx) error {
		var was string
		var at, pastDue int64
		err := tx.QueryRow(`SELECT org, seq, past_due_since FROM billing_subscriptions WHERE subscription = ?`+tx.ForUpdate(), id).Scan(&was, &at, &pastDue)
		// A failed payment's grace runs from when this server first saw it failed.
		switch {
		case x.Status != "past_due":
			pastDue = 0
		case pastDue == 0:
			pastDue = now
		}
		switch {
		case db.NoRows(err):
			_, err = tx.Exec(`INSERT INTO billing_subscriptions (subscription, org, customer, status, price, period_start, period_end, cancel_at_period_end,
				past_due_since, tiers, fee, fee_cents, seq) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, owner, string(x.Customer), x.Status, price,
				x.periodStart(), x.periodEnd(), cancel, pastDue, tiers, bought.fee, bought.feeCents, seq)
			if db.Duplicate(err) {
				return errors.New("billing: subscription saved at the same moment; try again")
			}
		case err != nil:
		case was != owner:
			s.log.Warn("billing: subscription ignored: it was another org's", "subscription", id, "org", owner)
			return nil
		case at >= seq:
			kept = true
			return nil // a read that started later is kept already
		default:
			_, err = tx.Exec(`UPDATE billing_subscriptions SET customer = ?, status = ?, price = ?, period_start = ?, period_end = ?, cancel_at_period_end = ?,
				past_due_since = ?, tiers = ?, fee = ?, fee_cents = ?, seq = ? WHERE subscription = ?`, string(x.Customer), x.Status, price, x.periodStart(),
				x.periodEnd(), cancel, pastDue, tiers, bought.fee, bought.feeCents, seq, id)
		}
		if err == nil {
			kept = true
			s.log.Info("billing: subscription", "org", owner, "subscription", id, "status", x.Status, "plan", s.plans[price])
		}
		return err
	})
	return kept && err == nil, err
}

// nextRead numbers a read of Stripe: each is numbered after every one taken before it, by any server
// sharing the database.
func (s *Service) nextRead(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.InTx(ctx, func(tx *db.Tx) error {
		if _, err := tx.Exec(`INSERT INTO billing_reads (id, n) VALUES (1, 1) ON CONFLICT (id) DO UPDATE SET n = billing_reads.n + 1`); err != nil {
			return err
		}
		return tx.QueryRow(`SELECT n FROM billing_reads WHERE id = 1`).Scan(&n)
	})
	return n, err
}
