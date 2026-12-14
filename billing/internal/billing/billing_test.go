package billing

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/billing/internal/billing/stripetest"
)

func TestConfigIsCheckedWithoutSayingItsSecrets(t *testing.T) {
	d := testDB(t)
	good := Config{SecretKey: testKey, WebhookSecret: testSecret, Prices: map[string]string{"team": "price_team"}}
	for name, c := range map[string]Config{
		"publishable key": {SecretKey: "pk_test_x", WebhookSecret: testSecret, Prices: good.Prices},
		"no key":          {WebhookSecret: testSecret, Prices: good.Prices},
		"no webhook":      {SecretKey: testKey, WebhookSecret: "not-a-whsec-secret", Prices: good.Prices},
		"no prices":       {SecretKey: testKey, WebhookSecret: testSecret},
		"product ID":      {SecretKey: testKey, WebhookSecret: testSecret, Prices: map[string]string{"team": "prod_x"}},
		"bad plan":        {SecretKey: testKey, WebhookSecret: testSecret, Prices: map[string]string{"Team Plan": "price_x"}},
		"shared price":    {SecretKey: testKey, WebhookSecret: testSecret, Prices: map[string]string{"a": "price_x", "b": "price_x"}},
		"fee of no plan":  {SecretKey: testKey, WebhookSecret: testSecret, Prices: good.Prices, Fees: map[string]string{"pro": "price_fee"}},
		"fee not a price": {SecretKey: testKey, WebhookSecret: testSecret, Prices: good.Prices, Fees: map[string]string{"team": "prod_fee"}},
		"fee is a price":  {SecretKey: testKey, WebhookSecret: testSecret, Prices: good.Prices, Fees: map[string]string{"team": "price_team"}},
	} {
		_, err := New(d, c)
		if err == nil {
			t.Fatalf("%s: accepted", name)
		}
		if strings.Contains(err.Error(), "FakeSecretKey") || strings.Contains(err.Error(), "not-a-whsec-secret") {
			t.Fatalf("%s: the error shows a secret: %v", name, err)
		}
	}
	if _, err := New(d, good); err != nil {
		t.Fatal(err)
	}
	p, fees, err := ParsePrices(" team=price_a + price_fee, pro = price_b ,")
	if err != nil || p["team"] != "price_a" || p["pro"] != "price_b" || len(p) != 2 || fees["team"] != "price_fee" || len(fees) != 1 {
		t.Fatalf("ParsePrices = %v, %v, %v", p, fees, err)
	}
	for _, bad := range []string{"team", "team=", "=price_a", "team=price_a,team=price_b", "team=price_a+", "team=+price_fee"} {
		if _, _, err := ParsePrices(bad); err == nil {
			t.Fatalf("ParsePrices(%q) accepted", bad)
		}
	}
}

