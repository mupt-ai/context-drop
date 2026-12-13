package billing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/billing/internal/db"
)

// Usage is billed by the second, on a Stripe meter, at the price's steps; each org also sets the most it
// will spend in a billing period, which Entitlement turns into the seconds it may use.

// DefaultLimitCents is the most an org spends in a billing period until an owner says otherwise, and
// MaxLimitCents the most an owner may set; past it is the operator's to agree.
const (
	DefaultLimitCents = 50_00
	MaxLimitCents     = 500_00
)

// PaymentGrace is how long a subscription whose payment failed still counts while Stripe retries it.
const PaymentGrace = 7 * 24 * time.Hour

// maxSeconds is the most seconds an entitlement says an org may use in a period: a price whose steps
// would allow more (a free last step) is held to it.
const maxSeconds = 31 * 24 * 3600 * 1000

// reportAge is how old usage can be and still be sent to Stripe, which takes meter events from the
// last 35 days.
const reportAge = 34 * 24 * time.Hour

// meterAge is how far back Stripe's meter takes events, and futureSkew how far ahead usage may be dated.
const (
	meterAge   = 35 * 24 * time.Hour
	futureSkew = 5 * time.Minute
)

// goneFor is how long Context Drop must have said an org is gone, on two looks, before its
// subscriptions are ended.
const goneFor = time.Hour

const usageSchema = `
CREATE TABLE IF NOT EXISTS billing_limits (
	org TEXT PRIMARY KEY,
	cents BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS billing_usage (
	id TEXT PRIMARY KEY,
	org TEXT NOT NULL,
	seconds BIGINT NOT NULL,
	at BIGINT NOT NULL,
	state TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS billing_usage_state ON billing_usage (state);
CREATE INDEX IF NOT EXISTS billing_usage_org ON billing_usage (org, at);
CREATE TABLE IF NOT EXISTS billing_gone (
	org TEXT PRIMARY KEY,
	since BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS billing_ending (
	org TEXT PRIMARY KEY,
	since BIGINT NOT NULL
)`

// Usage states.
const (
	usagePending  = "pending"  // not yet taken by Stripe
	usageReported = "reported" // Stripe took it
	usageFailed   = "failed"   // Stripe can't take it; an operator must look
)

var (
	// ErrBadUsage is usage that can't be: a bad ID, no seconds, or a time far off.
	ErrBadUsage = errors.New("not a usage record")
	// ErrUsageConflict is usage sent again under an ID it has already, with other figures.
	ErrUsageConflict = errors.New("that usage was recorded differently already")
	// ErrOrgThere is a deletion of an org Context Drop still has.
	ErrOrgThere = errors.New("the org is still there")
	// ErrBadLimit is a spending limit out of range.
	ErrBadLimit = fmt.Errorf("a limit is from 0 to %d cents", MaxLimitCents)
)

