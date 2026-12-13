package billing

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const back = "https://console.test/?org=acme#billing"

func (r *rig) checkout(plan string) (string, error) {
	return r.s.Checkout(context.Background(), "acme", plan, back)
}

func (r *rig) payable(want int) {
	r.t.Helper()
	if got := r.stripe.Payable(); len(got) != want {
		r.t.Fatalf("%d sessions can be paid (%v), want %d", len(got), got, want)
	}
}

func TestOwnersCheckingOutAtOnceGetOneSession(t *testing.T) {
	r := newRig(t)
	var wg sync.WaitGroup
	urls := make(chan string, 8)
	for range 8 {
		wg.Go(func() {
			if u, err := r.checkout("team"); err == nil {
				urls <- u
			} else if !errors.Is(err, ErrStripe) && !errors.Is(err, ErrCheckoutOpen) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	close(urls)
	seen := map[string]bool{}
	for u := range urls {
		seen[u] = true
	}
	if len(seen) != 1 || len(r.stripe.Sessions()) != 1 {
		t.Fatalf("%d pages handed out, %d sessions made", len(seen), len(r.stripe.Sessions()))
	}
	r.payable(1)
	// Asking again sends the owner to the same page.
	again, err := r.checkout("team")
	if err != nil || !seen[again] {
		t.Fatalf("again: %q %v", again, err)
	}
	r.payable(1)
}

func TestAnotherPlanEndsTheFirstSessionBeforeMakingOne(t *testing.T) {
	r := newRig(t)
	first, err := r.checkout("team")
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.checkout("pro")
	if err != nil || second == first {
		t.Fatalf("pro: %q %v", second, err)
	}
	r.payable(1)
	if s := r.stripe.Sessions(); s[0]["status"] != "expired" || s[1]["price"] != "price_pro" {
		t.Fatalf("sessions: %v", s)
	}
	// Owners changing their minds at once leave no more than one that can be paid.
	var wg sync.WaitGroup
	for i := range 10 {
		plan := []string{"team", "pro"}[i%2]
		wg.Go(func() { _, _ = r.checkout(plan) })
	}
	wg.Wait()
	if n := len(r.stripe.Payable()); n > 1 {
		t.Fatalf("%d sessions can be paid", n)
	}
	// A session that could not be ended keeps the org from a new one.
	if _, err := r.checkout("team"); err != nil {
		t.Fatal(err)
	}
	r.stripe.Fail(2)
	if _, err := r.checkout("pro"); !errors.Is(err, ErrCheckoutOpen) {
		t.Fatalf("Stripe failing while ending the session: %v", err)
	}
	if n := len(r.stripe.Payable()); n > 1 {
		t.Fatalf("%d sessions can be paid", n)
	}
}

func TestALostAnswerMakesNoSecondSession(t *testing.T) {
	r := newRig(t)
	r.customerFor("globex") // a customer, so the next lost answer is the session's
	if _, err := r.s.ensureCustomer(context.Background(), "acme"); err != nil {
		t.Fatal(err)
	}
	r.stripe.Lose(1)
	if _, err := r.checkout("team"); !errors.Is(err, ErrStripe) {
		t.Fatalf("a lost answer: %v", err)
	}
	if n := len(r.stripe.Sessions()); n != 2 {
		t.Fatalf("%d sessions; Stripe made acme's even though its answer was lost", n)
	}
	got, err := r.checkout("team")
	if err != nil || got != r.stripe.Sessions()[1]["url"] {
		t.Fatalf("asking again: %q %v", got, err)
	}
	if n := len(r.stripe.Sessions()); n != 2 {
		t.Fatalf("asking again made another session: %d", n)
	}

	// Lost again, then another plan: the lost session is found with the same request, and ended.
	r.stripe.ExpireSession(r.stripe.Sessions()[1]["id"].(string))
	r.deliver(ev("evt_exp", "checkout.session.expired", r.stripe.Sessions()[1]))
	r.stripe.Lose(1)
	if _, err := r.checkout("team"); !errors.Is(err, ErrStripe) {
		t.Fatalf("lost: %v", err)
	}
	lost := r.stripe.Sessions()[2]["id"]
	if _, err := r.checkout("pro"); err != nil {
		t.Fatal(err)
	}
	for _, cs := range r.stripe.Sessions() {
		if cs["id"] == lost && cs["status"] != "expired" {
			t.Fatalf("the lost session was left open: %v", cs)
		}
	}
	r.payable(2) // globex's, and acme's pro
}

func TestALostSessionPastItsTimeIsFoundInTheCustomersList(t *testing.T) {
	r := newRig(t)
	if _, err := r.s.ensureCustomer(context.Background(), "acme"); err != nil {
		t.Fatal(err)
	}
	r.stripe.Lose(1)
	if _, err := r.checkout("team"); !errors.Is(err, ErrStripe) {
		t.Fatal(err)
	}
	r.clock.add(CheckoutTTL + time.Minute)
	// Stripe can't be listed: nothing is started.
	r.stripe.Fail(1)
	if _, err := r.checkout("team"); !errors.Is(err, ErrCheckoutOpen) {
		t.Fatalf("listing failing: %v", err)
	}
	r.payable(1)
	if _, err := r.checkout("team"); err != nil {
		t.Fatal(err)
	}
	if s := r.stripe.Sessions(); len(s) != 2 || s[0]["status"] != "expired" {
		t.Fatalf("sessions: %v", s)
	}
	r.payable(1)
}

func TestComingBackBeforeTheWebhookStartsNothingNew(t *testing.T) {
	r := newRig(t)
	link, err := r.checkout("team")
	if err != nil {
		t.Fatal(err)
	}
	a, _, _ := r.s.attemptOf(context.Background(), "acme")
	cs := r.stripe.Pay(a.session, "sub_1", r.clock.now().Add(30*24*time.Hour))
	// Back on the dashboard, with no word from Stripe yet: not paid, and the same page again.
	if st, _ := r.s.Status(context.Background(), "acme"); st.Active || st.CheckoutPlan != "team" {
		t.Fatalf("before the webhook: %+v", st)
	}
	if again, err := r.checkout("team"); err != nil || again != link {
		t.Fatalf("the same plan again: %q %v", again, err)
	}
	// Another plan finds the first was paid, and keeps what it bought rather than selling another.
	if _, err := r.checkout("pro"); !errors.Is(err, ErrSubscribed) {
		t.Fatalf("another plan once paid: %v", err)
	}
	if n := len(r.stripe.Sessions()); n != 1 {
		t.Fatalf("%d sessions", n)
	}
	if e := r.entitled("acme"); !e.Active || e.Plan != "team" {
		t.Fatalf("read from Stripe: %+v", e)
	}
	// The webhook, late, changes nothing more.
	if code := r.deliver(ev("evt_late", "checkout.session.completed", cs)); code != http.StatusOK {
		t.Fatal(code)
	}
	if st, _ := r.s.Status(context.Background(), "acme"); !st.Active || st.CheckoutPlan != "" {
		t.Fatalf("after the webhook: %+v", st)
	}
}

func TestAnExpiredSessionLetsANewOneStart(t *testing.T) {
	r := newRig(t)
	first, _ := r.checkout("team")
	a, _, _ := r.s.attemptOf(context.Background(), "acme")
	if code := r.deliver(ev("evt_exp", "checkout.session.expired", r.stripe.ExpireSession(a.session))); code != http.StatusOK {
		t.Fatal(code)
	}
	second, err := r.checkout("team")
	if err != nil || second == first {
		t.Fatalf("after expiry: %q %v", second, err)
	}
	r.payable(1)
}

func TestAnOrgThatIsGoneGetsNoCheckout(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.orgs.remove("ghost", true)
	if _, err := r.s.Checkout(ctx, "ghost", "team", back); !errors.Is(err, ErrNoOrg) {
		t.Fatalf("checkout for no org: %v", err)
	}
	if _, err := r.checkout("team"); err != nil {
		t.Fatal(err)
	}
	// Forgetting ends the open checkout first, and refuses when Stripe can't confirm it ended.
	r.stripe.Fail(2)
	if err := r.s.MayDelete(ctx, "acme"); !errors.Is(err, ErrCheckoutOpen) {
		t.Fatalf("MayDelete with Stripe failing: %v", err)
	}
	r.payable(1)
	if err := r.s.MayDelete(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	r.payable(0)
	// A checkout started after that stops Forget.
	if _, err := r.checkout("pro"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.Forget(ctx, "acme"); !errors.Is(err, ErrCheckoutOpen) {
		t.Fatalf("Forget with a checkout open: %v", err)
	}
	if err := r.s.MayDelete(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.Forget(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	r.orgs.remove("acme", true)
	if _, err := r.checkout("team"); !errors.Is(err, ErrNoOrg) {
		t.Fatalf("checkout once gone: %v", err)
	}
	r.payable(0)
	// A checkout paid while the org was going is read from Stripe, and its subscription stops it.
	r.orgs.remove("acme", false)
	if _, err := r.checkout("team"); err != nil {
		t.Fatal(err)
	}
	a, _, _ := r.s.attemptOf(ctx, "acme")
	r.stripe.Pay(a.session, "sub_9", r.clock.now().Add(30*24*time.Hour))
	if err := r.s.MayDelete(ctx, "acme"); !errors.Is(err, ErrLiveSubscription) {
		t.Fatalf("MayDelete with a checkout just paid: %v", err)
	}
}

func TestAnOrgGoneWhileItPaysIsReportedNotDecided(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.paid("acme", "sub_1", "price_team")
	r.paid("globex", "sub_2", "price_team")
	if o, err := r.s.Orphans(ctx); err != nil || len(o) != 0 {
		t.Fatalf("orphans with every org there: %v %v", o, err)
	}
	r.orgs.remove("acme", true)
	if o, err := r.s.Orphans(ctx); err != nil || len(o) != 1 || o[0] != "acme" {
		t.Fatalf("orphans = %v %v", o, err)
	}
	r.s.Reconcile(ctx)
	if !strings.Contains(r.logs.String(), "still charging orgs that are gone") {
		t.Fatal("an org gone while it pays was not reported")
	}
	// Nothing is canceled on its own: that is for someone to decide.
	for _, c := range r.stripe.Calls() {
		if c.Method == "POST" && strings.Contains(c.Path, "/subscriptions") {
			t.Fatalf("a subscription was changed: %s", c.Path)
		}
	}
	if e := r.entitled("acme"); !e.Active {
		t.Fatalf("entitlement changed on its own: %+v", e)
	}
}

func TestBillingNotToldAboutOrgsRefuses(t *testing.T) {
	r := newRig(t)
	r.s.exists = nil
	if _, err := r.checkout("team"); !errors.Is(err, ErrNotWired) {
		t.Fatalf("checkout: %v", err)
	}
	if _, err := r.s.Orphans(context.Background()); !errors.Is(err, ErrNotWired) {
		t.Fatalf("orphans: %v", err)
	}
	if n := len(r.stripe.Calls()); n != 0 {
		t.Fatalf("Stripe was called %d times", n)
	}
}

func TestALostSessionIsFoundWhenAskingAgainIsRefused(t *testing.T) {
	r := newRig(t)
	if _, err := r.s.ensureCustomer(context.Background(), "acme"); err != nil {
		t.Fatal(err)
	}
	r.stripe.Lose(1)
	if _, err := r.checkout("team"); !errors.Is(err, ErrStripe) {
		t.Fatal(err)
	}
	// The operator moved the plan to another price: the same request is no longer the same, and Stripe
	// refuses it under the old key. The session it made is in the customer's list.
	r.s.prices["team"], r.s.plans["price_team2"] = "price_team2", "team"
	if _, err := r.checkout("pro"); err != nil {
		t.Fatal(err)
	}
	if s := r.stripe.Sessions(); len(s) != 2 || s[0]["status"] != "expired" {
		t.Fatalf("sessions: %v", s)
	}
	r.payable(1)
}

// lostThenPaid has an owner check out with the answer lost, and the session it made paid as payer does,
// with no word from Stripe's webhook. It returns the session.
func (r *rig) lostThenPaid(pay func(id, sub string, end time.Time) map[string]any) string {
	r.t.Helper()
	if _, err := r.s.ensureCustomer(context.Background(), "acme"); err != nil {
		r.t.Fatal(err)
	}
	r.stripe.Lose(1)
	if _, err := r.checkout("team"); !errors.Is(err, ErrStripe) {
		r.t.Fatalf("lost: %v", err)
	}
	id := r.stripe.Sessions()[0]["id"].(string)
	pay(id, "sub_1", r.clock.now().Add(30*24*time.Hour))
	return id
}

func TestALostSessionPaidWithNoWebhookIsFoundAndSellsNoSecond(t *testing.T) {
	for name, settle := range map[string]func(r *rig){
		"past its time":        func(r *rig) { r.clock.add(CheckoutTTL + time.Minute) },
		"asking again refused": func(r *rig) { r.s.prices["team"], r.s.plans["price_team2"] = "price_team2", "team" },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.lostThenPaid(r.stripe.Pay)
			settle(r)
			if _, err := r.checkout("pro"); !errors.Is(err, ErrSubscribed) {
				t.Fatalf("another plan once the lost one was paid: %v", err)
			}
			if _, err := r.checkout("team"); !errors.Is(err, ErrSubscribed) {
				t.Fatalf("the same plan: %v", err)
			}
			r.payable(0)
			if n := len(r.stripe.Sessions()); n != 1 {
				t.Fatalf("%d sessions", n)
			}
			if e := r.entitled("acme"); !e.Active {
				t.Fatalf("the paid subscription was not kept: %+v", e)
			}
		})
	}
}

func TestAPaymentNotYetClearedSellsNoSecondAndIsNotPaid(t *testing.T) {
	// Found through the list, after a lost answer.
	r := newRig(t)
	r.lostThenPaid(r.stripe.PayPending)
	r.clock.add(CheckoutTTL + time.Minute)
	if _, err := r.checkout("pro"); !errors.Is(err, ErrSubscribed) {
		t.Fatalf("lost and paying: %v", err)
	}
	r.payable(0)
	if st, _ := r.s.Status(context.Background(), "acme"); st.Active || !st.Subscribed || st.State != "incomplete" {
		t.Fatalf("paying, not paid: %+v", st)
	}
	// Found by its session, with the answer kept.
	r = newRig(t)
	if _, err := r.checkout("team"); err != nil {
		t.Fatal(err)
	}
	a, _, _ := r.s.attemptOf(context.Background(), "acme")
	r.stripe.PayPending(a.session, "sub_1", r.clock.now().Add(30*24*time.Hour))
	if _, err := r.checkout("pro"); !errors.Is(err, ErrSubscribed) {
		t.Fatalf("paying: %v", err)
	}
	r.payable(0)
	if r.entitled("acme").Active {
		t.Fatal("paid before the money cleared")
	}
	// The money clears: the webhook says so.
	r.stripe.Edit("sub_1", func(m map[string]any) { m["status"] = "active" })
	r.deliver(ev("evt_cleared", "checkout.session.async_payment_succeeded", r.stripe.Sessions()[0]))
	if !r.entitled("acme").Active {
		t.Fatal("not paid once the money cleared")
	}
}

func TestTheListIsReadToTheEndOrNotTrusted(t *testing.T) {
	r := newRig(t)
	if _, err := r.s.ensureCustomer(context.Background(), "acme"); err != nil {
		t.Fatal(err)
	}
	r.stripe.Lose(1)
	if _, err := r.checkout("team"); !errors.Is(err, ErrStripe) {
		t.Fatal(err)
	}
	lost := r.stripe.Sessions()[0]["id"].(string)
	r.clock.add(CheckoutTTL + time.Minute)
	// A list that never ends is not an answer.
	r.stripe.Pages(1, true)
	if _, err := r.checkout("team"); !errors.Is(err, ErrCheckoutOpen) {
		t.Fatalf("an endless list: %v", err)
	}
	r.payable(1)
	// Read a page at a time, the lost session is found however far down it is.
	r.stripe.Expired("cus_1", 5)
	r.stripe.Pages(1, false)
	if _, err := r.checkout("pro"); err != nil {
		t.Fatal(err)
	}
	for _, cs := range r.stripe.Sessions() {
		if cs["id"] == lost && cs["status"] != "expired" {
			t.Fatalf("the lost session is still open: %v", cs)
		}
	}
	r.payable(1)
}

func TestAPaidSessionWhoseSubscriptionCantBeReadKeepsTheAttempt(t *testing.T) {
	r := newRig(t)
	r.lostThenPaid(r.stripe.Pay)
	r.stripe.Forget("sub_1")
	r.clock.add(CheckoutTTL + time.Minute)
	if _, err := r.checkout("pro"); !errors.Is(err, ErrCheckoutOpen) {
		t.Fatalf("a paid session whose subscription Stripe won't show: %v", err)
	}
	r.payable(0)
	if n := len(r.stripe.Sessions()); n != 1 {
		t.Fatalf("a second session was made: %d", n)
	}
}

func TestAnUnmadeSessionNearItsEndIsNotAskedForAgain(t *testing.T) {
	r := newRig(t)
	if _, err := r.s.ensureCustomer(context.Background(), "acme"); err != nil {
		t.Fatal(err)
	}
	r.stripe.Fail(1) // Stripe never made it
	if _, err := r.checkout("team"); !errors.Is(err, ErrStripe) {
		t.Fatalf("failing: %v", err)
	}
	// With less time left than Stripe lets a new session have, asking again would be refused: the list
	// is read instead, and a new attempt made.
	r.clock.add(CheckoutTTL - stripeMinTTL + time.Minute)
	link, err := r.checkout("team")
	if err != nil || link == "" {
		t.Fatalf("near its end: %q %v", link, err)
	}
	r.payable(1)
	if a, _, _ := r.s.attemptOf(context.Background(), "acme"); a.state != attemptOpen || time.Unix(a.expires, 0).Sub(r.clock.now()) < 30*time.Minute {
		t.Fatalf("the new attempt: %+v", a)
	}
}

func TestAPaidCheckoutWhoseSubscriptionIsNotKeptStaysOpen(t *testing.T) {
	r := newRig(t)
	if _, err := r.checkout("team"); err != nil {
		t.Fatal(err)
	}
	a, _, _ := r.s.attemptOf(context.Background(), "acme")
	cs := r.stripe.Pay(a.session, "sub_1", r.clock.now().Add(30*24*time.Hour))
	r.stripe.Forget("sub_1") // Stripe won't show it just now
	paid := ev("evt_paid", "checkout.session.completed", cs)
	if code := r.deliver(paid); code != http.StatusServiceUnavailable {
		t.Fatalf("the event was taken, so Stripe won't send it again: %d", code)
	}
	if b, _, _ := r.s.attemptOf(context.Background(), "acme"); b.state != attemptPaid {
		t.Fatalf("the attempt: %+v", b)
	}
	if st, _ := r.s.Status(context.Background(), "acme"); st.CheckoutPlan != "" {
		t.Fatalf("a paid checkout is shown as one to pay: %+v", st)
	}
	if !strings.Contains(r.logs.String(), "subscription was not kept") {
		t.Fatal("not reported")
	}
	// Nobody is sent to the paid page again, and no plan is sold over it while that is so.
	for _, plan := range []string{"team", "pro"} {
		if link, err := r.checkout(plan); !errors.Is(err, ErrCheckoutOpen) {
			t.Fatalf("%s: %q %v", plan, link, err)
		}
	}
	if n := len(r.stripe.Sessions()); n != 1 {
		t.Fatalf("%d sessions", n)
	}
	// Once Stripe shows it, the event sent again keeps it, and the attempt is let go.
	r.stripe.Set("sub_1", a.customer, "active", "price_team", r.clock.now().Add(30*24*time.Hour), map[string]string{"context_drop_org": "acme"})
	if code := r.deliver(paid); code != http.StatusOK {
		t.Fatalf("sent again: %d", code)
	}
	if st, _ := r.s.Status(context.Background(), "acme"); !st.Active || st.CheckoutPlan != "" {
		t.Fatalf("after: %+v", st)
	}
}

func TestAPaidCheckoutIsSettledFromStripeWhenItsEventCantBe(t *testing.T) {
	r := newRig(t)
	if _, err := r.checkout("team"); err != nil {
		t.Fatal(err)
	}
	a, _, _ := r.s.attemptOf(context.Background(), "acme")
	cs := r.stripe.Pay(a.session, "sub_1", r.clock.now().Add(30*24*time.Hour))
	r.stripe.Forget("sub_1")
	r.deliver(ev("evt_paid", "checkout.session.completed", cs))
	// Stripe shows it again before it sends the event again: the owner's next checkout keeps it.
	r.stripe.Set("sub_1", a.customer, "active", "price_team", r.clock.now().Add(30*24*time.Hour), map[string]string{"context_drop_org": "acme"})
	if _, err := r.checkout("team"); !errors.Is(err, ErrSubscribed) {
		t.Fatalf("checkout once Stripe shows it: %v", err)
	}
	if e := r.entitled("acme"); !e.Active {
		t.Fatalf("not kept: %+v", e)
	}
}

func TestNoAttemptIsClaimedOverASubscriptionPaidMeanwhile(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	// Checkout looked, found nothing paid and the last attempt done; then a webhook kept the
	// subscription its session made, and let that attempt go.
	if _, err := r.checkout("team"); err != nil {
		t.Fatal(err)
	}
	a, _, _ := r.s.attemptOf(ctx, "acme")
	cs := r.stripe.Pay(a.session, "sub_1", r.clock.now().Add(30*24*time.Hour))
	if code := r.deliver(ev("evt_paid", "checkout.session.completed", cs)); code != http.StatusOK {
		t.Fatal(code)
	}
	next := attempt{org: "acme", id: "late", plan: "pro", customer: a.customer, back: back, expires: r.clock.now().Add(CheckoutTTL).Unix(), state: attemptCreating}
	if claimed, err := r.s.claim(ctx, next, a.id); claimed || !errors.Is(err, ErrSubscribed) {
		t.Fatalf("claimed over a subscription: %v %v", claimed, err)
	}
	if b, _, _ := r.s.attemptOf(ctx, "acme"); b.id != a.id || b.state != attemptDone {
		t.Fatalf("the attempt changed: %+v", b)
	}
}

func TestACheckoutEndsWithTheMonthItWasMadeIn(t *testing.T) {
	r := newRig(t)
	// 40 minutes before the month turns, a session ends as it does, and anchors to the 1st after.
	r.clock.add(time.Date(2026, 12, 31, 23, 20, 0, 0, time.UTC).Sub(r.clock.now()))
	if _, err := r.checkout("team"); err != nil {
		t.Fatal(err)
	}
	f := r.stripe.Posts("/v1/checkout/sessions")[0].Form
	turn := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	if f["expires_at"] != strconv.FormatInt(turn, 10) || f["subscription_data[billing_cycle_anchor]"] != strconv.FormatInt(turn, 10) {
		t.Fatalf("expires %s, anchored %s", f["expires_at"], f["subscription_data[billing_cycle_anchor]"])
	}
	// Under half an hour before it turns, none is made: Stripe would not take one that short.
	r2 := newRig(t)
	r2.clock.add(time.Date(2026, 12, 31, 23, 40, 0, 0, time.UTC).Sub(r2.clock.now()))
	if _, err := r2.checkout("team"); !errors.Is(err, ErrMonthTurning) {
		t.Fatalf("checkout as the month turns: %v", err)
	}
	if n := len(r2.stripe.Posts("/v1/checkout/sessions")); n != 0 {
		t.Fatalf("sessions asked for: %d", n)
	}
	// Once it has turned, it is made as usual.
	r2.clock.add(25 * time.Minute)
	if _, err := r2.checkout("team"); err != nil {
		t.Fatal(err)
	}
	f = r2.stripe.Posts("/v1/checkout/sessions")[0].Form
	if f["subscription_data[billing_cycle_anchor]"] != strconv.FormatInt(time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC).Unix(), 10) {
		t.Fatalf("anchored %s", f["subscription_data[billing_cycle_anchor]"])
	}
}
