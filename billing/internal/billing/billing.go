// Package billing lets an org's owners pay through Stripe, and says whether an org has paid.
//
// The billing service is configured with a Stripe secret key, the signing secret of the webhook Stripe
// delivers to, the prices orgs may buy, each under a plan name, and the Stripe meter they are billed on.
// Every price is billed by the second of sandbox time an org uses, in graduated steps (some free, then a
// cost a second), at the end of each billing period. Nothing here spends or lets anyone spend:
// Entitlement says whether an org is paid up and how many seconds its spending limit buys, for whatever
// enforces limits to read; RecordUsage takes what was used, and ReportUsage sends it to Stripe's meter.
//
// What an org has paid for is learned only from Stripe itself, never from the browser: a webhook
// event, checked against its signature, names a subscription, and the subscription is then read from
// Stripe's API, so an event that arrives late or twice can only bring the record up to date. A
// subscription counts for an org only through the customer this service made for it, and only while it
// is active on one of the configured prices. Orgs are named by their keys (see identity.Org), which
// this package treats as opaque.
package billing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/billing/internal/db"
)

// Entitlement is what an org has paid for, as Stripe last said.
type Entitlement struct {
	// Active is set while the org has a subscription Stripe says is active, on a configured price, whose
	// paid period has not lapsed (past Grace) without word of a renewal.
	Active bool `json:"active"`
	// Plan is the configured name of the price it pays, never a Stripe ID; empty when not Active.
	Plan string `json:"plan,omitempty"`
	// Until is the end of the current billing period; zero when not Active.
	Until time.Time `json:"until,omitzero"`
	// From is the start of the current billing period, and SandboxSeconds the most sandbox time the org
	// may use in it: what its price gives free, and what its spending limit buys. Zero when not Active.
	From           time.Time `json:"from,omitzero"`
	SandboxSeconds int64     `json:"sandbox_seconds"`
}

// Entitlements says what orgs have paid for. An error means the answer is unknown: fail closed.
type Entitlements interface {
	Entitlement(ctx context.Context, org string) (Entitlement, error)
}

// Static is a fixed set of entitlements, for tests of what reads them.
type Static map[string]Entitlement

// Entitlement is what s has for org, or nothing.
func (s Static) Entitlement(_ context.Context, org string) (Entitlement, error) { return s[org], nil }

// Grace is how long past the end of a paid period a subscription still counts without word of its
// renewal: Stripe renews it at that moment, and its webhook can be late. Past it, the org has not paid.
const Grace = 24 * time.Hour

// Config is what the server's operator configures.
type Config struct {
	// SecretKey is a Stripe secret or restricted key (sk_… or rk_…). It is sent to Stripe and nowhere else.
	SecretKey string
	// WebhookSecret verifies the events Stripe delivers (whsec_…).
	WebhookSecret string
	// Prices are the prices orgs may buy, by plan name (sandbox: price_…), each billed by usage on the
	// meter MeterEvent names. A subscription on any other price does not count.
	Prices map[string]string
	// Fees are flat monthly prices (team: price_…) that a plan's subscription pays besides its usage, one
	// of each, by plan. A subscription to a plan with a fee that does not pay it does not count. A plan
	// with none is billed by usage alone.
	Fees map[string]string
	// MeterEvent is the event name of the Stripe meter usage is sent to (sandbox_seconds). Empty sends
	// nothing, as in tests of what does not report.
	MeterEvent string
	// AutomaticTax has Stripe Tax work out and charge tax at checkout and on every invoice, from the
	// address the payer gives. The Stripe account must have Stripe Tax set up.
	AutomaticTax bool
	// API is Stripe's API origin; empty is https://api.stripe.com. Tests point it at a fake.
	API string
	// HTTP makes the calls to Stripe; nil is a client with a 20 second timeout.
	HTTP *http.Client
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Log is where what happens is logged; nil discards it.
	Log *slog.Logger
	// OrgExists says whether an org is still there, as Context Drop knows it, by its key (see
	// identity.Org): a checkout is started only for one that is, and a subscription whose org is gone is
	// reported. Nil is not knowing: every checkout is refused.
	OrgExists func(ctx context.Context, org string) (bool, error)
}