var usageID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// RecordUsage keeps seconds of sandbox time org used, ending at, under id: the same id again with the
// same figures is taken once, and with others refused. Stripe is told later, by ReportUsage.
func (s *Service) RecordUsage(ctx context.Context, org, id string, seconds int64, at time.Time) error {
	now := s.now()
	if !usageID.MatchString(id) || org == "" || seconds <= 0 || seconds > maxSeconds || at.After(now.Add(futureSkew)) || at.Before(now.Add(-reportAge)) {
		return ErrBadUsage
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO billing_usage (id, org, seconds, at, state) VALUES (?, ?, ?, ?, ?) ON CONFLICT (id) DO NOTHING`,
		id, org, seconds, at.Unix(), usagePending)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}
	var was string
	var wasSeconds, wasAt int64
	if err := s.db.QueryRowContext(ctx, `SELECT org, seconds, at FROM billing_usage WHERE id = ?`, id).Scan(&was, &wasSeconds, &wasAt); err != nil {
		return err
	}
	if was != org || wasSeconds != seconds || wasAt != at.Unix() {
		return ErrUsageConflict
	}
	return nil
}

// ReportUsage sends Stripe's meter the usage it has not taken yet, and returns how many it took. Each is
// sent under its own ID, as the meter event's identifier and the request's idempotency key, so a send
// whose answer was lost is counted once.
func (s *Service) ReportUsage(ctx context.Context) (int, error) {
	if s.meterEvent == "" {
		return 0, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT u.id, u.org, u.seconds, u.at, COALESCE(c.customer, '')
		FROM billing_usage u LEFT JOIN billing_customers c ON c.org = u.org WHERE u.state = ? ORDER BY u.at LIMIT 500`, usagePending)
	if err != nil {
		return 0, err
	}
	type pending struct {
		id, org, customer string
		seconds, at       int64
	}
	var list []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.id, &p.org, &p.seconds, &p.at, &p.customer); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, p)
	}
	rows.Close()
	sent := 0
	for _, p := range list {
		state := usageReported
		switch {
		case p.customer == "":
			s.log.Error("billing: usage of an org with no billing account; not billed", "org", p.org, "usage", p.id, "seconds", p.seconds)
			state = usageFailed
		case time.Unix(p.at, 0).Before(s.now().Add(-reportAge)):
			s.log.Error("billing: usage too old for Stripe's meter; not billed", "org", p.org, "usage", p.id, "seconds", p.seconds)
			state = usageFailed
		default:
			var out struct {
				Identifier string `json:"identifier"`
			}
			err := s.stripe.postKeyed(ctx, "/v1/billing/meter_events", "cdrop-usage-"+p.id, form{
				"event_name":                  s.meterEvent,
				"identifier":                  p.id,
				"timestamp":                   strconv.FormatInt(p.at, 10),
				"payload[stripe_customer_id]": p.customer,
				"payload[value]":              strconv.FormatInt(p.seconds, 10),
			}, &out)
			var se *stripeError
			switch {
			case err == nil:
			case errors.As(err, &se) && se.Status == 400 && strings.HasPrefix(se.Message, "An event already exists with identifier"):
				// Sent before, past the day an idempotency key lasts, and its answer lost: the meter has it.
			case errors.As(err, &se) && se.Status/100 == 4 && se.Status != 409 && se.Status != 429:
				s.log.Error("billing: Stripe refused usage; not billed", "org", p.org, "usage", p.id, "seconds", p.seconds, "err", err)
				state = usageFailed
			default:
				s.log.Warn("billing: usage not sent; sent again later", "usage", p.id, "err", err)
				continue
			}
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE billing_usage SET state = ? WHERE id = ? AND state = ?`, state, p.id, usagePending); err != nil {
			return sent, err
		}
		if state == usageReported {
			sent++
		}
	}
	return sent, nil
}

// Limit is the most org spends in a billing period, in cents.
func (s *Service) Limit(ctx context.Context, org string) (int64, error) {
	var cents int64
	err := s.db.QueryRowContext(ctx, `SELECT cents FROM billing_limits WHERE org = ?`, org).Scan(&cents)
	if db.NoRows(err) {
		return DefaultLimitCents, nil
	}
	return cents, err
}

// SetLimit sets the most org spends in a billing period, for one of its owners.
func (s *Service) SetLimit(ctx context.Context, org string, cents int64) error {
	if cents < 0 || cents > MaxLimitCents {
		return ErrBadLimit
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO billing_limits (org, cents) VALUES (?, ?) ON CONFLICT (org) DO UPDATE SET cents = ?`, org, cents, cents)
	return err
}

