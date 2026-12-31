package orgserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/services/server/db"
)

// meter stands in for the billing of computers on the server's account: it holds what it is asked to, or
// refuses with refuse, and records what was settled and charged.
type meter struct {
	mu      sync.Mutex
	refuse  error
	held    []string
	settled map[string]int64
	charged []string
}

func (m *meter) Hold(_ context.Context, org, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.refuse != nil {
		return m.refuse
	}
	m.held = append(m.held, org+"/"+id)
	return nil
}

func (m *meter) Settle(_ context.Context, org, id string, seconds int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.settled == nil {
		m.settled = map[string]int64{}
	}
	m.settled[org+"/"+id] = seconds
	return nil
}

func (m *meter) Charge(_ context.Context, org, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.charged = append(m.charged, org+"/"+id)
	return nil
}

func (m *meter) state() (held []string, settled map[string]int64, charged []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]int64{}
	for k, v := range m.settled {
		out[k] = v
	}
	return slices.Clone(m.held), out, slices.Clone(m.charged)
}

func TestAnOrgIsBilledForItsAgentsComputerOnTheServersAccount(t *testing.T) {
	ext := newAgents(t, t.TempDir())
	m := &meter{}
	ext.Computers = m
	o := staffedOrg(t, ext)
	front := o.ops(t)
	ctx := context.Background()
	said := func(text, want string) {
		t.Helper()
		if _, err := o.c.Send(ctx, agentapi.SendRequest{Target: agentapi.Selector{ID: front}, Text: text}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, want, func() bool {
			res, err := o.c.Read(ctx, front, agentapi.ReadOptions{})
			return err == nil && slices.ContainsFunc(res.Entries, func(e agentapi.Entry) bool { return e.Text == want })
		})
	}
	said("run: make", "tool bash: ran make in e2b-server-key")
	waitFor(t, "the message's computer time settled", func() bool { _, s, _ := m.state(); return len(s) == 1 })
	held, settled, charged := m.state()
	if len(held) != 1 || settled[held[0]] != meteredSeconds || len(charged) != 0 {
		t.Fatalf("held %v, settled %v, charged %v", held, settled, charged)
	}
	if id := strings.TrimPrefix(held[0], "acme/"); len(id) > 64 || strings.Trim(id, "abcdefghijklmnopqrstuvwxyz0123456789") != "" {
		t.Fatalf("a hold billing will not take: %q", id)
	}
	// A message that uses no computer is held and settled at nothing.
	said("hello", "handled: hello")
	waitFor(t, "the second message settled", func() bool { _, s, _ := m.state(); return len(s) == 2 })
	held, settled, _ = m.state()
	if settled[held[1]] != 0 {
		t.Fatalf("settled %v", settled)
	}
	// An org that may not have its computer is told why, and nothing is held.
	m.mu.Lock()
	m.refuse = errors.New("the org has not set up billing for computers")
	m.mu.Unlock()
	said("run: make again", "tool bash: your computer is not available: the org has not set up billing for computers")
	if held, _, _ := m.state(); len(held) != 2 {
		t.Fatalf("held while refused: %v", held)
	}
	// One that cannot be counted, as when the worker fails it, is charged in full and tried again under a new hold.
	m.mu.Lock()
	m.refuse = nil
	m.mu.Unlock()
	fakeWorkerOf(t, ext).Down.Store(1)
	said("run: retry", "tool bash: ran retry in e2b-server-key")
	waitFor(t, "the retried message settled", func() bool { _, s, _ := m.state(); return len(s) == 3 })
	held, _, charged = m.state()
	if len(held) != 4 || len(charged) != 1 || charged[0] != held[2] || held[2] == held[3] {
		t.Fatalf("held %v, charged %v", held, charged)
	}
}

