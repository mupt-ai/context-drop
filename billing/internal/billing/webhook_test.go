package billing

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestTheWebhookTakesOnlyEventsStripeSignedJustNow(t *testing.T) {
	r := newRig(t)
	cus := r.customerFor("acme")
	r.stripe.Set("sub_1", cus, "active", "price_team", r.clock.now().Add(30*24*time.Hour), nil)
	body := subEvent("evt_1", "customer.subscription.created", "sub_1", cus)
	now := r.clock.now()
	for name, sig := range map[string]string{
		"no signature":        "",
		"another secret":      sign("whsec_someone_else", now, body),
		"a v0 signature only": strings.Replace(sign(testSecret, now, body), "v1=", "v0=", 1),
		"no time":             "v1=" + strings.SplitN(sign(testSecret, now, body), "v1=", 2)[1],
		"replayed later":      sign(testSecret, now.Add(-Tolerance-time.Second), body),
		"from the future":     sign(testSecret, now.Add(Tolerance+time.Second), body),
		"another body's":      sign(testSecret, now, subEvent("evt_2", "customer.subscription.created", "sub_1", cus)),
		"not hex":             "t=1,v1=zz",
	} {
		if code := r.deliverSigned(body, sig); code != http.StatusBadRequest {
			t.Fatalf("%s: %d", name, code)
		}
	}
	if r.stripe.Reads() != 0 || r.entitled("acme").Active {
		t.Fatal("an unsigned event was acted on")
	}
	// Stripe signs with each secret while one is being rolled: any v1 that matches will do.
	good := sign(testSecret, now, body)
	both := good + ",v1=" + strings.Repeat("ab", 32)
	if code := r.deliverSigned(body, both); code != http.StatusOK {
		t.Fatalf("signed: %d", code)
	}
	if !r.entitled("acme").Active {
		t.Fatal("a signed event was not acted on")
	}
}

func TestAnEventDeliveredTwiceIsActedOnOnce(t *testing.T) {
	r := newRig(t)
	r.paid("acme", "sub_1", "price_team")
	reads := r.stripe.Reads()
	body := subEvent("evt_dup", "customer.subscription.updated", "sub_1", "cus_1")
	for range 3 {
		if code := r.deliver(body); code != http.StatusOK {
			t.Fatalf("delivery: %d", code)
		}
	}
	if got := r.stripe.Reads() - reads; got != 1 {
		t.Fatalf("an event delivered 3 times read Stripe %d times", got)
	}
}

func TestEventsOutOfOrderLeaveWhatStripeSaysNow(t *testing.T) {
	r := newRig(t)
	cus := r.customerFor("acme")
	// The subscription was made, then canceled; the events come in the wrong order.
	r.stripe.Set("sub_1", cus, "canceled", "price_team", r.clock.now().Add(30*24*time.Hour), nil)
	r.deliver(subEvent("evt_deleted", "customer.subscription.deleted", "sub_1", cus))
	r.deliver(subEvent("evt_created", "customer.subscription.created", "sub_1", cus))
	r.deliver(ev("evt_checkout", "checkout.session.completed", map[string]any{"mode": "subscription", "customer": cus, "subscription": "sub_1", "client_reference_id": "acme"}))
	if st, _ := r.s.Status(context.Background(), "acme"); st.Active || st.Subscribed || st.State != "" {
		t.Fatalf("a late creation event brought it back: %+v", st)
	}
}