func TestCheckoutSellsOnlyConfiguredPricesToTheOrgsOwnCustomer(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if _, err := r.s.Checkout(ctx, "acme", "enterprise", "https://console.test/"); !errors.Is(err, ErrUnknownPlan) {
		t.Fatalf("an unconfigured plan: %v", err)
	}
	if _, err := r.s.Checkout(ctx, "acme", "price_team", "https://console.test/"); !errors.Is(err, ErrUnknownPlan) {
		t.Fatalf("a price ID for a plan: %v", err)
	}
	if n := len(r.stripe.Calls()); n != 0 {
		t.Fatalf("refused checkouts called Stripe %d times", n)
	}
	link, err := r.s.Checkout(ctx, "acme", "pro", "https://console.test/#billing")
	if err != nil || link != "https://checkout.stripe.test/c/pay/cs_test_1" {
		t.Fatalf("checkout = %q, %v", link, err)
	}
	if _, err := r.s.Checkout(ctx, "acme", "team", "https://console.test/#billing"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.Checkout(ctx, "globex", "team", "https://console.test/#billing"); err != nil {
		t.Fatal(err)
	}
	cust := r.stripe.Posts("/v1/customers")
	if len(cust) != 2 || cust[0].Form["metadata[context_drop_org]"] != "acme" || cust[1].Form["metadata[context_drop_org]"] != "globex" {
		t.Fatalf("customers made: %+v", cust)
	}
	sessions := r.stripe.Posts("/v1/checkout/sessions")
	if len(sessions) != 3 {
		t.Fatalf("%d checkout sessions", len(sessions))
	}
	first := sessions[0].Form
	for k, want := range map[string]string{"mode": "subscription", "customer": "cus_1", "client_reference_id": "acme",
		"line_items[0][price]": "price_pro", "metadata[context_drop_org]": "acme",
		"subscription_data[billing_cycle_anchor]":       "1798761600", // 2027-01-01, the month after the one the checkout was made in
		"subscription_data[metadata][context_drop_org]": "acme", "success_url": "https://console.test/#billing"} {
		if first[k] != want {
			t.Fatalf("checkout %s = %q, want %q (all: %v)", k, first[k], want, first)
		}
	}
	if _, ok := first["line_items[0][quantity]"]; ok {
		t.Fatal("a quantity for a price billed by usage")
	}
	// pro has no fee; team's is bought once, beside its usage.
	if _, ok := first["line_items[1][price]"]; ok {
		t.Fatalf("a fee for a plan without one: %v", first)
	}
	if f := sessions[1].Form; f["line_items[0][price]"] != "price_team" || f["line_items[1][price]"] != "price_team_fee" || f["line_items[1][quantity]"] != "1" {
		t.Fatalf("team's checkout: %v", f)
	}
	if sessions[1].Form["customer"] != "cus_1" || sessions[2].Form["customer"] != "cus_2" || sessions[2].Form["client_reference_id"] != "globex" {
		t.Fatalf("an org's checkout used another's customer: %v / %v", sessions[1].Form, sessions[2].Form)
	}
	for _, c := range r.stripe.Calls() {
		if c.Header.Get("Idempotency-Key") == "" || c.Header.Get("Stripe-Version") != apiVersion {
			t.Fatalf("%s %s without an idempotency key or the pinned version", c.Method, c.Path)
		}
	}
	// Starting checkout pays for nothing: only Stripe's word does.
	if e := r.entitled("acme"); e.Active {
		t.Fatalf("checkout started, nothing paid: %+v", e)
	}
}

func TestCheckoutAndPortalFailClosedWhenStripeFails(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.stripe.Fail(1)
	if _, err := r.s.Checkout(ctx, "acme", "team", "https://console.test/"); !errors.Is(err, ErrStripe) {
		t.Fatalf("customer creation failing: %v", err)
	}
	if _, err := r.s.customer(ctx, "acme"); !errors.Is(err, ErrNoCustomer) {
		t.Fatalf("a customer was kept that Stripe never made: %v", err)
	}
	if _, err := r.s.Portal(ctx, "acme", "https://console.test/"); !errors.Is(err, ErrNoCustomer) {
		t.Fatalf("portal with no customer: %v", err)
	}
	r.customerFor("acme")
	r.stripe.Fail(1)
	if _, err := r.s.Portal(ctx, "acme", "https://console.test/"); !errors.Is(err, ErrStripe) {
		t.Fatalf("portal failing: %v", err)
	}
	link, err := r.s.Portal(ctx, "acme", "https://console.test/#billing")
	if err != nil || !strings.HasPrefix(link, "https://billing.stripe.test/") {
		t.Fatalf("portal = %q, %v", link, err)
	}
	if p := r.stripe.Posts("/v1/billing_portal/sessions"); p[len(p)-1].Form["customer"] != "cus_1" {
		t.Fatalf("portal for customer %q", p[len(p)-1].Form["customer"])
	}
}

func TestAPaidOrgCannotBuyASecondSubscription(t *testing.T) {
	r := newRig(t)
	r.paid("acme", "sub_1", "price_team")
	if _, err := r.s.Checkout(context.Background(), "acme", "pro", "https://console.test/"); !errors.Is(err, ErrSubscribed) {
		t.Fatalf("a second checkout: %v", err)
	}
	// Past due is not paid, but still a subscription: the fix is in the portal, not a second one.
	r.stripe.Edit("sub_1", func(m map[string]any) { m["status"] = "past_due" })
	r.deliver(subEvent("evt_due", "customer.subscription.updated", "sub_1", "cus_1"))
	if _, err := r.s.Checkout(context.Background(), "acme", "pro", "https://console.test/"); !errors.Is(err, ErrSubscribed) {
		t.Fatalf("a checkout while past due: %v", err)
	}
	r.stripe.Edit("sub_1", func(m map[string]any) { m["status"] = "canceled" })
	r.deliver(subEvent("evt_gone", "customer.subscription.deleted", "sub_1", "cus_1"))
	if _, err := r.s.Checkout(context.Background(), "acme", "pro", "https://console.test/"); err != nil {
		t.Fatalf("a checkout after canceling: %v", err)
	}
}

func TestEntitlementFollowsTheSubscriptionsLife(t *testing.T) {
	r := newRig(t)
	r.paid("acme", "sub_1", "price_team")
	e := r.entitled("acme")
	if !e.Active || e.Plan != "team" || e.Until.IsZero() {
		t.Fatalf("paid: %+v", e)
	}
	if other := r.entitled("globex"); other.Active {
		t.Fatalf("another org is entitled: %+v", other)
	}
	n := 0
	step := func(status string, want bool) {
		t.Helper()
		n++
		r.stripe.Edit("sub_1", func(m map[string]any) { m["status"] = status })
		if code := r.deliver(subEvent("evt_step_"+status+string(rune('a'+n)), "customer.subscription.updated", "sub_1", "cus_1")); code != http.StatusOK {
			t.Fatalf("%s: %d", status, code)
		}
		if got := r.entitled("acme").Active; got != want {
			t.Fatalf("status %s: active = %v, want %v", status, got, want)
		}
	}
	step("past_due", true) // while Stripe tries the payment again: see TestAFailedPaymentEndsAfterItsGrace
	step("active", true)
	step("unpaid", false)
	step("active", true)
	step("paused", false)
	step("active", true)
	step("incomplete", false)
	step("trialing", false) // this server sells no trials: an unpaid trial is not paid
	step("active", true)

	// Canceling at the period's end keeps it until then; the deletion at its end ends it.
	r.stripe.Edit("sub_1", func(m map[string]any) { m["cancel_at_period_end"] = true })
	r.deliver(subEvent("evt_cancel_at_end", "customer.subscription.updated", "sub_1", "cus_1"))
	st, _ := r.s.Status(context.Background(), "acme")
	if !st.Active || !st.CancelAtEnd || !st.Subscribed {
		t.Fatalf("canceling at period end: %+v", st)
	}
	r.stripe.Edit("sub_1", func(m map[string]any) { m["status"] = "canceled" })
	r.deliver(subEvent("evt_deleted", "customer.subscription.deleted", "sub_1", "cus_1"))
	if st, _ := r.s.Status(context.Background(), "acme"); st.Active || st.Subscribed {
		t.Fatalf("canceled: %+v", st)
	}
}

func TestAnInvoiceFailingEndsWhatWasPaid(t *testing.T) {
	r := newRig(t)
	r.paid("acme", "sub_1", "price_team")
	r.stripe.Edit("sub_1", func(m map[string]any) { m["status"] = "past_due" })
	// Since API version 2025-03-31 the invoice names its subscription under parent.
	if code := r.deliver(ev("evt_inv_failed", "invoice.payment_failed", map[string]any{"id": "in_1", "object": "invoice", "customer": "cus_1",
		"parent": map[string]any{"subscription_details": map[string]any{"subscription": "sub_1"}}})); code != http.StatusOK {
		t.Fatalf("invoice.payment_failed: %d", code)
	}
	// Stripe tries again for a while: the org keeps its sandboxes for PaymentGrace, from when the
	// failure was first seen, however often it is seen again.
	r.clock.add(PaymentGrace - time.Hour)
	r.deliver(subEvent("evt_still_past_due", "customer.subscription.updated", "sub_1", "cus_1"))
	if !r.entitled("acme").Active {
		t.Fatal("inactive while Stripe tries the payment again")
	}
	r.clock.add(2 * time.Hour)
	if r.entitled("acme").Active {
		t.Fatal("still active a grace period after its invoice failed")
	}
	r.stripe.Edit("sub_1", func(m map[string]any) { m["status"] = "active" })
	// Before, it named it at the top.
	if code := r.deliver(ev("evt_inv_paid", "invoice.paid", map[string]any{"id": "in_2", "object": "invoice", "customer": "cus_1", "subscription": "sub_1"})); code != http.StatusOK {
		t.Fatalf("invoice.paid: %d", code)
	}
	if !r.entitled("acme").Active {
		t.Fatal("not active after its invoice was paid")
	}
}

func TestOnlyAConfiguredPriceBilledBySecondsCounts(t *testing.T) {
	r := newRig(t)
	r.paid("acme", "sub_1", "price_team")
	cases := []struct {
		name string
		edit func(map[string]any)
	}{
		{"a price nobody configured", func(m map[string]any) { item(m)["price"].(map[string]any)["id"] = "price_other" }},
		{"a fixed price", func(m map[string]any) {
			item(m)["price"].(map[string]any)["recurring"] = map[string]any{"usage_type": "licensed"}
		}},
		{"usage counted in another unit", func(m map[string]any) {
			item(m)["price"].(map[string]any)["transform_quantity"] = map[string]any{"divide_by": 3600, "round": "up"}
		}},
		{"a flat fee", func(m map[string]any) {
			item(m)["price"].(map[string]any)["tiers"].([]any)[1].(map[string]any)["flat_amount"] = 500
		}},
		{"steps priced by volume", func(m map[string]any) { item(m)["price"].(map[string]any)["tiers_mode"] = "volume" }},
		{"steps that end", func(m map[string]any) {
			item(m)["price"].(map[string]any)["tiers"].([]any)[1].(map[string]any)["up_to"] = 99999
		}},
		{"a second item", func(m map[string]any) {
			items := m["items"].(map[string]any)
			items["data"] = append(items["data"].([]any), items["data"].([]any)[0])
		}},
	}
	for i, c := range cases {
		r.stripe.Set("sub_1", "cus_1", "active", "price_team", r.clock.now().Add(30*24*time.Hour), nil)
		r.stripe.Edit("sub_1", c.edit)
		r.deliver(subEvent("evt_case_"+string(rune('a'+i)), "customer.subscription.updated", "sub_1", "cus_1"))
		if r.entitled("acme").Active {
			t.Fatalf("%s counts", c.name)
		}
	}
	// A plan the operator stops offering stops counting, without a word from Stripe.
	r.stripe.Set("sub_1", "cus_1", "active", "price_team", r.clock.now().Add(30*24*time.Hour), nil)
	r.deliver(subEvent("evt_back", "customer.subscription.updated", "sub_1", "cus_1"))
	if !r.entitled("acme").Active {
		t.Fatal("not active on its plan again")
	}
	delete(r.s.plans, "price_team")
	if r.entitled("acme").Active {
		t.Fatal("a plan no longer offered still counts")
	}
}

func item(m map[string]any) map[string]any {
	return m["items"].(map[string]any)["data"].([]any)[0].(map[string]any)
}

func TestAPeriodThatLapsesWithoutWordEndsAfterGraceAndIsReadAgain(t *testing.T) {
	r := newRig(t)
	r.paid("acme", "sub_1", "price_team")
	r.clock.add(30*24*time.Hour + Grace/2)
	if !r.entitled("acme").Active {
		t.Fatal("inactive within the grace period")
	}
	r.clock.add(Grace)
	if r.entitled("acme").Active {
		t.Fatal("still active long after its period, with no renewal")
	}
	// The webhook never came; reading the subscription again finds it renewed.
	r.stripe.Set("sub_1", "cus_1", "active", "price_team", r.clock.now().Add(30*24*time.Hour), nil)
	r.s.Reconcile(context.Background())
	if !r.entitled("acme").Active {
		t.Fatal("not active once read again after renewing")
	}
	// Or canceled: reading it again ends it, and an ended one is read no more.
	r.clock.add(31 * 24 * time.Hour)
	r.stripe.Edit("sub_1", func(m map[string]any) { m["status"] = "canceled" })
	r.s.Reconcile(context.Background())
	if st, _ := r.s.Status(context.Background(), "acme"); st.Active || st.Subscribed {
		t.Fatalf("canceled while nobody heard: %+v", st)
	}
	reads := r.stripe.Reads()
	r.s.Reconcile(context.Background())
	if r.stripe.Reads() != reads {
		t.Fatal("an ended subscription was read again")
	}
}

func TestAnOrgPayingCannotBeDeletedAndItsNameStartsOverAfter(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.paid("acme", "sub_1", "price_team")
	if err := r.s.MayDelete(ctx, "acme"); !errors.Is(err, ErrLiveSubscription) {
		t.Fatalf("MayDelete while paying: %v", err)
	}
	if err := r.s.Forget(ctx, "acme"); !errors.Is(err, ErrLiveSubscription) {
		t.Fatalf("Forget while paying: %v", err)
	}
	r.stripe.Edit("sub_1", func(m map[string]any) { m["status"] = "canceled" })
	r.deliver(subEvent("evt_canceled", "customer.subscription.deleted", "sub_1", "cus_1"))
	if err := r.s.MayDelete(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.Forget(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	// A new org takes the name. The old customer's subscription coming back to life is no business of it.
	r.stripe.Edit("sub_1", func(m map[string]any) { m["status"] = "active" })
	r.deliver(subEvent("evt_old_customer", "customer.subscription.updated", "sub_1", "cus_1"))
	if st, _ := r.s.Status(ctx, "acme"); st.Active || st.Customer || st.Subscribed {
		t.Fatalf("the new acme has the old one's billing: %+v", st)
	}
	r.customerFor("acme")
	if c, _ := r.s.customer(ctx, "acme"); c == "cus_1" {
		t.Fatal("the new acme got the old one's customer")
	}
}

func TestTwoOwnersStartingCheckoutAtOnceShareOneCustomer(t *testing.T) {
	r := newRig(t)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.s.Checkout(context.Background(), "acme", "team", "https://console.test/"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	kept, _ := r.s.customer(context.Background(), "acme")
	for _, c := range r.stripe.Posts("/v1/checkout/sessions") {
		if c.Form["customer"] != kept {
			t.Fatalf("a checkout for customer %s, but acme's is %s", c.Form["customer"], kept)
		}
	}
}

func TestStaticIsATestsEntitlements(t *testing.T) {
	var e Entitlements = Static{"acme": {Active: true, Plan: "team"}}
	if got, err := e.Entitlement(context.Background(), "acme"); err != nil || !got.Active {
		t.Fatalf("acme: %+v %v", got, err)
	}
	if got, _ := e.Entitlement(context.Background(), "globex"); got.Active {
		t.Fatalf("globex: %+v", got)
	}
}

func TestASubscriptionCountsOnlyPayingItsPlansFee(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	end := r.clock.now().Add(30 * 24 * time.Hour)
	for _, c := range []struct {
		org, price, fee string
		counts          bool
	}{
		{"acme", "price_team", "price_team_fee", true},
		{"globex", "price_team", "", false},             // team without its fee
		{"initech", "price_team", "price_other", false}, // another fee
		{"hooli", "price_pro", "", true},                // pro has none
		{"umbrella", "price_pro", "price_team_fee", false},
	} {
		if _, err := r.s.Checkout(ctx, c.org, "pro", "https://console.test/"); err != nil {
			t.Fatal(err)
		}
		cus, _ := r.s.customer(ctx, c.org)
		r.stripe.SetPaying("sub_"+c.org, cus, "active", c.price, c.fee, end, nil)
		if _, err := r.s.sync(ctx, "sub_"+c.org, cus, ""); err != nil {
			t.Fatal(err)
		}
		if e := r.entitled(c.org); e.Active != c.counts {
			t.Fatalf("%s on %s + %q: %+v", c.org, c.price, c.fee, e)
		}
	}
	st, err := r.s.Status(ctx, "acme")
	if err != nil || st.FeeCents != stripetest.FeeCents {
		t.Fatalf("acme's status: %+v %v", st, err)
	}
}

func TestASubscriptionSellingAnythingElseIsNotOneThisServerSold(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	end := r.clock.now().Add(30 * 24 * time.Hour)
	items := func(m map[string]any) []any { return m["items"].(map[string]any)["data"].([]any) }
	price := func(item any) map[string]any { return item.(map[string]any)["price"].(map[string]any) }
	for name, edit := range map[string]func(map[string]any){
		"two of the fee": func(m map[string]any) { items(m)[1].(map[string]any)["quantity"] = 2 },
		"a yearly fee": func(m map[string]any) {
			price(items(m)[1])["recurring"].(map[string]any)["interval"] = "year"
		},
		"two usage prices": func(m map[string]any) { m["items"].(map[string]any)["data"] = append(items(m), items(m)[0]) },
		"two fees":         func(m map[string]any) { m["items"].(map[string]any)["data"] = append(items(m), items(m)[1]) },
	} {
		org := strings.ReplaceAll(name, " ", "-")
		if _, err := r.s.Checkout(ctx, org, "team", "https://console.test/"); err != nil {
			t.Fatal(err)
		}
		cus, _ := r.s.customer(ctx, org)
		r.stripe.Set("sub_"+org, cus, "active", "price_team", end, nil)
		r.stripe.Edit("sub_"+org, edit)
		if _, err := r.s.sync(ctx, "sub_"+org, cus, ""); err != nil {
			t.Fatal(err)
		}
		if e := r.entitled(org); e.Active {
			t.Fatalf("%s: %+v", name, e)
		}
	}
}
