package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/billing/internal/billing"
	"contextdrop.dev/billing/internal/billing/stripetest"
	"contextdrop.dev/billing/internal/db"
	"contextdrop.dev/billing/internal/db/dbtest"
	"contextdrop.dev/billing/internal/identity"
)

const console = "https://console.test"

// fakeIdentity is Context Drop vouching for owners, orgs and services, as a test says.
type fakeIdentity struct {
	mu         sync.Mutex
	assertions map[string]identity.Owner
	gone       map[string]bool
}

func (f *fakeIdentity) Verify(_ context.Context, a string) (identity.Owner, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.assertions[a]
	if !ok {
		return identity.Owner{}, errors.New("bad signature")
	}
	return o, nil
}

func (f *fakeIdentity) Exists(_ context.Context, o identity.Org) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.gone[o.Key()], nil
}

func (f *fakeIdentity) Caller(r *http.Request) (string, error) {
	if r.Header.Get("Authorization") == "Bearer context-drop-server" {
		return "context-drop-server", nil
	}
	return "", errors.New("unknown caller")
}

// vouch makes an assertion that user owns o, good for life.
func (f *fakeIdentity) vouch(name, user string, o identity.Org, life time.Duration) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.assertions[name] = identity.Owner{User: user, Org: o, Nonce: "nonce-" + name, Expires: time.Now().Add(life)}
	return name
}

type lab struct {
	t      *testing.T
	url    string
	stripe *stripetest.Fake
	who    *fakeIdentity
}

func newLab(t *testing.T, wired bool) *lab {
	t.Helper()
	return newBillingLab(t, wired, nil)
}

func newBillingLab(t *testing.T, wired bool, prepaid *billing.Inference) *lab {
	t.Helper()
	d := dbtest.Open(t)
	f := stripetest.New(t)
	who := &fakeIdentity{assertions: map[string]identity.Owner{}, gone: map[string]bool{}}
	var owners identity.Assertions = identity.Unwired{}
	var orgs identity.Orgs = identity.Unwired{}
	var callers identity.Callers = identity.Unwired{}
	if wired {
		owners, orgs, callers = who, who, who
	}
	b, err := billing.New(d, billing.Config{SecretKey: stripetest.Key, WebhookSecret: stripetest.WebhookSecret,
		Prices: map[string]string{"team": "price_team"}, API: f.URL, OrgExists: OrgExists(orgs)})
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{Inference: prepaid, Billing: b, DB: d, Owners: owners, Callers: callers, Console: console})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &lab{t: t, url: srv.URL, stripe: f, who: who}
}

