package billing

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/billing/internal/db"
)

// An org has at most one checkout it could still pay through: its attempt. An attempt is made, and
// saved, before Stripe is asked for a checkout session, under an ID that is the idempotency key of
// that request, so asking again after an answer was lost makes no second session. A session lasts
// CheckoutTTL, which Stripe enforces. An owner asking for the same plan again gets the same session;
// another plan, or a new checkout once the attempt's time is nearly up, first ends the session the
// attempt made, and is refused while that can't be confirmed with Stripe.

// CheckoutTTL is how long a checkout session can be paid through. Stripe takes 30 minutes at least, from
// when it is asked, which a request asked again after a lost answer must still leave.
const CheckoutTTL = 40 * time.Minute

// checkoutReuse is how much of a session's time must be left for an owner to be sent back to it,
// rather than to a new one.
const checkoutReuse = 10 * time.Minute

// stripeMinTTL is the least time Stripe lets a session have, from when it is asked for: an attempt
// whose session may not have been made is asked for again only while its end is further off than that.
const stripeMinTTL = 30*time.Minute + time.Minute

// Attempt states. A done attempt made no session, or one that has expired or been paid.
const (
	attemptCreating = "creating" // saved, and its session asked for; whether Stripe made it may be unknown
	attemptOpen     = "open"     // Stripe made its session, which may still be paid
	attemptPaid     = "paid"     // its session was paid, and the subscription it made is not kept yet
	attemptDone     = "done"
)

// ErrCheckoutOpen is an org with a checkout that can still be paid, which could not be ended just now.
// ErrMonthTurning is a checkout asked for in the last minutes of a month (UTC): one paid in either month
// can't be anchored to the right 1st.
var ErrMonthTurning = errors.New("billing runs by calendar month (UTC), and this one ends in under half an hour: check out again once it turns")

var ErrCheckoutOpen = errors.New("the org has a checkout open that could not be closed just now; try again in a few minutes")

// ErrNoOrg is an org that is not there (any more).
var ErrNoOrg = errors.New("no such org")

const checkoutSchema = `
CREATE TABLE IF NOT EXISTS billing_checkouts (
	org TEXT PRIMARY KEY,
	attempt TEXT NOT NULL,
	plan TEXT NOT NULL,
	customer TEXT NOT NULL,
	back TEXT NOT NULL,
	expires BIGINT NOT NULL,
	state TEXT NOT NULL,
	session TEXT NOT NULL,
	url TEXT NOT NULL
)`

type attempt struct {
	org, id, plan, customer, back string
	expires                       int64
	state, session, url           string
}

func (s *Service) attemptOf(ctx context.Context, org string) (attempt, bool, error) {
	a := attempt{org: org}
	err := s.db.QueryRowContext(ctx, `SELECT attempt, plan, customer, back, expires, state, session, url FROM billing_checkouts WHERE org = ?`, org).
		Scan(&a.id, &a.plan, &a.customer, &a.back, &a.expires, &a.state, &a.session, &a.url)
	if db.NoRows(err) {
		return a, false, nil
	}
	return a, err == nil, err
}

// Checkout starts buying plan for org, for one of its owners, and returns the Stripe page to pay on,
// which sends the person back to back afterwards. Paying there changes nothing here until Stripe's
// webhook says so.
func (s *Service) Checkout(ctx context.Context, org, plan, back string) (string, error) {
	if _, ok := s.prices[plan]; !ok {
		return "", ErrUnknownPlan
	}
	if err := s.orgThere(ctx, org); err != nil {
		return "", err
	}
	for range 4 {
		st, err := s.Status(ctx, org)
		if err != nil {
			return "", err
		}
		if st.Subscribed {
			return "", ErrSubscribed
		}
		a, found, err := s.attemptOf(ctx, org)
		if err != nil {
			return "", err
		}
		now := s.now()
		if found && a.state != attemptDone {
			ends := time.Unix(a.expires, 0)
			if a.plan == plan && a.state == attemptOpen && now.Add(checkoutReuse).Before(ends) {
				return a.url, nil
			}
			if a.plan == plan && a.state == attemptCreating && now.Add(stripeMinTTL).Before(ends) {
				return s.create(ctx, a) // the same request again, which makes no second session
			}
			// Another plan, or a session nearly out of time: the one the attempt made must end first.
			if err := s.settle(ctx, a); err != nil {
				return "", err
			}
			continue
		}
		customer, err := s.ensureCustomer(ctx, org)
		if err != nil {
			return "", err
		}
		// A session ends by the end of the month it was made in, so whenever it is paid, the subscription it
		// makes is anchored to the 1st after.
		expires := now.Add(CheckoutTTL)
		if turn := nextMonth(now); expires.After(turn) {
			if turn.Sub(now) < stripeMinTTL {
				return "", ErrMonthTurning
			}
			expires = turn
		}
		b := make([]byte, 16)
		_, _ = rand.Read(b)
		next := attempt{org: org, id: hex.EncodeToString(b), plan: plan, customer: customer, back: back,
			expires: expires.Unix(), state: attemptCreating}
		if err := s.orgThere(ctx, org); err != nil {
			return "", err
		}
		claimed, err := s.claim(ctx, next, a.id)
		if err != nil {
			return "", err
		}
		if claimed {
			return s.create(ctx, next)
		}
	}
	return "", ErrCheckoutOpen
}

