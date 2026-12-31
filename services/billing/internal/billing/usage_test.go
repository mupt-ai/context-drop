package billing

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/billing/internal/billing/stripetest"
)

// steps are the fake's prices': 100 hours included, then $0.20 an hour, by the second.
func steps() []tier {
	free := int64(stripetest.FreeSeconds)
	return []tier{{UpTo: &free, UnitAmountDecimal: "0"}, {UnitAmountDecimal: stripetest.CentsPerSecond}}
}

func TestALimitBuysSecondsAtThePricesSteps(t *testing.T) {
	for _, c := range []struct {
		cents, seconds int64
	}{
		{0, 360000},                  // the included hours only
		{20, 360000 + 3600},          // an hour more
		{DefaultLimitCents, 1260000}, // $50: 350 hours in all
		{MaxLimitCents, 360000 + 9000000},
	} {
		if got := capSeconds(steps(), c.cents); got != c.seconds {
			t.Fatalf("%d cents buys %d seconds, want %d", c.cents, got, c.seconds)
		}
	}
	for _, c := range []struct {
		seconds, cents int64
	}{
		{0, 0}, {360000, 0}, {360001, 1}, {360000 + 3600, 20}, {1260000, DefaultLimitCents},
	} {
		if got := costCents(steps(), c.seconds); got != c.cents {
			t.Fatalf("%d seconds cost %d cents, want %d", c.seconds, got, c.cents)
		}
	}
	// A price free without end is held to a most, not unlimited.
	if got := capSeconds([]tier{{UnitAmountDecimal: "0"}}, 0); got != maxSeconds {
		t.Fatalf("a free price gives %d", got)
	}
}

func TestAnOrgsLimitSetsTheSecondsItMayUse(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.paid("acme", "sub_1", "price_team")
	// The $50 limit is the whole bill: $20 of it is the fee, and $30 buys 150 hours past the 100 included.
	e := r.entitled("acme")
	if e.SandboxSeconds != 900000 || e.From.IsZero() || !e.From.Before(e.Until) {
		t.Fatalf("by default: %+v", e)
	}
	// A limit under the fee still has the included hours.
	if err := r.s.SetLimit(ctx, "acme", 1000); err != nil {
		t.Fatal(err)
	}
	if e := r.entitled("acme"); e.SandboxSeconds != stripetest.FreeSeconds {
		t.Fatalf("with a limit under the fee: %+v", e)
	}
	if err := r.s.SetLimit(ctx, "acme", 0); err != nil {
		t.Fatal(err)
	}
	if e := r.entitled("acme"); e.SandboxSeconds != stripetest.FreeSeconds {
		t.Fatalf("with no spending: %+v", e)
	}
	for _, bad := range []int64{-1, MaxLimitCents + 1} {
		if err := r.s.SetLimit(ctx, "acme", bad); !errors.Is(err, ErrBadLimit) {
			t.Fatalf("limit %d: %v", bad, err)
		}
	}
	if e := r.entitled("globex"); e.Active || e.SandboxSeconds != 0 {
		t.Fatalf("an org that has not paid may use: %+v", e)
	}
}