// used is the seconds org has used since from.
func (s *Service) used(ctx context.Context, org string, from int64) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(seconds), 0) FROM billing_usage WHERE org = ? AND at >= ?`, org, from).Scan(&n)
	return n, err
}

// validTiers reports what is wrong with a price's steps for this server: each has a cost per second
// and no flat fee, the bounds rise, and only the last has no end.
func validTiers(steps []tier) error {
	if len(steps) == 0 {
		return errors.New("no steps")
	}
	var last int64
	for i, t := range steps {
		if t.FlatAmount != nil && *t.FlatAmount != 0 {
			return errors.New("a step with a flat fee")
		}
		if r, ok := new(big.Rat).SetString(orZero(t.UnitAmountDecimal)); !ok || r.Sign() < 0 {
			return errors.New("a step without a cost")
		}
		switch {
		case t.UpTo == nil && i != len(steps)-1:
			return errors.New("an endless step before the last")
		case t.UpTo != nil && i == len(steps)-1:
			return errors.New("a last step that ends")
		case t.UpTo != nil && *t.UpTo <= last:
			return errors.New("steps that do not rise")
		case t.UpTo != nil:
			last = *t.UpTo
		}
	}
	return nil
}

func orZero(s string) string {
	if s == "" {
		return "0"
	}
	return s
}

// walk goes through the steps for seconds of use, or until cents run out when cents is not nil: it
// returns the seconds reached and what they cost, in cents.
func walk(steps []tier, seconds int64, cents *big.Rat) (int64, *big.Rat) {
	var done int64
	cost := new(big.Rat)
	for _, t := range steps {
		width := int64(maxSeconds)
		if t.UpTo != nil {
			width = min(*t.UpTo-done, int64(maxSeconds))
		}
		if seconds >= 0 {
			width = min(width, seconds-done)
		}
		if width <= 0 {
			break
		}
		rate, _ := new(big.Rat).SetString(orZero(t.UnitAmountDecimal))
		step := new(big.Rat).Mul(rate, new(big.Rat).SetInt64(width))
		if cents != nil && rate.Sign() > 0 {
			left := new(big.Rat).Sub(cents, cost)
			if step.Cmp(left) > 0 {
				// Only part of this step can be paid for.
				q := new(big.Rat).Quo(left, rate)
				afford := new(big.Int).Quo(q.Num(), q.Denom())
				done += afford.Int64()
				cost.Add(cost, new(big.Rat).Mul(rate, new(big.Rat).SetInt(afford)))
				return min(done, maxSeconds), cost
			}
		}
		done += width
		cost.Add(cost, step)
		if done >= maxSeconds {
			return maxSeconds, cost
		}
	}
	return done, cost
}

// capSeconds is how many seconds the steps give for cents.
func capSeconds(steps []tier, cents int64) int64 {
	n, _ := walk(steps, -1, new(big.Rat).SetInt64(cents))
	return n
}

// costCents is what seconds of use cost at the steps, rounded up to a cent.
func costCents(steps []tier, seconds int64) int64 {
	_, cost := walk(steps, seconds, nil)
	q, r := new(big.Int).QuoRem(cost.Num(), cost.Denom(), new(big.Int))
	if r.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	return q.Int64()
}

// freeSeconds is how many seconds the steps give for nothing.
func freeSeconds(steps []tier) int64 { return capSeconds(steps, 0) }

func tiersJSON(steps []tier) string {
	b, _ := json.Marshal(steps)
	return string(b)
}

func parseTiers(s string) []tier {
	var steps []tier
	if json.Unmarshal([]byte(s), &steps) != nil || validTiers(steps) != nil {
		return nil
	}
	return steps
}

// endOrphans ends, with a last invoice for what they used, the subscriptions of orgs Context Drop has
// said are gone on two looks at least goneFor apart. It catches a deletion whose OrgDeleted never came;
// the look twice is because nothing told it of the deletion, and an org wrongly missing once (a fault
// in Context Drop's answer) must not lose its subscription.
func (s *Service) endOrphans(ctx context.Context, orphans []string) {
	now := s.now()
	keep := map[string]bool{}
	for _, org := range orphans {
		keep[org] = true
		if _, err := s.db.ExecContext(ctx, `INSERT INTO billing_gone (org, since) VALUES (?, ?) ON CONFLICT (org) DO NOTHING`, org, now.Unix()); err != nil {
			s.log.Warn("billing: a gone org not noted", "org", org, "err", err)
		}
	}
	// An org that is back is not gone.
	rows, err := s.db.QueryContext(ctx, `SELECT org, since FROM billing_gone`)
	if err != nil {
		s.log.Warn("billing: gone orgs not read", "err", err)
		return
	}
	type gone struct {
		org   string
		since int64
	}
	var all []gone
	for rows.Next() {
		var g gone
		if rows.Scan(&g.org, &g.since) == nil {
			all = append(all, g)
		}
	}
	rows.Close()
	var due []string
	for _, g := range all {
		switch {
		case !keep[g.org]:
			_, _ = s.db.ExecContext(ctx, `DELETE FROM billing_gone WHERE org = ?`, g.org)
		case now.Sub(time.Unix(g.since, 0)) >= goneFor:
			due = append(due, g.org)
		}
	}
	for _, org := range due {
		if err := s.ending(ctx, org); err != nil {
			s.log.Warn("billing: a gone org not set to end", "org", org, "err", err)
		}
	}
	s.EndOrgs(ctx)
}

// OrgDeleted is Context Drop saying org was deleted, as the operator agreed: its usage is sent and its
// subscriptions ended, each with a last invoice, as soon as Stripe's meter has counted all its usage
// (it counts what it takes a minute or two later, and an invoice made before then misses it). Context
// Drop is asked again first, so a message that is stale, or sent by mistake, ends nothing while the
// org is there. Once it is set to end, what is left is done every minute until it is, so a nil error
// does not mean it has ended yet.
func (s *Service) OrgDeleted(ctx context.Context, org string) error {
	if s.exists == nil {
		return ErrNotWired
	}
	there, err := s.exists(ctx, org)
	if err != nil {
		return err
	}
	if there {
		return ErrOrgThere
	}
	if err := s.ending(ctx, org); err != nil {
		return err
	}
	s.EndOrgs(ctx)
	return nil
}

// ending sets a gone org to end.
func (s *Service) ending(ctx context.Context, org string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO billing_ending (org, since) VALUES (?, ?) ON CONFLICT (org) DO NOTHING`, org, s.now().Unix())
	return err
}