var (
	planName   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	meterEvent = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)
)

// check reports what is wrong with a configuration, never saying what its secrets are.
func (c Config) check() error {
	switch {
	case !hasPrefix(c.SecretKey, "sk_live_", "sk_test_", "rk_live_", "rk_test_"):
		return errors.New("the Stripe secret key is not a secret or restricted key (sk_live_, sk_test_, rk_live_ or rk_test_)")
	case !strings.HasPrefix(c.WebhookSecret, "whsec_"):
		return errors.New("the Stripe webhook secret is not a signing secret (whsec_)")
	case len(c.Prices) == 0:
		return errors.New("no Stripe prices are configured for orgs to buy")
	case c.MeterEvent != "" && !meterEvent.MatchString(c.MeterEvent):
		return fmt.Errorf("%q is not a Stripe meter's event name", c.MeterEvent)
	}
	seen := map[string]string{}
	for plan, price := range c.Prices {
		if !planName.MatchString(plan) {
			return fmt.Errorf("plan name %q is not 1-32 lowercase letters, digits and dashes", plan)
		}
		if !strings.HasPrefix(price, "price_") || strings.ContainsAny(price, " ,=/?&#") {
			return fmt.Errorf("plan %s: %q is not a Stripe price ID (price_…)", plan, price)
		}
		if other, ok := seen[price]; ok {
			return fmt.Errorf("plans %s and %s name the same price", other, plan)
		}
		seen[price] = plan
	}
	for plan, fee := range c.Fees {
		if _, ok := c.Prices[plan]; !ok {
			return fmt.Errorf("fee %s is for plan %s, which has no price", fee, plan)
		}
		if !strings.HasPrefix(fee, "price_") || strings.ContainsAny(fee, " ,=/?&#+") {
			return fmt.Errorf("plan %s: fee %q is not a Stripe price ID (price_…)", plan, fee)
		}
		if other, ok := seen[fee]; ok {
			return fmt.Errorf("plans %s and %s name the same price", other, plan)
		}
		seen[fee] = plan
	}
	return nil
}