func TestUsageIsTakenOnceAndChecked(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	now := r.clock.now()
	if err := r.s.RecordUsage(ctx, "acme", "hold_1", 90, now); err != nil {
		t.Fatal(err)
	}
	if err := r.s.RecordUsage(ctx, "acme", "hold_1", 90, now); err != nil {
		t.Fatalf("the same again: %v", err)
	}
	if err := r.s.RecordUsage(ctx, "acme", "hold_1", 91, now); !errors.Is(err, ErrUsageConflict) {
		t.Fatalf("other figures under the same ID: %v", err)
	}
	if err := r.s.RecordUsage(ctx, "globex", "hold_1", 90, now); !errors.Is(err, ErrUsageConflict) {
		t.Fatalf("another org under the same ID: %v", err)
	}
	for name, c := range map[string]struct {
		id      string
		seconds int64
		at      time.Time
	}{
		"no seconds":    {"hold_2", 0, now},
		"a bad ID":      {"hold 2/../", 5, now},
		"in the future": {"hold_3", 5, now.Add(time.Hour)},
		"too old":       {"hold_4", 5, now.Add(-40 * 24 * time.Hour)},
	} {
		if err := r.s.RecordUsage(ctx, "acme", c.id, c.seconds, c.at); !errors.Is(err, ErrBadUsage) {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestUsageIsSentToStripesMeterOnce(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.paid("acme", "sub_1", "price_team")
	cus, _ := r.s.customer(ctx, "acme")
	at := r.clock.now()
	for i, n := range []int64{600, 1200} {
		if err := r.s.RecordUsage(ctx, "acme", "hold_"+string(rune('a'+i)), n, at); err != nil {
			t.Fatal(err)
		}
	}
	// The first send's answer is lost, and the second fails: both are sent again, and counted once.
	r.stripe.Lose(1)
	if n, err := r.s.ReportUsage(ctx); err != nil || n != 1 {
		t.Fatalf("with a lost answer: %d %v", n, err)
	}
	if n, err := r.s.ReportUsage(ctx); err != nil || n != 1 {
		t.Fatalf("again: %d %v", n, err)
	}
	if n, _ := r.s.ReportUsage(ctx); n != 0 {
		t.Fatalf("sent again once taken: %d", n)
	}
	// A send whose answer was lost and is sent again after its idempotency key is gone: Stripe refuses
	// the identifier it has, which is taken as sent.
	if err := r.s.RecordUsage(ctx, "acme", "hold_late", 30, at); err != nil {
		t.Fatal(err)
	}
	r.stripe.Lose(1)
	r.s.ReportUsage(ctx)
	r.stripe.ForgetKeys()
	if n, err := r.s.ReportUsage(ctx); err != nil || n != 1 {
		t.Fatalf("sent again past its key: %d %v", n, err)
	}
	if strings.Contains(r.logs.String(), "Stripe refused usage") {
		t.Fatal("usage the meter has was set aside as refused")
	}
	got := r.stripe.MeterEvents()
	if len(got) != 3 {
		t.Fatalf("meter events: %+v", got)
	}
	for i, e := range got[:2] {
		if e.Name != "sandbox_seconds" || e.Customer != cus || e.Timestamp != at.Unix() || e.Identifier != "hold_"+string(rune('a'+i)) {
			t.Fatalf("meter event %d: %+v", i, e)
		}
	}
	if got[0].Value+got[1].Value != 1800 {
		t.Fatalf("seconds sent: %+v", got)
	}
	for _, c := range r.stripe.Posts("/v1/billing/meter_events") {
		if c.Header.Get("Idempotency-Key") != "cdrop-usage-"+c.Form["identifier"] {
			t.Fatalf("usage %s sent under key %q", c.Form["identifier"], c.Header.Get("Idempotency-Key"))
		}
	}
	// The status counts this period's time, and what it costs past the included hours, besides the fee.
	if err := r.s.RecordUsage(ctx, "acme", "hold_c", stripetest.FreeSeconds, at); err != nil {
		t.Fatal(err)
	}
	st, err := r.s.Status(ctx, "acme")
	if err != nil || st.UsedSeconds != stripetest.FreeSeconds+1830 || st.FreeSeconds != stripetest.FreeSeconds || st.CostCents != 11 ||
		st.FeeCents != stripetest.FeeCents ||
		st.LimitCents != DefaultLimitCents || st.MaxLimitCents != MaxLimitCents {
		t.Fatalf("status: %+v %v", st, err)
	}
}

func TestUsageStripeCantBillIsSetAsideLoudly(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	// An org with no billing account.
	if err := r.s.RecordUsage(ctx, "nobody", "hold_1", 60, r.clock.now()); err != nil {
		t.Fatal(err)
	}
	if n, err := r.s.ReportUsage(ctx); err != nil || n != 0 {
		t.Fatalf("%d %v", n, err)
	}
	if !strings.Contains(r.logs.String(), "usage of an org with no billing account") {
		t.Fatal("not reported")
	}
	// Usage Stripe refuses.
	r.customerFor("acme")
	if err := r.s.RecordUsage(ctx, "acme", "hold_2", 60, r.clock.now()); err != nil {
		t.Fatal(err)
	}
	r.clock.add(36 * 24 * time.Hour) // past what Stripe's meter takes
	if n, _ := r.s.ReportUsage(ctx); n != 0 || len(r.stripe.MeterEvents()) != 0 {
		t.Fatalf("sent: %d", n)
	}
	if !strings.Contains(r.logs.String(), "too old for Stripe's meter") {
		t.Fatal("not reported")
	}
	// Neither is tried again.
	before := len(r.stripe.Calls())
	r.s.ReportUsage(ctx)
	if len(r.stripe.Calls()) != before {
		t.Fatal("set-aside usage sent again")
	}
}

func TestAnOrgGoneAWhileIsBilledForItsUsageAndEnded(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.paid("acme", "sub_1", "price_team")
	r.paid("globex", "sub_2", "price_team")
	if err := r.s.RecordUsage(ctx, "acme", "hold_last", 700, r.clock.now()); err != nil {
		t.Fatal(err)
	}
	r.orgs.remove("acme", true)
	r.orgs.remove("globex", true)
	r.s.Reconcile(ctx)
	if n := len(callsTo(r, "DELETE")); n != 0 {
		t.Fatalf("ended on one look: %d", n)
	}
	// globex was only briefly gone: it stays.
	r.orgs.remove("globex", false)
	r.clock.add(goneFor + time.Minute)
	r.s.Reconcile(ctx)
	ends := callsTo(r, "DELETE")
	if len(ends) != 1 || ends[0].Path != "/v1/subscriptions/sub_1" || ends[0].Form["invoice_now"] != "true" {
		t.Fatalf("ended: %+v", ends)
	}
	// Its usage was sent before its last invoice.
	if ev := r.stripe.MeterEvents(); len(ev) != 1 || ev[0].Identifier != "hold_last" {
		t.Fatalf("usage before the end: %+v", ev)
	}
	if st, _ := r.s.Status(ctx, "acme"); st.Subscribed || st.Active {
		t.Fatalf("acme after: %+v", st)
	}
	if !r.entitled("globex").Active {
		t.Fatal("globex was ended")
	}
	// Then it can be forgotten.
	if err := r.s.Forget(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
}

func TestUsageNotSentKeepsAnOrgsRecords(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.customerFor("acme")
	r.s.MayDelete(ctx, "acme")
	if err := r.s.RecordUsage(ctx, "acme", "hold_1", 60, r.clock.now()); err != nil {
		t.Fatal(err)
	}
	if err := r.s.Forget(ctx, "acme"); !errors.Is(err, ErrUsageUnsent) {
		t.Fatalf("forgetting with usage unsent: %v", err)
	}
	r.s.ReportUsage(ctx)
	if err := r.s.Forget(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
}

func callsTo(r *rig, method string) []stripetest.Call {
	var out []stripetest.Call
	for _, c := range r.stripe.Calls() {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

func TestADeletedOrgIsEndedOnceStripeHasCountedItsUsage(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.paid("acme", "sub_1", "price_team")
	if err := r.s.RecordUsage(ctx, "acme", "hold_last", 700, r.clock.now()); err != nil {
		t.Fatal(err)
	}
	// A deletion Context Drop does not confirm ends nothing.
	if err := r.s.OrgDeleted(ctx, "acme"); !errors.Is(err, ErrOrgThere) {
		t.Fatalf("an org still there: %v", err)
	}
	if n := len(callsTo(r, "DELETE")); n != 0 {
		t.Fatalf("ended: %d", n)
	}
	r.orgs.remove("acme", true)
	// Stripe's meter counts what it takes a while later: the org waits for it, or its last invoice would
	// miss that usage.
	r.stripe.Lag()
	if err := r.s.OrgDeleted(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	r.s.EndOrgs(ctx)
	if ev := r.stripe.MeterEvents(); len(ev) != 1 || ev[0].Identifier != "hold_last" {
		t.Fatalf("usage sent: %+v", ev)
	}
	if n := len(callsTo(r, "DELETE")); n != 0 {
		t.Fatalf("ended before Stripe counted its usage: %d", n)
	}
	// The period turning meanwhile does not let it end early: the usage sent before is still waited for.
	r.stripe.Edit("sub_1", func(m map[string]any) {
		item := m["items"].(map[string]any)["data"].([]any)[0].(map[string]any)
		item["current_period_start"] = r.clock.now().Add(time.Hour).Unix()
		item["current_period_end"] = r.clock.now().AddDate(0, 1, 0).Unix()
	})
	cus, _ := r.s.customer(ctx, "acme")
	if _, err := r.s.sync(ctx, "sub_1", cus, ""); err != nil {
		t.Fatal(err)
	}
	r.s.EndOrgs(ctx)
	if n := len(callsTo(r, "DELETE")); n != 0 {
		t.Fatalf("ended once the period turned, before Stripe counted its usage: %d", n)
	}
	// Once it has, Stripe failing leaves it for the next try.
	r.stripe.Count()
	r.stripe.Fail(1)
	r.s.EndOrgs(ctx)
	if n := len(callsTo(r, "DELETE")); n != 0 {
		t.Fatalf("ended with Stripe failing: %d", n)
	}
	r.s.EndOrgs(ctx)
	ends := callsTo(r, "DELETE")
	if len(ends) != 1 || ends[0].Form["invoice_now"] != "true" {
		t.Fatalf("ended: %+v", ends)
	}
	var invoiced any
	r.stripe.Edit("sub_1", func(m map[string]any) { invoiced = m["invoiced_seconds"] })
	if invoiced != int64(700) {
		t.Fatalf("the last invoice had %v seconds", invoiced)
	}
	if st, _ := r.s.Status(ctx, "acme"); st.Subscribed {
		t.Fatalf("after: %+v", st)
	}
	// Again changes nothing.
	r.s.EndOrgs(ctx)
	if err := r.s.OrgDeleted(ctx, "acme"); err != nil || len(callsTo(r, "DELETE")) != 1 {
		t.Fatalf("again: %v", err)
	}
	r.s.exists = nil
	if err := r.s.OrgDeleted(ctx, "acme"); !errors.Is(err, ErrNotWired) {
		t.Fatalf("unwired: %v", err)
	}
}

func TestTaxIsAskedForAtCheckoutWhenOn(t *testing.T) {
	r := newRig(t)
	if _, err := r.checkout("team"); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.stripe.Posts("/v1/checkout/sessions")[0].Form["automatic_tax[enabled]"]; ok {
		t.Fatal("tax asked for while off")
	}
	r2 := newRig(t)
	r2.s.tax = true
	if _, err := r2.checkout("team"); err != nil {
		t.Fatal(err)
	}
	f := r2.stripe.Posts("/v1/checkout/sessions")[0].Form
	for k, want := range map[string]string{"automatic_tax[enabled]": "true", "billing_address_collection": "required", "customer_update[address]": "auto"} {
		if f[k] != want {
			t.Fatalf("%s = %q", k, f[k])
		}
	}
}