func TestAnOrgsOwnComputerIsNotBilled(t *testing.T) {
	ext := newAgents(t, t.TempDir())
	m := &meter{}
	ext.Computers = m
	o := staffedOrg(t, ext)
	front := o.ops(t)
	if err := o.c.Post(context.Background(), "agents/edit", hireapi.Settings{Name: "ops", E2BKey: "e2b-org-key"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := o.c.Send(context.Background(), agentapi.SendRequest{Target: agentapi.Selector{ID: front}, Text: "run: make"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the command to run", func() bool {
		res, err := o.c.Read(context.Background(), front, agentapi.ReadOptions{})
		return err == nil && slices.ContainsFunc(res.Entries, func(e agentapi.Entry) bool { return e.Text == "tool bash: ran make in e2b-org-key" })
	})
	if held, _, _ := m.state(); len(held) != 0 {
		t.Fatalf("held on the org's own account: %v", held)
	}
}

func TestOnlyBillingAsksWhetherAnOrgIsThere(t *testing.T) {
	l := newLab(t)
	l.server.BillingToken = "billing-secret"
	created, found, err := l.server.store.OrgCreated("lab")
	if err != nil || !found {
		t.Fatalf("lab: %v %v", found, err)
	}
	ask := func(org string, at time.Time, token string) (int, bool) {
		req, _ := http.NewRequest(http.MethodGet, l.srv.URL+"/v1/billing/orgs/"+org+"?created="+at.UTC().Format(time.RFC3339Nano), nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out struct{ Exists bool }
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out.Exists
	}
	if code, _ := ask("lab", created, ""); code != http.StatusUnauthorized {
		t.Fatalf("without the secret: %d", code)
	}
	if code, _ := ask("lab", created, "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("with another secret: %d", code)
	}
	if code, there := ask("lab", created, "billing-secret"); code != http.StatusOK || !there {
		t.Fatalf("lab: %d %v", code, there)
	}
	// Another org made under the name later is not the one billing knows.
	if _, there := ask("lab", created.Add(time.Second), "billing-secret"); there {
		t.Fatal("another lab is the one billing knows")
	}
	if _, there := ask("nobody", created, "billing-secret"); there {
		t.Fatal("an org never made is there")
	}
	// With no secret set, billing has no way in.
	l.server.BillingToken = ""
	if code, _ := ask("lab", created, ""); code != http.StatusUnauthorized {
		t.Fatalf("with none set: %d", code)
	}
}

func TestBillingsStepRunsInTheOrgsDeletion(t *testing.T) {
	l := newLab(t)
	created, _, _ := l.server.store.OrgCreated("lab")
	var inTx string
	l.server.OrgDeleting = func(tx *db.Tx, org string, at time.Time) error {
		// The org's row is still there: the step runs before the deletion commits.
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM orgs WHERE id = ?`, org).Scan(&n); err != nil || n != 1 {
			return errors.New("not in the deletion's transaction")
		}
		inTx = org + "@" + at.Format(time.RFC3339Nano)
		return nil
	}
	told := ""
	l.server.OrgDeleted = func(org string) { told = org }
	if code := l.ada.call("DELETE", "org?org=lab", true, map[string]string{"name": "lab"}, nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d", code)
	}
	if inTx != "lab@"+created.Format(time.RFC3339Nano) || told != "lab" {
		t.Fatalf("in the transaction %q, told after %q", inTx, told)
	}
}

func TestAnOrgIsNotDeletedWhenBillingsStepFails(t *testing.T) {
	l := newLab(t)
	l.server.OrgDeleting = func(*db.Tx, string, time.Time) error { return errors.New("database down") }
	l.server.OrgDeleted = func(string) { t.Error("told of a deletion that failed") }
	if code := l.ada.call("DELETE", "org?org=lab", true, map[string]string{"name": "lab"}, nil); code == http.StatusNoContent {
		t.Fatal("deleted")
	}
	if _, found, _ := l.server.store.OrgCreated("lab"); !found {
		t.Fatal("the org is gone")
	}
}

func TestOnlyAnOwnerIsVouchedForToBilling(t *testing.T) {
	l := newLab(t)
	var st webState
	// Without the billing service, there is no billing to manage.
	if code := l.ada.call("POST", "billing/assertion?org=lab", true, nil, nil); code != http.StatusNotFound {
		t.Fatalf("with no billing service: %d", code)
	}
	if l.ada.call("GET", "state?org=lab", true, nil, &st); st.Billing {
		t.Fatal("billing offered with no billing service")
	}
	l.server.BillingToken, l.server.BillingURL = "shared", "https://billing.test/"
	var got struct{ Assertion, URL string }
	if code := l.ada.call("POST", "billing/assertion?org=lab", true, nil, &got); code != http.StatusOK || got.URL != "https://billing.test" {
		t.Fatalf("the owner: %d %+v", code, got)
	}
	// It says who, which org (by when it was made), once, briefly, and for billing alone.
	body, sig, _ := strings.Cut(strings.TrimPrefix(got.Assertion, "v1."), ".")
	raw, _ := base64.RawURLEncoding.DecodeString(body)
	var a assertion
	if err := json.Unmarshal(raw, &a); err != nil {
		t.Fatal(err)
	}
	created, _, _ := l.server.store.OrgCreated("lab")
	left := time.Until(time.Unix(a.Expires, 0))
	if a.Audience != "billing" || a.Org != "lab" || a.Created != created.UTC().Format(time.RFC3339Nano) || a.User == "" || len(a.Nonce) != 32 ||
		left <= 0 || left > assertionLife {
		t.Fatalf("assertion: %+v", a)
	}
	if again, _ := signAssertion("shared", a); again != got.Assertion || sig == "" {
		t.Fatal("not signed as billing checks")
	}
	if l.ada.call("GET", "state?org=lab", true, nil, &st); !st.Billing {
		t.Fatal("billing not offered to the owner")
	}
	// A member is not vouched for, nor offered it.
	if code := l.bob.call("POST", "billing/assertion?org=lab", true, nil, nil); code != http.StatusForbidden {
		t.Fatalf("a member: %d", code)
	}
	if st = (webState{}); l.bob.call("GET", "state?org=lab", true, nil, &st) != http.StatusOK || st.Billing {
		t.Fatal("billing offered to a member")
	}
	// The console's page may call the billing service, and nothing else new.
	resp, err := l.ada.c.Get(l.srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "connect-src 'self' https://billing.test;") || !strings.Contains(csp, "form-action 'none'") {
		t.Fatalf("policy: %s", csp)
	}
}

// TestAnOwnerAssertionIsSignedAsBillingChecksIt signs the statement billing's own test checks
// (services/billing/internal/identity), to the same string, so the two can't drift apart.
func TestAnOwnerAssertionIsSignedAsBillingChecksIt(t *testing.T) {
	got, err := signAssertion("shared", assertion{Audience: "billing", User: "usr_ada", Org: "acme", Created: "2026-03-01T09:30:00.123456789Z", Nonce: "n1", Expires: 1797200000})
	want := "v1.eyJhdWQiOiJiaWxsaW5nIiwidXNlciI6InVzcl9hZGEiLCJvcmciOiJhY21lIiwiY3JlYXRlZCI6IjIwMjYtMDMtMDFUMDk6MzA6MDAuMTIzNDU2Nzg5WiIsIm5vbmNlIjoibjEiLCJleHAiOjE3OTcyMDAwMDB9.nKG5wUKQLiy5kNuI78Su6bUg1wbqG8T22fViw_D4pPQ"
	if err != nil || got != want {
		t.Fatalf("signed %s, %v", got, err)
	}
}