func TestAnOlderReadOfASubscriptionNeverReplacesANewerOne(t *testing.T) {
	r := newRig(t)
	r.paid("acme", "sub_1", "price_team")
	// One delivery reads the subscription while it is active, and is slow to save it.
	hold := make(chan chan struct{})
	r.stripe.Hold(hold)
	slow := make(chan int)
	go func() { slow <- r.deliver(subEvent("evt_slow", "customer.subscription.updated", "sub_1", "cus_1")) }()
	letSlow := <-hold
	// Meanwhile it is canceled, and a later delivery reads and saves that.
	r.stripe.Edit("sub_1", func(m map[string]any) { m["status"] = "canceled" })
	fast := make(chan int)
	go func() { fast <- r.deliver(subEvent("evt_fast", "customer.subscription.deleted", "sub_1", "cus_1")) }()
	letFast := <-hold
	close(letFast)
	if code := <-fast; code != http.StatusOK {
		t.Fatalf("fast: %d", code)
	}
	close(letSlow)
	if code := <-slow; code != http.StatusOK {
		t.Fatalf("slow: %d", code)
	}
	r.stripe.Hold(nil)
	if st, _ := r.s.Status(context.Background(), "acme"); st.Active || st.State == "active" {
		t.Fatalf("the slower, older read won: %+v", st)
	}
}

func TestAnEventCannotMoveASubscriptionToAnotherOrg(t *testing.T) {
	r := newRig(t)
	acme := r.customerFor("acme")
	globex := r.customerFor("globex")
	end := r.clock.now().Add(30 * 24 * time.Hour)

	// A checkout that says it was for globex, paid by acme's customer.
	r.stripe.Set("sub_a", acme, "active", "price_team", end, map[string]string{"context_drop_org": "acme"})
	r.deliver(ev("evt_swap", "checkout.session.completed", map[string]any{"mode": "subscription", "customer": acme, "subscription": "sub_a", "client_reference_id": "globex"}))
	// An event naming globex's customer for a subscription that is acme's.
	r.deliver(subEvent("evt_named", "customer.subscription.updated", "sub_a", globex))
	// A subscription of globex's customer whose metadata says acme.
	r.stripe.Set("sub_g", globex, "active", "price_team", end, map[string]string{"context_drop_org": "acme"})
	r.deliver(subEvent("evt_meta", "customer.subscription.created", "sub_g", globex))
	// A customer nobody here made, whose metadata names acme.
	r.stripe.Set("sub_x", "cus_elsewhere", "active", "price_team", end, map[string]string{"context_drop_org": "acme"})
	r.deliver(subEvent("evt_stranger", "customer.subscription.created", "sub_x", "cus_elsewhere"))
	// A checkout from somewhere else, naming no org.
	r.deliver(ev("evt_foreign", "checkout.session.completed", map[string]any{"mode": "subscription", "customer": acme, "subscription": "sub_a"}))

	for _, org := range []string{"acme", "globex"} {
		if e := r.entitled(org); e.Active {
			t.Fatalf("%s is entitled by a mismatched event: %+v", org, e)
		}
	}
	// The same subscription, named rightly, counts for acme only.
	r.deliver(subEvent("evt_right", "customer.subscription.updated", "sub_a", acme))
	if !r.entitled("acme").Active || r.entitled("globex").Active {
		t.Fatalf("acme %+v, globex %+v", r.entitled("acme"), r.entitled("globex"))
	}
}

func TestEventsOfTheOtherModeAreIgnored(t *testing.T) {
	r := newRig(t)
	cus := r.customerFor("acme")
	r.stripe.Set("sub_1", cus, "active", "price_team", r.clock.now().Add(30*24*time.Hour), nil)
	live := []byte(strings.Replace(string(subEvent("evt_live", "customer.subscription.created", "sub_1", cus)), `"livemode":false`, `"livemode":true`, 1))
	if code := r.deliver(live); code != http.StatusOK {
		t.Fatalf("live event: %d", code)
	}
	if r.stripe.Reads() != 0 || r.entitled("acme").Active {
		t.Fatal("a live event was acted on with a test key")
	}
	// Nor a live subscription behind a test event.
	r.stripe.Edit("sub_1", func(m map[string]any) { m["livemode"] = true })
	r.deliver(subEvent("evt_test", "customer.subscription.created", "sub_1", cus))
	if r.entitled("acme").Active {
		t.Fatal("a live subscription counts on a test key")
	}
}