var noRedirects = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// post sends body as JSON, or as a form when it is url.Values, and returns the response.
func (l *lab) post(path string, body any, header ...string) (*http.Response, map[string]any) {
	l.t.Helper()
	var req *http.Request
	if v, ok := body.(url.Values); ok {
		req, _ = http.NewRequest("POST", l.url+path, strings.NewReader(v.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		b, _ := json.Marshal(body)
		req, _ = http.NewRequest("POST", l.url+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := noRedirects.Do(req)
	if err != nil {
		l.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

func (l *lab) entitlement(o identity.Org, auth string) (int, map[string]any) {
	l.t.Helper()
	req, _ := http.NewRequest("GET", l.url+"/v1/entitlements/"+o.ID+"?created="+url.QueryEscape(o.Created.Format(time.RFC3339Nano)), nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		l.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

var acme = identity.Org{ID: "acme", Created: time.Date(2026, 11, 1, 9, 0, 0, 123, time.UTC)}

func TestUntilContextDropIsWiredEverythingIsRefused(t *testing.T) {
	l := newLab(t, false)
	for _, path := range []string{"/v1/owner/status", "/v1/owner/checkout", "/v1/owner/portal"} {
		if resp, _ := l.post(path, map[string]string{"assertion": "anything", "plan": "team"}); resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("%s: %d", path, resp.StatusCode)
		}
	}
	if code, _ := l.entitlement(acme, "Bearer context-drop-server"); code != http.StatusServiceUnavailable {
		t.Fatalf("entitlement: %d", code)
	}
	if n := len(l.stripe.Calls()); n != 0 {
		t.Fatalf("Stripe was called %d times", n)
	}
}

// A deploy checks /health on Cloud Run, which keeps /healthz for itself, before anything is wired.
func TestHealthAnswersBeforeAnythingIsWired(t *testing.T) {
	l := newLab(t, false)
	for _, path := range []string{"/health", "/healthz"} {
		resp, err := http.Get(l.url + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d", path, resp.StatusCode)
		}
	}
}

func TestAnOwnerAssertionIsCheckedAndTakenOnce(t *testing.T) {
	l := newLab(t, true)
	for name, a := range map[string]string{
		"none":              "",
		"forged":            "not-one-context-drop-signed",
		"expired":           l.who.vouch("expired", "u_ada", acme, -time.Second),
		"good for too long": l.who.vouch("long", "u_ada", acme, time.Hour),
		"for no org":        l.who.vouch("noorg", "u_ada", identity.Org{ID: "acme"}, time.Minute),
		"from nobody":       l.who.vouch("nobody", "", acme, time.Minute),
	} {
		resp, _ := l.post("/v1/owner/checkout", map[string]string{"assertion": a, "plan": "team"})
		if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: %d", name, resp.StatusCode)
		}
	}
	// An assertion in the URL is not read.
	good := l.who.vouch("good", "u_ada", acme, time.Minute)
	if resp, _ := l.post("/v1/owner/checkout?assertion="+good, map[string]string{"plan": "team"}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("an assertion in the URL: %d", resp.StatusCode)
	}
	if n := len(l.stripe.Calls()); n != 0 {
		t.Fatalf("refused requests reached Stripe %d times", n)
	}
	// Posted as a form from the console, it sends the owner on to Stripe.
	resp, _ := l.post("/v1/owner/checkout", url.Values{"assertion": {good}, "plan": {"team"}})
	if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(resp.Header.Get("Location"), "https://checkout.stripe.test/") {
		t.Fatalf("checkout: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	cs := l.stripe.Posts("/v1/checkout/sessions")[0].Form
	if cs["success_url"] != console+"/?org=acme#billing" || cs["client_reference_id"] != acme.Key() {
		t.Fatalf("checkout session: %v", cs)
	}
	// The same assertion again is refused.
	if resp, _ := l.post("/v1/owner/checkout", url.Values{"assertion": {good}, "plan": {"team"}}); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("an assertion used twice: %d", resp.StatusCode)
	}
	// As JSON, the address comes back; asking again sends the owner to the same session.
	resp, out := l.post("/v1/owner/checkout", map[string]string{"assertion": l.who.vouch("again", "u_ada", acme, time.Minute), "plan": "team"})
	if link, _ := out["url"].(string); resp.StatusCode != http.StatusOK || !strings.HasPrefix(link, "https://checkout.stripe.test/") {
		t.Fatalf("JSON checkout: %d %v", resp.StatusCode, out)
	}
	if n := len(l.stripe.Sessions()); n != 1 {
		t.Fatalf("%d sessions", n)
	}
}

func TestAnOrgThatIsGoneOrRemadeHasNoBilling(t *testing.T) {
	l := newLab(t, true)
	l.who.gone[acme.Key()] = true
	if resp, _ := l.post("/v1/owner/checkout", map[string]string{"assertion": l.who.vouch("a", "u_ada", acme, time.Minute), "plan": "team"}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("checkout for an org that is gone: %d", resp.StatusCode)
	}
	if n := len(l.stripe.Calls()); n != 0 {
		t.Fatalf("Stripe was called %d times", n)
	}
	delete(l.who.gone, acme.Key())

	// acme pays; Stripe says so.
	if resp, _ := l.post("/v1/owner/checkout", map[string]string{"assertion": l.who.vouch("b", "u_ada", acme, time.Minute), "plan": "team"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("checkout: %d", resp.StatusCode)
	}
	session := l.stripe.Sessions()[0]["id"].(string)
	paid := stripetest.Event("evt_paid", "checkout.session.completed", l.stripe.Pay(session, "sub_1", time.Now().Add(30*24*time.Hour)))
	req, _ := http.NewRequest("POST", l.url+billing.WebhookPath, bytes.NewReader(paid))
	req.Header.Set("Stripe-Signature", stripetest.Sign(stripetest.WebhookSecret, time.Now(), paid))
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("webhook: %v %v", resp, err)
	}

	// Context Drop's server reads it; nobody else can.
	if code, _ := l.entitlement(acme, ""); code != http.StatusUnauthorized {
		t.Fatalf("an unauthenticated read: %d", code)
	}
	if code, _ := l.entitlement(acme, "Bearer someone"); code != http.StatusUnauthorized {
		t.Fatalf("an unknown caller: %d", code)
	}
	code, e := l.entitlement(acme, "Bearer context-drop-server")
	if code != http.StatusOK || e["active"] != true || e["plan"] != "team" || e["sandbox_seconds"] != float64(1260000) {
		t.Fatalf("acme's entitlement: %d %v", code, e)
	}
	// An org made later under the same ID is another org.
	remade := identity.Org{ID: "acme", Created: acme.Created.Add(time.Hour)}
	if code, e := l.entitlement(remade, "Bearer context-drop-server"); code != http.StatusOK || e["active"] != false {
		t.Fatalf("a new acme's entitlement: %d %v", code, e)
	}
	resp, st := l.post("/v1/owner/status", map[string]string{"assertion": l.who.vouch("c", "u_bob", remade, time.Minute)})
	if resp.StatusCode != http.StatusOK || st["active"] != false || st["customer"] != false {
		t.Fatalf("a new acme's status: %d %v", resp.StatusCode, st)
	}
	if code, _ := l.entitlement(identity.Org{ID: "acme"}, "Bearer context-drop-server"); code != http.StatusBadRequest {
		t.Fatalf("an org named without when it was made: %d", code)
	}
}

func TestOnlyTheConsoleCallsOwnerRoutesFromAPage(t *testing.T) {
	l := newLab(t, true)
	for _, route := range []string{"status", "checkout", "portal"} {
		for origin, want := range map[string]int{console: http.StatusNoContent, "https://evil.test": http.StatusForbidden} {
			req, _ := http.NewRequest("OPTIONS", l.url+"/v1/owner/"+route, nil)
			req.Header.Set("Origin", origin)
			req.Header.Set("Access-Control-Request-Method", "POST")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != want || (want == http.StatusNoContent && resp.Header.Get("Access-Control-Allow-Origin") != console) {
				t.Fatalf("preflight for %s from %s: %d %q", route, origin, resp.StatusCode, resp.Header.Get("Access-Control-Allow-Origin"))
			}
		}
	}
	resp, _ := l.post("/v1/owner/status", map[string]string{"assertion": l.who.vouch("s", "u_ada", acme, time.Minute)}, "Origin", "https://evil.test")
	if resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("another site may read the status: %q", resp.Header.Get("Access-Control-Allow-Origin"))
	}
	resp, _ = l.post("/v1/owner/status", map[string]string{"assertion": l.who.vouch("s2", "u_ada", acme, time.Minute)}, "Origin", console)
	if resp.Header.Get("Access-Control-Allow-Origin") != console {
		t.Fatalf("the console can't read the status: %q", resp.Header.Get("Access-Control-Allow-Origin"))
	}
}

func TestTheConsoleURLIsAnOrigin(t *testing.T) {
	d, _ := db.Open(filepath.Join(t.TempDir(), "b.db"))
	defer d.Close()
	for _, bad := range []string{"", "console.test", "https://console.test/app", "ftp://console.test"} {
		if _, err := New(Config{DB: d, Console: bad}); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestOrgKeysRoundTrip(t *testing.T) {
	o, err := identity.ParseKey(acme.Key())
	if err != nil || o.Key() != acme.Key() || !o.Created.Equal(acme.Created) {
		t.Fatalf("%v %v", o, err)
	}
	for _, bad := range []string{"acme", "acme@yesterday", "@2026-11-01T09:00:00Z", "a/b@2026-11-01T09:00:00Z"} {
		if _, err := identity.ParseKey(bad); err == nil {
			t.Fatalf("%q parsed", bad)
		}
	}
}

func TestAnAssertionUsedAgainIsRefusedNotAnError(t *testing.T) {
	l := newLab(t, true)
	a := l.who.vouch("twice", "u_ada", acme, time.Minute)
	if resp, _ := l.post("/v1/owner/status", map[string]string{"assertion": a}); resp.StatusCode != http.StatusOK {
		t.Fatalf("first: %d", resp.StatusCode)
	}
	if resp, _ := l.post("/v1/owner/status", map[string]string{"assertion": a}); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("again: %d", resp.StatusCode)
	}
}

func (l *lab) usage(body any, auth string) int {
	l.t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", l.url+"/v1/usage", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		l.t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestUsageComesOnlyFromContextDropAndIsTakenOnce(t *testing.T) {
	l := newLab(t, true)
	now := time.Now().UTC()
	u := map[string]any{"org": "acme", "created": acme.Created, "id": "hold_1", "seconds": 120, "at": now}
	if code := l.usage(u, ""); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated: %d", code)
	}
	if code := l.usage(u, "Bearer context-drop-server"); code != http.StatusOK {
		t.Fatalf("usage: %d", code)
	}
	if code := l.usage(u, "Bearer context-drop-server"); code != http.StatusOK {
		t.Fatalf("the same again: %d", code)
	}
	u["seconds"] = 121
	if code := l.usage(u, "Bearer context-drop-server"); code != http.StatusConflict {
		t.Fatalf("other figures: %d", code)
	}
	for name, bad := range map[string]map[string]any{
		"no org's creation": {"org": "acme", "id": "hold_2", "seconds": 5, "at": now},
		"no seconds":        {"org": "acme", "created": acme.Created, "id": "hold_3", "seconds": 0, "at": now},
	} {
		if code := l.usage(bad, "Bearer context-drop-server"); code != http.StatusBadRequest {
			t.Fatalf("%s: %d", name, code)
		}
	}
	if code := newLab(t, false).usage(u, "Bearer context-drop-server"); code != http.StatusServiceUnavailable {
		t.Fatalf("unwired: %d", code)
	}
}

func TestAnOwnerSetsTheOrgsLimit(t *testing.T) {
	l := newLab(t, true)
	resp, st := l.post("/v1/owner/limit", map[string]any{"assertion": l.who.vouch("l1", "u_ada", acme, time.Minute), "limit_cents": 20000})
	if resp.StatusCode != http.StatusOK || st["limit_cents"] != float64(20000) {
		t.Fatalf("set: %d %v", resp.StatusCode, st)
	}
	if resp, _ := l.post("/v1/owner/limit", map[string]any{"assertion": l.who.vouch("l2", "u_ada", acme, time.Minute), "limit_cents": billing.MaxLimitCents + 1}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("over the most: %d", resp.StatusCode)
	}
	if resp, _ := l.post("/v1/owner/limit", map[string]any{"assertion": l.who.vouch("l3", "u_ada", acme, time.Minute)}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("no limit: %d", resp.StatusCode)
	}
}

func TestOnlyContextDropSaysAnOrgWasDeleted(t *testing.T) {
	l := newLab(t, true)
	post := func(body any, auth string) int {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", l.url+"/v1/orgs/deleted", bytes.NewReader(b))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	body := map[string]any{"org": "acme", "created": acme.Created}
	if code := post(body, ""); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated: %d", code)
	}
	if code := post(body, "Bearer context-drop-server"); code != http.StatusConflict {
		t.Fatalf("an org still there: %d", code)
	}
	l.who.gone[acme.Key()] = true
	if code := post(body, "Bearer context-drop-server"); code != http.StatusOK {
		t.Fatalf("deleted: %d", code)
	}
	if code := post(map[string]any{"org": "acme"}, "Bearer context-drop-server"); code != http.StatusBadRequest {
		t.Fatalf("no creation time: %d", code)
	}
}

func TestPrepaidCheckoutRequiresOwnerAndManagedComputer(t *testing.T) {
	l := newBillingLab(t, true, &billing.Inference{})
	for assertion, want := range map[string]int{"invalid": 401, l.who.vouch("fresh", "ada", identity.Org{ID: "fresh", Created: time.Now()}, time.Minute): 409} {
		if r, _ := l.post("/v1/owner/inference", map[string]string{"assertion": assertion, "computer": "managed"}); r.StatusCode != want {
			t.Fatalf("got %d want %d", r.StatusCode, want)
		}
	}
}