// EndOrgs ends what it can of the orgs set to end, and leaves the rest for the next try.
func (s *Service) EndOrgs(ctx context.Context) {
	rows, err := s.db.QueryContext(ctx, `SELECT org FROM billing_ending ORDER BY since`)
	if err != nil {
		s.log.Warn("billing: orgs to end not read", "err", err)
		return
	}
	var orgs []string
	for rows.Next() {
		var org string
		if rows.Scan(&org) == nil {
			orgs = append(orgs, org)
		}
	}
	rows.Close()
	for _, org := range orgs {
		switch err := s.endOrg(ctx, org); {
		case err == nil:
			_, _ = s.db.ExecContext(ctx, `DELETE FROM billing_ending WHERE org = ?`, org)
			_, _ = s.db.ExecContext(ctx, `DELETE FROM billing_gone WHERE org = ?`, org)
		case errors.Is(err, errNotCounted):
			s.log.Debug("billing: a gone org waits for Stripe to count its usage", "org", org)
		default:
			s.log.Warn("billing: a gone org's subscriptions not ended yet", "org", org, "err", err)
		}
	}
}

// errNotCounted is usage Stripe took that its meter has yet to count: a last invoice made now would
// miss it.
var errNotCounted = errors.New("Stripe has yet to count usage it took")

// counted reports whether Stripe's meter has counted all the usage sent for x's customer that its meter
// may still take, so a last invoice made now has it. The usage sent and Stripe's count are summed over
// the same window: every moment Stripe still takes events for, through a little past now. The window
// does not follow x's period, so usage sent before the period turned still has to be counted.
func (s *Service) counted(ctx context.Context, x sub) (bool, error) {
	now := s.now().Unix()
	start := (now - int64(meterAge/time.Second)) / 60 * 60
	end := (now+int64(futureSkew/time.Second))/60*60 + 60
	var sent int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(seconds), 0) FROM billing_usage WHERE org = ? AND state = ? AND at >= ? AND at < ?`,
		x.org, usageReported, start, end).Scan(&sent); err != nil {
		return false, err
	}
	if sent == 0 {
		return true, nil
	}
	var live subscription
	if err := s.stripe.get(ctx, "/v1/subscriptions/"+url.PathEscape(x.id), &live); err != nil {
		return false, err
	}
	if len(live.Items.Data) != 1 || live.Items.Data[0].Price.Recurring == nil || live.Items.Data[0].Price.Recurring.Meter == "" {
		return false, errors.New("the subscription is not on a meter")
	}
	q := url.Values{"customer": {x.customer}, "start_time": {strconv.FormatInt(start, 10)}, "end_time": {strconv.FormatInt(end, 10)}}
	var sums struct {
		Data []struct {
			AggregatedValue float64 `json:"aggregated_value"`
		} `json:"data"`
	}
	if err := s.stripe.get(ctx, "/v1/billing/meters/"+url.PathEscape(live.Items.Data[0].Price.Recurring.Meter)+"/event_summaries?"+q.Encode(), &sums); err != nil {
		return false, err
	}
	var total float64
	for _, d := range sums.Data {
		total += d.AggregatedValue
	}
	return int64(total) >= sent, nil
}

// endOrg sends org's usage to Stripe and ends its subscriptions that have not ended, with a last
// invoice for what it used. It fails, to be tried again, while any of that can't be done.
func (s *Service) endOrg(ctx context.Context, org string) error {
	if _, err := s.ReportUsage(ctx); err != nil {
		return err
	}
	var unsent int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM billing_usage WHERE org = ? AND state = ?`, org, usagePending).Scan(&unsent); err != nil {
		return err
	}
	if unsent > 0 {
		return ErrUsageUnsent // the last invoice would miss it
	}
	subs, err := s.subs(ctx, org)
	if err != nil {
		return err
	}
	var failed error
	for _, x := range subs {
		if ended[x.status] {
			continue
		}
		switch ok, err := s.counted(ctx, x); {
		case err != nil:
			s.log.Warn("billing: whether Stripe counted a gone org's usage not read", "org", org, "subscription", x.id, "err", err)
			failed = ErrStripe
			continue
		case !ok:
			failed = errNotCounted
			continue
		}
		var out subscription
		err := s.stripe.del(ctx, "/v1/subscriptions/"+url.PathEscape(x.id), form{"invoice_now": "true", "prorate": "false"}, &out)
		if err != nil && !notFound(err) {
			s.log.Error("billing: a deleted org's subscription could not be ended", "org", org, "subscription", x.id, "err", err)
			failed = ErrStripe
			continue
		}
		s.log.Warn("billing: ended the subscription of a deleted org, with a last invoice", "org", org, "subscription", x.id)
		if _, err := s.sync(ctx, x.id, x.customer, ""); err != nil {
			s.log.Warn("billing: an ended subscription not read again", "subscription", x.id, "err", err)
		}
	}
	return failed
}