func TestStripeFailingMakesStripeSendTheEventAgain(t *testing.T) {
	r := newRig(t)
	cus := r.customerFor("acme")
	r.stripe.Set("sub_1", cus, "active", "price_team", r.clock.now().Add(30*24*time.Hour), nil)
	body := subEvent("evt_retry", "customer.subscription.created", "sub_1", cus)
	r.stripe.Fail(1)
	if code := r.deliver(body); code != http.StatusServiceUnavailable {
		t.Fatalf("Stripe failing: %d", code)
	}
	if r.entitled("acme").Active {
		t.Fatal("active though Stripe could not be read")
	}
	if code := r.deliver(body); code != http.StatusOK {
		t.Fatalf("again: %d", code)
	}
	if !r.entitled("acme").Active {
		t.Fatal("not active once Stripe answered")
	}
	// Events about nothing billing keeps are taken and left alone.
	if code := r.deliver(ev("evt_other", "charge.refunded", map[string]any{"id": "ch_1"})); code != http.StatusOK {
		t.Fatalf("an event of no interest: %d", code)
	}
	// A subscription Stripe has never heard of is not retried forever.
	if code := r.deliver(subEvent("evt_nosuch", "customer.subscription.updated", "sub_nosuch", cus)); code != http.StatusOK {
		t.Fatalf("no such subscription: %d", code)
	}
}

func TestNothingLogsOrAnswersWithASecret(t *testing.T) {
	r := newRig(t)
	r.paid("acme", "sub_1", "price_team")
	r.stripe.Fail(2)
	_, _ = r.s.Checkout(context.Background(), "globex", "team", "https://console.test/")
	r.deliver(subEvent("evt_x", "customer.subscription.updated", "sub_1", "cus_1"))
	r.deliverSigned([]byte(`{}`), "t=1,v1=00")
	st, _ := r.s.Status(context.Background(), "acme")
	logs := r.logs.String()
	if logs == "" {
		t.Fatal("nothing was logged")
	}
	for _, secret := range []string{testKey, testSecret, "FakeSecretKey", "fakeSigningSecret"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("the log has a secret: %s", logs)
		}
	}
	if strings.Contains(strings.ToLower(st.Plan+st.State), "price_") {
		t.Fatalf("status shows a Stripe ID: %+v", st)
	}
}

func TestReadsAreOrderedAcrossServersWhateverTheirClocks(t *testing.T) {
	r := newRig(t)
	r.paid("acme", "sub_1", "price_team")
	// Another server shares the database, with a clock an hour ahead.
	ahead := func() time.Time { return r.clock.now().Add(time.Hour) }
	other, err := New(r.db, Config{SecretKey: testKey, WebhookSecret: testSecret, Prices: map[string]string{"team": "price_team"},
		API: r.stripe.URL, Now: ahead, OrgExists: r.orgs.exists})
	if err != nil {
		t.Fatal(err)
	}
	// It reads the subscription while it is active, and is slow to save it.
	hold := make(chan chan struct{})
	r.stripe.Hold(hold)
	slow := make(chan error)
	go func() { _, err := other.sync(context.Background(), "sub_1", "", ""); slow <- err }()
	letSlow := <-hold
	// Meanwhile it is canceled, and this server reads and saves that.
	r.stripe.Edit("sub_1", func(m map[string]any) { m["status"] = "canceled" })
	fast := make(chan error)
	go func() { _, err := r.s.sync(context.Background(), "sub_1", "", ""); fast <- err }()
	close(<-hold)
	if err := <-fast; err != nil {
		t.Fatal(err)
	}
	close(letSlow)
	if err := <-slow; err != nil {
		t.Fatal(err)
	}
	r.stripe.Hold(nil)
	if st, _ := r.s.Status(context.Background(), "acme"); st.Active || st.State == "active" {
		t.Fatalf("the older read, from the server whose clock is ahead, won: %+v", st)
	}
}