// claim saves a new attempt for its org, unless the org has an attempt other than the done one
// named was (empty for none), as when another owner started one at the same moment. It refuses with
// ErrSubscribed when the org has a subscription that has not ended, looked at after the attempt row is
// taken: a paid checkout's subscription is kept before its attempt is done, so one paid since Checkout
// last looked is seen here.
func (s *Service) claim(ctx context.Context, a attempt, was string) (bool, error) {
	claimed := false
	err := s.db.InTx(ctx, func(tx *db.Tx) error {
		var res interface{ RowsAffected() (int64, error) }
		var err error
		if was == "" {
			res, err = tx.Exec(`INSERT INTO billing_checkouts (org, attempt, plan, customer, back, expires, state, session, url)
				VALUES (?, ?, ?, ?, ?, ?, ?, '', '') ON CONFLICT (org) DO NOTHING`, a.org, a.id, a.plan, a.customer, a.back, a.expires, a.state)
		} else {
			res, err = tx.Exec(`UPDATE billing_checkouts SET attempt = ?, plan = ?, customer = ?, back = ?, expires = ?, state = ?, session = '', url = ''
				WHERE org = ? AND attempt = ? AND state = ?`, a.id, a.plan, a.customer, a.back, a.expires, a.state, a.org, was, attemptDone)
		}
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n != 1 {
			return err
		}
		var live int
		if err := tx.QueryRow(`SELECT count(*) FROM billing_subscriptions WHERE org = ? AND status NOT IN ('canceled', 'incomplete_expired')`, a.org).Scan(&live); err != nil {
			return err
		}
		if live > 0 {
			return ErrSubscribed
		}
		claimed = true
		return nil
	})
	return claimed, err
}

// orgThere fails unless Context Drop says org is still there.
func (s *Service) orgThere(ctx context.Context, org string) error {
	if s.exists == nil {
		return ErrNotWired
	}
	ok, err := s.exists(ctx, org)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNoOrg
	}
	return nil
}

// session is what this server reads of a checkout session.
type session struct {
	ID           string            `json:"id"`
	Object       string            `json:"object"`
	Status       string            `json:"status"` // open, complete or expired
	URL          string            `json:"url"`
	Customer     ref               `json:"customer"`
	Subscription ref               `json:"subscription"`
	Metadata     map[string]string `json:"metadata"`
}

// create asks Stripe for the attempt's session, under the attempt's ID as the idempotency key and with
// what was saved for it, so it is the same request each time: Stripe makes the session once, and answers
// each ask with it.
func (s *Service) create(ctx context.Context, a attempt) (string, error) {
	cs, err := s.requestSession(ctx, a)
	if err != nil {
		s.log.Warn("billing: checkout not started", "org", a.org, "err", err)
		return "", ErrStripe
	}
	var res interface{ RowsAffected() (int64, error) }
	res, err = s.db.ExecContext(ctx, `UPDATE billing_checkouts SET state = ?, session = ?, url = ? WHERE org = ? AND attempt = ? AND state = ?`,
		attemptOpen, cs.ID, cs.URL, a.org, a.id, attemptCreating)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// The attempt moved on while Stripe answered: someone else is ending it, or it was paid. Its
		// session was looked up or ended by whoever moved it; this one sends nobody to it.
		var state, session string
		if err := s.db.QueryRowContext(ctx, `SELECT state, session FROM billing_checkouts WHERE org = ? AND attempt = ?`, a.org, a.id).Scan(&state, &session); err != nil || state != attemptOpen || session != cs.ID {
			return "", ErrCheckoutOpen
		}
	}
	s.log.Info("billing: checkout started", "org", a.org, "plan", a.plan)
	return cs.URL, nil
}

