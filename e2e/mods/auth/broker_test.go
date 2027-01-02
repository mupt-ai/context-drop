package auth_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/e2e/mods/internal/demo"
	"contextdrop.dev/context-drop/mods/auth"
)

type brokerTransport func(*http.Request) (*http.Response, error)

func (f brokerTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGoogleBroker(t *testing.T) {
	const console = "https://console.contextdrop.dev"
	const origin = "https://orchard.cdrop.dev"
	p := &provider{email: "owner@example.com", subject: "123", verified: true}
	google := auth.GoogleLogin("console-client", "only-at-console")
	ready := false
	google.Transport = brokerTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "native-02.native.contextdrop.dev" && r.URL.Path == "/.well-known/cdrop/tenants/orchard" {
			if !ready {
				return &http.Response{StatusCode: 404, Body: http.NoBody}, nil
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"origin":"https://orchard.cdrop.dev"}`))}, nil
		}
		return p.RoundTrip(r)
	})
	broker := install(t, demo.FreshDatabase(t), "broker", auth.Config{GoogleBroker: true, PublicURL: console, Logins: []*auth.Login{google}})
	tenantLogin, err := auth.GoogleBrokerLogin(origin, console)
	if err != nil {
		t.Fatal(err)
	}
	var captured string
	tenantLogin.Transport = brokerTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != console+"/auth/broker/redeem" || r.Method != "POST" {
			return nil, fmt.Errorf("unexpected tenant request")
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		captured = string(raw)
		return request(broker, r.URL.Path, captured, "", nil, "").Result(), nil
	})
	tenant := install(t, demo.FreshDatabase(t), "tenant", auth.Config{PublicURL: origin, OwnerEmail: p.email, Logins: []*auth.Login{tenantLogin}})
	location := func(w *httptest.ResponseRecorder) *url.URL {
		t.Helper()
		check(t, w, 302)
		u, err := w.Result().Location()
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	start := request(tenant, "/auth/google/start?next=/console/", "", "", nil, "")
	u := location(start)
	if u.Host != "console.contextdrop.dev" || u.Path != "/auth/broker/start" {
		t.Fatal("wrong broker")
	}
	check(t, request(broker, u.RequestURI(), "", "", nil, ""), 403)
	ready = true
	begin := request(broker, u.RequestURI(), "", "", nil, "")
	q := location(begin).Query()
	if q.Get("redirect_uri") != console+"/auth/google/callback" || q.Get("client_id") != "console-client" {
		t.Fatal("wrong provider redirect")
	}
	p.challenge = q.Get("code_challenge")
	callback := "/auth/google/callback?code=ok&state=" + q.Get("state")
	cookie := begin.Result().Cookies()[0]
	check(t, request(broker, callback, "", "", nil, ""), 400)
	done := request(broker, callback, "", "", cookie, "")
	redirect := location(done)
	if redirect.Host != "orchard.cdrop.dev" || redirect.Path != "/auth/google/callback" || len(redirect.Query()) != 2 || redirect.Query().Get("state") != u.Query().Get("state") {
		t.Fatal("wrong handoff")
	}
	check(t, request(broker, callback, "", "", cookie, ""), 400)
	verifier := start.Result().Cookies()[0]
	code := redirect.Query().Get("code")
	for _, wrong := range []string{fmt.Sprintf(`{"origin":"https://different.cdrop.dev","code":%q,"verifier":%q}`, code, verifier.Value), fmt.Sprintf(`{"origin":%q,"code":%q,"verifier":%q}`, origin, code, strings.Repeat("x", 43))} {
		check(t, request(broker, "/auth/broker/redeem", wrong, "", nil, ""), 403)
	}
	finish := request(tenant, redirect.RequestURI(), "", "", verifier, "")
	if location(finish).String() != "/console/" {
		t.Fatal("wrong next")
	}
	check(t, request(broker, "/auth/broker/redeem", captured, "", nil, ""), 403)
	for _, c := range finish.Result().Cookies() {
		if c.Name == auth.SessionCookie && c.Domain == "" && c.Secure && c.HttpOnly {
			check(t, request(tenant, "/auth/session", "", "", c, ""), 200)
			check(t, request(broker, "/auth/session", "", "", c, ""), 401)
			return
		}
	}
	t.Fatal("missing tenant session")
}