func hasPrefix(s string, prefixes ...string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// ParsePrices reads the prices orgs may buy, as plan=price_… pairs separated by commas, and the flat
// monthly fee of each plan that has one, after its usage price: plan=price_…+price_….
func ParsePrices(s string) (prices, fees map[string]string, err error) {
	prices, fees = map[string]string{}, map[string]string{}
	for pair := range strings.SplitSeq(s, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		plan, price, ok := strings.Cut(pair, "=")
		price, fee, hasFee := strings.Cut(price, "+")
		plan, price, fee = strings.TrimSpace(plan), strings.TrimSpace(price), strings.TrimSpace(fee)
		if !ok || plan == "" || price == "" || hasFee && fee == "" {
			return nil, nil, fmt.Errorf("%q is not plan=price_… or plan=price_…+price_…", pair)
		}
		if _, dup := prices[plan]; dup {
			return nil, nil, fmt.Errorf("plan %s is named twice", plan)
		}
		prices[plan] = price
		if hasFee {
			fees[plan] = fee
		}
	}
	return prices, fees, nil
}

// Service is billing on a server: the orgs' Stripe customers and subscriptions, kept in the server's
// database.
type Service struct {
	db         *db.DB
	stripe     *stripe
	prices     map[string]string // plan → price
	plans      map[string]string // price → plan
	fees       map[string]string // plan → its flat monthly price, if it has one
	live       bool              // the key is a live one; events must be too
	meterEvent string
	tax        bool
	exists     func(ctx context.Context, org string) (bool, error)
	secret     []byte
	now        func() time.Time
	log        *slog.Logger
}

const schema = `
CREATE TABLE IF NOT EXISTS billing_customers (
	org TEXT PRIMARY KEY,
	customer TEXT NOT NULL UNIQUE,
	created BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS billing_subscriptions (
	subscription TEXT PRIMARY KEY,
	org TEXT NOT NULL,
	customer TEXT NOT NULL,
	status TEXT NOT NULL,
	price TEXT NOT NULL,
	period_start BIGINT NOT NULL,
	period_end BIGINT NOT NULL,
	cancel_at_period_end INTEGER NOT NULL,
	past_due_since BIGINT NOT NULL,
	tiers TEXT NOT NULL,
	fee TEXT NOT NULL,
	fee_cents BIGINT NOT NULL,
	seq BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS billing_reads (
	id INTEGER PRIMARY KEY,
	n BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS billing_subscriptions_org ON billing_subscriptions (org);
CREATE TABLE IF NOT EXISTS billing_events (
	id TEXT PRIMARY KEY,
	received BIGINT NOT NULL
)`

// New makes billing from the operator's configuration, keeping its records in d.
func New(d *db.DB, c Config) (*Service, error) {
	if err := c.check(); err != nil {
		return nil, err
	}
	if err := d.Migrate(schema + ";" + checkoutSchema + ";" + usageSchema); err != nil {
		return nil, err
	}
	s := &Service{db: d, prices: map[string]string{}, plans: map[string]string{}, fees: map[string]string{}, secret: []byte(c.WebhookSecret),
		live: hasPrefix(c.SecretKey, "sk_live_", "rk_live_"), now: c.Now, log: c.Log, exists: c.OrgExists, meterEvent: c.MeterEvent, tax: c.AutomaticTax}
	for plan, price := range c.Prices {
		s.prices[plan], s.plans[price] = price, plan
	}
	for plan, fee := range c.Fees {
		s.fees[plan] = fee
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	s.stripe = newStripe(c.API, c.SecretKey, c.HTTP)
	return s, nil
}

// Plans are the plan names orgs may buy, sorted.
func (s *Service) Plans() []string {
	out := make([]string, 0, len(s.prices))
	for plan := range s.prices {
		out = append(out, plan)
	}
	slices.Sort(out)
	return out
}

// sub is a subscription as this server keeps it.
type sub struct {
	id, org, customer, status, price string
	periodStart, periodEnd           int64
	cancelAtEnd                      bool
	pastDueSince                     int64
	tiers                            []tier
	fee                              string // the flat monthly price it pays besides usage, if any
	feeCents                         int64
	seq                              int64
}

// paid reports whether a subscription counts for its org at now, and the plan it pays: while it is
// active, or a payment of it has failed for less than PaymentGrace while Stripe tries again. It must pay
// its plan's fee, if the plan has one, and no other.
func (s *Service) paid(x sub, now time.Time) (string, bool) {
	plan, ok := s.plans[x.price]
	if !ok || x.tiers == nil || x.fee != s.fees[plan] {
		return "", false
	}
	switch {
	case x.status == "active":
	case x.status == "past_due" && x.pastDueSince > 0 && now.Before(time.Unix(x.pastDueSince, 0).Add(PaymentGrace)):
	default:
		return "", false
	}
	return plan, now.Before(time.Unix(x.periodEnd, 0).Add(Grace))
}

// Entitlement is what org has paid for. It reads only this server's records, never Stripe.
func (s *Service) Entitlement(ctx context.Context, org string) (Entitlement, error) {
	subs, err := s.subs(ctx, org)
	if err != nil {
		return Entitlement{}, err
	}
	var e Entitlement
	var steps []tier
	var fee int64
	now := s.now()
	for _, x := range subs {
		if plan, ok := s.paid(x, now); ok && (!e.Active || time.Unix(x.periodEnd, 0).After(e.Until)) {
			e = Entitlement{Active: true, Plan: plan, Until: time.Unix(x.periodEnd, 0).UTC(), From: time.Unix(x.periodStart, 0).UTC()}
			steps, fee = x.tiers, x.feeCents
		}
	}
	if e.Active {
		limit, err := s.Limit(ctx, org)
		if err != nil {
			return Entitlement{}, err
		}
		// The limit is the whole bill, so the fee comes out of it first. The time the fee includes is the
		// org's whatever the limit.
		e.SandboxSeconds = capSeconds(steps, max(0, limit-fee))
	}
	return e, nil
}

func (s *Service) subs(ctx context.Context, org string) ([]sub, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT subscription, org, customer, status, price, period_start, period_end, cancel_at_period_end,
		past_due_since, tiers, fee, fee_cents, seq FROM billing_subscriptions WHERE org = ? ORDER BY subscription`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sub
	for rows.Next() {
		var x sub
		var cancel int
		var tiers string
		if err := rows.Scan(&x.id, &x.org, &x.customer, &x.status, &x.price, &x.periodStart, &x.periodEnd, &cancel, &x.pastDueSince, &tiers, &x.fee, &x.feeCents, &x.seq); err != nil {
			return nil, err
		}
		x.cancelAtEnd = cancel != 0
		x.tiers = parseTiers(tiers)
		out = append(out, x)
	}
	return out, rows.Err()
}

// ended are the statuses a subscription does not come back from: one that ended charges nothing more.
var ended = map[string]bool{"canceled": true, "incomplete_expired": true}

// Status is what an org's people see of its billing.
type Status struct {
	Prepaid           *Spending `json:"prepaid,omitempty"`
	InferenceComputer bool      `json:"inference_computer,omitempty"`
	InferenceBalance  *int64    `json:"inference_microusd,omitempty"`
	InferenceReady    bool      `json:"inference_ready,omitempty"`
	Entitlement
	// Subscribed is set while the org has a subscription that has not ended, paid up or not: a new one
	// can't be bought, and the portal is where it is changed.
	Subscribed bool `json:"subscribed"`
	// State is the latest such subscription's Stripe status (active, past_due, …), and CancelAtEnd
	// whether it ends with its period.
	State       string `json:"state,omitempty"`
	CancelAtEnd bool   `json:"cancel_at_period_end,omitempty"`
	// CheckoutPlan is the plan of a checkout an owner started that can still be paid.
	CheckoutPlan string `json:"checkout_plan,omitempty"`
	// Customer is set once the org has a billing account, which the portal opens.
	Customer bool     `json:"customer"`
	Plans    []string `json:"plans"`
	// LimitCents is the most the org spends in a billing period, its fee included, and MaxLimitCents the
	// most an owner may set it to.
	LimitCents    int64 `json:"limit_cents"`
	MaxLimitCents int64 `json:"max_limit_cents"`
	// FeeCents is the plan's flat monthly fee. UsedSeconds is the sandbox time used this billing period,
	// as this service has it; FreeSeconds what the plan includes; CostCents what the used time costs past
	// that so far, an estimate until Stripe's invoice.
	FeeCents    int64 `json:"fee_cents"`
	UsedSeconds int64 `json:"used_seconds"`
	FreeSeconds int64 `json:"free_seconds"`
	CostCents   int64 `json:"cost_cents"`
}

// Status is org's billing, from this server's records.
func (s *Service) Status(ctx context.Context, org string) (Status, error) {
	st := Status{Plans: s.Plans()}
	var err error
	if st.Entitlement, err = s.Entitlement(ctx, org); err != nil {
		return Status{}, err
	}
	subs, err := s.subs(ctx, org)
	if err != nil {
		return Status{}, err
	}
	var latest int64 = -1
	var cur sub
	for _, x := range subs {
		if !ended[x.status] && x.periodEnd > latest {
			st.Subscribed, st.State, st.CancelAtEnd, latest, cur = true, x.status, x.cancelAtEnd, x.periodEnd, x
		}
	}
	if st.LimitCents, err = s.Limit(ctx, org); err != nil {
		return Status{}, err
	}
	st.MaxLimitCents = MaxLimitCents
	if st.Subscribed && cur.tiers != nil {
		if st.UsedSeconds, err = s.used(ctx, org, cur.periodStart); err != nil {
			return Status{}, err
		}
		st.FeeCents, st.FreeSeconds, st.CostCents = cur.feeCents, freeSeconds(cur.tiers), costCents(cur.tiers, st.UsedSeconds)
	}
	a, found, err := s.attemptOf(ctx, org)
	if err != nil {
		return Status{}, err
	}
	if found && (a.state == attemptOpen || a.state == attemptCreating) && s.now().Before(time.Unix(a.expires, 0)) {
		st.CheckoutPlan = a.plan
	}
	if _, err := s.customer(ctx, org); err == nil {
		st.Customer = true
	} else if !errors.Is(err, ErrNoCustomer) {
		return Status{}, err
	}
	return st, nil
}

// Why an owner's request is refused.
var (
	ErrUnknownPlan = errors.New("that is not a plan this server offers")
	ErrSubscribed  = errors.New("the org has a subscription already; change it in the billing portal")
	ErrNoCustomer  = errors.New("the org has no billing account yet")
	// ErrStripe is Stripe failing or refusing; what it said is logged, not shown.
	ErrStripe = errors.New("Stripe could not do that just now; try again")
	// ErrNotWired is a server that has not been told how to know orgs and their owners: it refuses.
	ErrNotWired = errors.New("billing is not connected to Context Drop's orgs")
	// ErrUsageUnsent is an org whose usage Stripe has not taken yet: forgetting it would not bill it.
	ErrUsageUnsent = errors.New("the org has usage not yet sent to Stripe")
	// ErrLiveSubscription is an org that can't be deleted while it pays for a subscription.
	ErrLiveSubscription = errors.New("the org has a subscription that has not ended; cancel it in the billing portal first")
)

func (s *Service) customer(ctx context.Context, org string) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT customer FROM billing_customers WHERE org = ?`, org).Scan(&id)
	if db.NoRows(err) {
		return "", ErrNoCustomer
	}
	return id, err
}

// orgOf is the org a customer this server made belongs to.
func (s *Service) orgOf(ctx context.Context, customer string) (string, bool, error) {
	var org string
	err := s.db.QueryRowContext(ctx, `SELECT org FROM billing_customers WHERE customer = ?`, customer).Scan(&org)
	if db.NoRows(err) {
		return "", false, nil
	}
	return org, err == nil, err
}

// Portal returns the Stripe page where org's owner manages its subscription, payment method and
// invoices, which sends them back to back.
func (s *Service) Portal(ctx context.Context, org, back string) (string, error) {
	customer, err := s.customer(ctx, org)
	if err != nil {
		return "", err
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := s.stripe.post(ctx, "/v1/billing_portal/sessions", form{"customer": customer, "return_url": back}, &out); err != nil || !strings.HasPrefix(out.URL, "https://") {
		s.log.Warn("billing: portal not opened", "org", org, "err", err)
		return "", ErrStripe
	}
	return out.URL, nil
}

// MayDelete refuses to let an org go while it has a subscription that has not ended, since the org's
// records would go and the subscription would go on charging, or a checkout that could still be paid.
// A checkout it has is ended first, and the org kept when that can't be confirmed.
func (s *Service) MayDelete(ctx context.Context, org string) error {
	subs, err := s.subs(ctx, org)
	if err != nil {
		return err
	}
	for _, x := range subs {
		if !ended[x.status] {
			return ErrLiveSubscription
		}
	}
	a, found, err := s.attemptOf(ctx, org)
	if err != nil || !found || a.state == attemptDone {
		return err
	}
	if err := s.settle(ctx, a); err != nil {
		return err
	}
	return s.MayDelete(ctx, org) // the checkout may have been paid
}

// Forget forgets org's customer, subscriptions and checkouts, once the org is gone, so an org that
// takes its key later starts with none. It refuses, in the transaction that forgets them, while a
// subscription has not ended or a checkout is open.
func (s *Service) Forget(ctx context.Context, org string) error {
	return s.db.InTx(ctx, func(tx *db.Tx) error {
		var live, open int
		if err := tx.QueryRow(`SELECT count(*) FROM billing_subscriptions WHERE org = ? AND status NOT IN ('canceled', 'incomplete_expired')`, org).Scan(&live); err != nil {
			return err
		}
		if live > 0 {
			return ErrLiveSubscription
		}
		if err := tx.QueryRow(`SELECT count(*) FROM billing_checkouts WHERE org = ? AND state <> ?`, org, attemptDone).Scan(&open); err != nil {
			return err
		}
		if open > 0 {
			return ErrCheckoutOpen // one was started since MayDelete
		}
		var unsent int
		if err := tx.QueryRow(`SELECT count(*) FROM billing_usage WHERE org = ? AND state = ?`, org, usagePending).Scan(&unsent); err != nil {
			return err
		}
		if unsent > 0 {
			return ErrUsageUnsent
		}
		for _, table := range []string{"billing_checkouts", "billing_subscriptions", "billing_customers", "billing_limits", "billing_usage", "billing_gone", "billing_ending"} {
			if _, err := tx.Exec(`DELETE FROM `+table+` WHERE org = ?`, org); err != nil {
				return err
			}
		}
		return nil
	})
}

// Orphans are the orgs with a subscription that has not ended whose org Context Drop no longer has.
// Reconcile ends their subscriptions, with a last invoice, once they have been gone a while.
func (s *Service) Orphans(ctx context.Context) ([]string, error) {
	if s.exists == nil {
		return nil, ErrNotWired
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT org FROM billing_subscriptions WHERE status NOT IN ('canceled', 'incomplete_expired') ORDER BY org`)
	if err != nil {
		return nil, err
	}
	var orgs []string
	for rows.Next() {
		var org string
		if err := rows.Scan(&org); err != nil {
			rows.Close()
			return nil, err
		}
		orgs = append(orgs, org)
	}
	rows.Close()
	var out []string
	for _, org := range orgs {
		ok, err := s.exists(ctx, org)
		if err != nil {
			return nil, err
		}
		if !ok {
			out = append(out, org)
		}
	}
	return out, nil
}

// Run keeps subscriptions up to date for as long as ctx lasts, in case Stripe's webhook never came:
// every hour it reads again, from Stripe, each subscription that has not ended whose period has, and
// reports subscriptions whose org is gone.
func (s *Service) Run(ctx context.Context) {
	hourly := time.NewTicker(time.Hour)
	defer hourly.Stop()
	often := time.NewTicker(time.Minute)
	defer often.Stop()
	s.Reconcile(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-hourly.C:
			s.Reconcile(ctx)
		case <-often.C:
			if _, err := s.ReportUsage(ctx); err != nil {
				s.log.Warn("billing: usage not sent", "err", err)
			}
			s.EndOrgs(ctx)
		}
	}
}

// Reconcile reads again, from Stripe, each subscription that has not ended whose period has, and ends,
// with a last invoice, the subscriptions of orgs that have been gone a while.
func (s *Service) Reconcile(ctx context.Context) {
	rows, err := s.db.QueryContext(ctx, `SELECT subscription, customer FROM billing_subscriptions
		WHERE status NOT IN ('canceled', 'incomplete_expired') AND period_end < ?`, s.now().Unix())
	if err != nil {
		s.log.Warn("billing: reconcile", "err", err)
		return
	}
	type due struct{ id, customer string }
	var list []due
	for rows.Next() {
		var d due
		if err := rows.Scan(&d.id, &d.customer); err == nil {
			list = append(list, d)
		}
	}
	rows.Close()
	for _, d := range list {
		if _, err := s.sync(ctx, d.id, d.customer, ""); err != nil {
			s.log.Warn("billing: reconcile", "subscription", d.id, "err", err)
		}
	}
	if orphans, err := s.Orphans(ctx); err != nil {
		s.log.Warn("billing: orgs could not be checked", "err", err)
	} else {
		if len(orphans) > 0 {
			s.log.Error("billing: subscriptions are still charging orgs that are gone", "orgs", orphans)
		}
		s.endOrphans(ctx, orphans)
	}
}