func (s *Service) requestSession(ctx context.Context, a attempt) (session, error) {
	var cs session
	params := form{
		"mode":                           "subscription",
		"customer":                       a.customer,
		"client_reference_id":            a.org,
		"line_items[0][price]":           s.prices[a.plan],
		"expires_at":                     strconv.FormatInt(a.expires, 10),
		"metadata[context_drop_org]":     a.org,
		"metadata[context_drop_attempt]": a.id,
		"subscription_data[metadata][context_drop_org]": a.org,
		// Billing periods are calendar months (UTC), as Context Drop counts usage against limits.
		"subscription_data[billing_cycle_anchor]": strconv.FormatInt(nextMonth(time.Unix(a.expires-1, 0)).Unix(), 10),
		"success_url": a.back,
		"cancel_url":  a.back,
	}
	if fee, ok := s.fees[a.plan]; ok {
		params["line_items[1][price]"], params["line_items[1][quantity]"] = fee, "1"
	}
	if s.tax {
		// Stripe works out the tax from the address the payer gives, and keeps it on the customer.
		params["automatic_tax[enabled]"] = "true"
		params["billing_address_collection"] = "required"
		params["customer_update[address]"] = "auto"
		params["customer_update[name]"] = "auto"
		params["tax_id_collection[enabled]"] = "true"
	}
	err := s.stripe.postKeyed(ctx, "/v1/checkout/sessions", "cdrop-checkout-"+a.id, params, &cs)
	if err == nil && (!strings.HasPrefix(cs.ID, "cs_") || !strings.HasPrefix(cs.URL, "https://")) {
		err = errors.New("stripe: a checkout session without an ID or a page")
	}
	return cs, err
}

// settle ends the attempt: it finds the session the attempt made, if any, and has Stripe expire it,
// or learns it was paid and keeps the subscription it made. It returns nil once Stripe has confirmed
// that the attempt's session can no longer be paid, and the attempt is done; otherwise it fails closed.
func (s *Service) settle(ctx context.Context, a attempt) error {
	id := a.session
	if a.state == attemptCreating {
		var se *stripeError
		var err error
		if s.now().Add(stripeMinTTL).Before(time.Unix(a.expires, 0)) {
			// Whether Stripe made it is unknown: the same request again says, making nothing new.
			// Nearer its end, Stripe would refuse a session it never made, so the list is read instead.
			var cs session
			if cs, err = s.requestSession(ctx, a); err == nil {
				id = cs.ID
			}
		}
		switch {
		case id != "":
		case err != nil && !(errors.As(err, &se) && se.Status/100 == 4 && se.Status != http.StatusConflict && se.Status != http.StatusTooManyRequests):
			// Stripe failed, or is making it now: still unknown.
			s.log.Warn("billing: an open checkout could not be found", "org", a.org, "err", err)
			return ErrCheckoutOpen
		default:
			// Its time is past, so no session can be made for it any more, or Stripe refused to make
			// it again: a session it made, if any, is among the customer's, whatever became of it. An
			// open one is expired, and a paid one's subscription is kept, before the attempt is done.
			made, err := s.sessionsOf(ctx, a)
			if err != nil {
				s.log.Warn("billing: the customer's checkouts could not be listed", "org", a.org, "err", err)
				return ErrCheckoutOpen
			}
			for _, cs := range made {
				if err := s.endSession(ctx, a, cs.ID); err != nil {
					return err
				}
			}
			return s.done(ctx, a)
		}
	}
	if err := s.endSession(ctx, a, id); err != nil {
		return err
	}
	return s.done(ctx, a)
}

// endSession has Stripe expire a session, and confirms it can no longer be paid: expired, or paid
// already, in which case the subscription it made is kept before anything else is done.
func (s *Service) endSession(ctx context.Context, a attempt, id string) error {
	if !strings.HasPrefix(id, "cs_") || strings.ContainsAny(id, "/?#%") {
		return ErrCheckoutOpen
	}
	var cs session
	if err := s.stripe.post(ctx, "/v1/checkout/sessions/"+url.PathEscape(id)+"/expire", form{}, &cs); err != nil || cs.Status != "expired" {
		// It may have been paid or expired already, which Stripe refuses to expire: read it.
		cs = session{}
		if err := s.stripe.get(ctx, "/v1/checkout/sessions/"+url.PathEscape(id), &cs); err != nil {
			s.log.Warn("billing: a checkout could not be read", "org", a.org, "err", err)
			return ErrCheckoutOpen
		}
	}
	if cs.ID != id || string(cs.Customer) != a.customer {
		s.log.Warn("billing: Stripe answered with another checkout", "org", a.org)
		return ErrCheckoutOpen
	}
	switch cs.Status {
	case "expired":
		return nil
	case "complete":
		// Paid, or paying (an async payment not yet cleared): either way its subscription, active or
		// incomplete, is kept, and stops a second one being sold.
		if cs.Subscription == "" {
			s.log.Warn("billing: a paid checkout with no subscription", "org", a.org)
			return ErrCheckoutOpen
		}
		if kept, err := s.sync(ctx, string(cs.Subscription), a.customer, a.org); err != nil || !kept {
			s.log.Warn("billing: a paid checkout's subscription could not be kept", "org", a.org)
			return ErrCheckoutOpen
		}
		return nil
	}
	return ErrCheckoutOpen
}

func (s *Service) done(ctx context.Context, a attempt) error {
	_, err := s.db.ExecContext(ctx, `UPDATE billing_checkouts SET state = ? WHERE org = ? AND attempt = ?`, attemptDone, a.org, a.id)
	return err
}

// listPages is the most pages of a customer's checkouts read to find an attempt's; past it, the
// answer is unknown.
const listPages = 10

// sessionsOf are the checkout sessions Stripe made for an attempt, in any state: open, paid or expired.
// It reads every session of the attempt's customer made since the attempt was, or fails.
func (s *Service) sessionsOf(ctx context.Context, a attempt) ([]session, error) {
	since := a.expires - int64((CheckoutTTL + 5*time.Minute).Seconds()) // a little before the attempt was saved
	q := url.Values{"customer": {a.customer}, "created[gte]": {strconv.FormatInt(since, 10)}, "limit": {"100"}}
	var out []session
	for range listPages {
		var list struct {
			Data    []session `json:"data"`
			HasMore bool      `json:"has_more"`
		}
		if err := s.stripe.get(ctx, "/v1/checkout/sessions?"+q.Encode(), &list); err != nil {
			return nil, err
		}
		for _, cs := range list.Data {
			if string(cs.Customer) != a.customer {
				return nil, errors.New("stripe: another customer's checkout in the list")
			}
			if cs.Metadata["context_drop_attempt"] == a.id {
				out = append(out, cs)
			}
		}
		if !list.HasMore {
			return out, nil
		}
		if len(list.Data) == 0 {
			return nil, errors.New("stripe: an empty page with more after it")
		}
		q.Set("starting_after", list.Data[len(list.Data)-1].ID)
	}
	return nil, errors.New("stripe: more checkouts than are read")
}

// checkoutEnded is told by a webhook event that a checkout session was paid or expired. A paid one's
// subscription is kept first, so the org is never without both.
// checkoutPaid marks the attempt whose session was paid, while its subscription is not kept: nobody is
// sent to its page again, and another checkout first reads the session from Stripe, keeping its
// subscription if it can be by then.
func (s *Service) checkoutPaid(ctx context.Context, sessionID, attemptID string) error {
	if !strings.HasPrefix(sessionID, "cs_") || attemptID == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE billing_checkouts SET state = ?, session = ? WHERE attempt = ? AND state <> ?`,
		attemptPaid, sessionID, attemptID, attemptDone)
	return err
}

func (s *Service) checkoutEnded(ctx context.Context, sessionID, attemptID string) error {
	if sessionID == "" && attemptID == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE billing_checkouts SET state = ? WHERE (session = ? AND session <> '') OR (attempt = ? AND attempt <> '')`,
		attemptDone, sessionID, attemptID)
	return err
}

// ensureCustomer is org's Stripe customer, made the first time it is needed. Two owners at once can
// each make one; the first saved is the org's, and the other is never used.
func (s *Service) ensureCustomer(ctx context.Context, org string) (string, error) {
	if id, err := s.customer(ctx, org); !errors.Is(err, ErrNoCustomer) {
		return id, err
	}
	var made struct {
		ID string `json:"id"`
	}
	if err := s.stripe.post(ctx, "/v1/customers", form{"metadata[context_drop_org]": org, "description": "Context Drop org " + org}, &made); err != nil || !strings.HasPrefix(made.ID, "cus_") {
		s.log.Warn("billing: customer not made", "org", org, "err", err)
		return "", ErrStripe
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO billing_customers (org, customer, created) VALUES (?, ?, ?) ON CONFLICT (org) DO NOTHING`,
		org, made.ID, s.now().Unix()); err != nil {
		return "", err
	}
	return s.customer(ctx, org)
}

// nextMonth is the start of the calendar month (UTC) after t's.
func nextMonth(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, time.UTC)
}
