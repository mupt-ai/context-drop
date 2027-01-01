package auth_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/e2e/mods/internal/demo"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/auth"
	"contextdrop.dev/context-drop/mods/auth/api"
	"contextdrop.dev/context-drop/mods/people"
	"contextdrop.dev/context-drop/mods/storage"
	"github.com/jackc/pgx/v5"
)

const origin = "https://org.example"

type provider struct {
	email, subject, challenge string
	verified                  bool
}

func (p *provider) RoundTrip(r *http.Request) (*http.Response, error) {
	var body string
	switch r.URL.Path {
	case "/token", "/login/oauth/access_token":
		if err := r.ParseForm(); err != nil {
			return nil, err
		}
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if base64.RawURLEncoding.EncodeToString(sum[:]) != p.challenge || r.PostForm.Get("code") != "ok" {
			return nil, fmt.Errorf("invalid PKCE or code")
		}
		body = `{"access_token":"fixture"}`
	case "/v1/userinfo":
		body = fmt.Sprintf(`{"sub":%q,"email":%q,"name":"Ada","email_verified":%t}`, p.subject, p.email, p.verified)
	case "/user":
		body = `{"id":17,"login":"ada","avatar_url":"https://example.org/avatar"}`
	case "/user/emails":
		body = fmt.Sprintf(`[{"email":%q,"primary":true,"verified":%t}]`, p.email, p.verified)
	default:
		return nil, fmt.Errorf("unexpected provider path")
	}
	if r.Method == "GET" && r.Header.Get("Authorization") != "Bearer fixture" {
		return nil, fmt.Errorf("missing provider bearer")
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
}

func install(t *testing.T, db, org string, cfg auth.Config) *modkit.Host {
	t.Helper()
	var h *modkit.Host
	relay := core.New(core.Config{
		Authenticate: func(ctx context.Context, token string) (core.Identity, error) {
			return auth.Authenticate(ctx, h, token)
		},
		Authorize: func(_ context.Context, _ core.Identity, a core.Access) bool {
			return a.Caller.Provider || strings.HasPrefix(a.Name, "auth.") || len(a.Via) > 0
		},
	})
	h = modkit.NewHost(relay, org)
	t.Cleanup(func() {
		if err := h.Close(); err != nil {
			t.Error(err)
		}
		relay.Close()
	})
	store := storage.Postgres(db, org, storage.Schema{Mod: "auth", Migrations: auth.Migrations(), Statements: auth.Statements()},
		storage.Schema{Mod: "people", Migrations: people.Migrations(), Statements: people.Statements()})
	if err := h.Install(store, people.Mod(), auth.Mod(cfg)); err != nil {
		t.Fatal(err)
	}
	return h
}

func request(h *modkit.Host, path, body, token string, cookie *http.Cookie, from string) *httptest.ResponseRecorder {
	method := "GET"
	if body != "" {
		method = "POST"
	}
	r := httptest.NewRequest(method, origin+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if strings.HasPrefix(body, "code=") {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if cookie != nil {
		r.AddCookie(cookie)
	}
	if from != "" {
		r.Header.Set("Origin", from)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func check(t *testing.T, w *httptest.ResponseRecorder, status int) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("want %d got %d: %s", status, w.Code, w.Body)
	}
}
func read[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	check(t, w, 200)
	var out T
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}
func beginLogin(t *testing.T, h *modkit.Host, p *provider, name string) func() *httptest.ResponseRecorder {
	t.Helper()
	start := request(h, "/auth/"+name+"/start?next=/auth/device", "", "", nil, "")
	check(t, start, 302)
	loc, err := url.Parse(start.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	q := loc.Query()
	p.challenge = q.Get("code_challenge")
	path := "/auth/" + name + "/callback"
	if q.Get("redirect_uri") != origin+path || q.Get("code_challenge_method") != "S256" {
		t.Fatal(q)
	}
	cookie := start.Result().Cookies()[0]
	path += "?code=ok&state=" + q.Get("state")
	check(t, request(h, path, "", "", nil, ""), 400)
	check(t, request(h, path+"x", "", "", cookie, ""), 400)
	return func() *httptest.ResponseRecorder { return request(h, path, "", "", cookie, "") }
}

func login(t *testing.T, h *modkit.Host, p *provider, name string, status int) *http.Cookie {
	t.Helper()
	callback := beginLogin(t, h, p, name)
	cb := callback()
	check(t, cb, status)
	check(t, callback(), 400)
	if status != 302 {
		return nil
	}
	if cb.Header().Get("Location") != "/auth/device" {
		t.Fatal("lost next")
	}
	for _, c := range cb.Result().Cookies() {
		if c.Name == auth.SessionCookie && c.HttpOnly && c.Secure && c.MaxAge > 0 {
			return c
		}
	}
	t.Fatal("missing session")
	return nil
}

func invoke(h *modkit.Host, token, name, input string) *httptest.ResponseRecorder {
	return request(h, "/invoke", fmt.Sprintf(`{"name":%q,"input":%s}`, name, input), token, nil, "")
}

func TestAuth(t *testing.T) {
	db := demo.FreshDatabase(t)
	ctx := t.Context()
	p := &provider{email: "Ada@example.org", subject: "1"}
	google, github := auth.GoogleLogin("fake", "fake"), auth.GitHubLogin("fake", "fake", "", "")
	google.Transport = p
	github.Transport = p
	var revoked []string
	cfg := auth.Config{PublicURL: origin, Logins: []*auth.Login{google, github}, OwnerEmail: "ada@example.org", AllowSignup: true,
		OnRevoke: func(id string) { revoked = append(revoked, id) }}
	h := install(t, db, "alpha", cfg)
	login(t, h, p, "google", 403)
	login(t, h, p, "github", 403)
	p.verified = true
	p.email = "other@example.org"
	login(t, h, p, "google", 403)
	p.email = "Ada@example.org"
	s := login(t, h, p, "google", 302)
	owner, err := auth.Inspect(ctx, h, s.Value)
	if err != nil || !owner.Owner || owner.IdentityID != "person:"+owner.PersonID {
		t.Fatal(owner, err)
	}
	linked := login(t, h, p, "github", 302)
	profile := read[struct{ Person people.Person }](t, request(h, "/auth/session", "", "", linked, ""))
	if profile.Person.ID != owner.PersonID || profile.Person.Email != "ada@example.org" || profile.Person.AvatarURL == "" {
		t.Fatal(profile)
	}
	p.email = "member@example.org"
	p.subject = "2"
	member := login(t, h, p, "google", 302)
	other, err := auth.Inspect(ctx, h, member.Value)
	if err != nil || other.Owner || other.PersonID == owner.PersonID {
		t.Fatal(other, err)
	}
	if _, err := auth.Inspect(ctx, install(t, db, "beta", cfg), s.Value); err == nil {
		t.Fatal("namespace crossed")
	}
	key := read[struct{ Result api.Issued }](t, invoke(h, s.Value, api.CreateKeyMethod, `{"label":"testing"}`)).Result
	id, err := auth.Authenticate(ctx, h, key.Token)
	if err != nil || id.Namespace != "alpha" || id.ID != "key:"+key.Credential.ID || id.Provider {
		t.Fatal(id, err)
	}
	check(t, invoke(h, key.Token, api.CreateKeyMethod, `{"label":"nested"}`), 403)
	list := read[struct{ Result []api.Credential }](t, invoke(h, s.Value, api.ListCredentialsMethod, "{}"))
	if len(list.Result) != 3 {
		t.Fatal(list)
	}
	revoke := fmt.Sprintf(`{"id":%q}`, key.Credential.ID)
	check(t, invoke(h, member.Value, api.RevokeMethod, revoke), 403)
	check(t, invoke(h, s.Value, api.RevokeMethod, revoke), 200)
	check(t, invoke(h, key.Token, api.ListCredentialsMethod, "{}"), 401)
	agent, err := auth.IssueAgent(ctx, h, owner.PersonID, "worker", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := auth.ByIdentity(ctx, h, "agent:worker"); err != nil || got.ID != agent.Credential.ID {
		t.Fatal(got, err)
	}
	if err := auth.Revoke(ctx, h, agent.Credential.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.ByIdentity(ctx, h, "agent:worker"); err == nil {
		t.Fatal("revoked agent")
	}
	t.Run("retry after metadata storage failure", func(t *testing.T) {
		ctx := t.Context()
		dbConn, err := pgx.Connect(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		defer dbConn.Close(context.Background())
		schema := storage.SchemaName("alpha", "auth")
		if _, err := dbConn.Exec(ctx, "ALTER VIEW "+schema+".metadata RENAME TO metadata_unavailable"); err != nil {
			t.Fatal(err)
		}
		_, issueErr := auth.IssueAgent(ctx, h, owner.PersonID, "retry", time.Hour)
		if _, err := dbConn.Exec(ctx, "ALTER VIEW "+schema+".metadata_unavailable RENAME TO metadata"); err != nil {
			t.Fatal(err)
		}
		if issueErr == nil {
			t.Fatal("issuance did not report failed metadata read")
		}
		if _, err := auth.IssueAgent(ctx, h, owner.PersonID, "retry", time.Hour); err != nil {
			t.Fatal("issuance could not retry after metadata recovered", err)
		}
	})
	check(t, request(h, "/auth/logout", "{}", "", s, "https://other.example"), 403)
	check(t, request(h, "/auth/logout", "{}", "", s, origin), 204)
	check(t, request(h, "/auth/session", "", "", s, ""), 401)
	if strings.Join(revoked, ",") != strings.Join([]string{id.ID, "agent:worker", owner.IdentityID}, ",") {
		t.Fatal(revoked)
	}
	short, err := auth.IssueAgent(ctx, h, owner.PersonID, "short", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Until(short.Credential.ExpiresAt) + 50*time.Millisecond)
	if _, err := auth.Authenticate(ctx, h, short.Token); err == nil {
		t.Fatal("expired agent")
	}
	fresh, err := auth.IssueAgent(ctx, h, owner.PersonID, "short", time.Hour)
	if err != nil || fresh.Credential.ID == short.Credential.ID {
		t.Fatal("renew expired agent", err)
	}
	if _, err := auth.IssueAgent(ctx, h, owner.PersonID, "short", time.Hour); err == nil {
		t.Fatal("duplicate active agent")
	}
	if _, err := auth.Authenticate(ctx, h, short.Token); err == nil {
		t.Fatal("expired token revived")
	}
}

func TestDevice(t *testing.T) {
	db := demo.FreshDatabase(t)
	p := &provider{email: "test@example.org", subject: "test", verified: true}
	google := auth.GoogleLogin("fake", "fake")
	google.Transport = p
	cfg := auth.Config{PublicURL: origin, Logins: []*auth.Login{google}}
	h := install(t, db, "devices", cfg)
	if !strings.Contains(request(h, "/auth/device", "", "", nil, "").Body.String(), "/auth/google/start") {
		t.Fatal("no login")
	}
	s := login(t, h, p, "google", 302)
	if !strings.Contains(request(h, "/auth/device", "", "", s, "").Body.String(), "/auth/device/approve") {
		t.Fatal("no form")
	}
	start := read[struct{ Code, Poll string }](t, request(h, "/auth/device/start", `{"machine":"laptop"}`, "", nil, ""))
	poll := func() *httptest.ResponseRecorder {
		return request(h, "/auth/device/poll", fmt.Sprintf(`{"poll":%q}`, start.Poll), "", nil, "")
	}
	if read[struct{ Approved bool }](t, poll()).Approved {
		t.Fatal("early approval")
	}
	approve := func(cookie *http.Cookie, from string) *httptest.ResponseRecorder {
		return request(h, "/auth/device/approve", "code="+strings.ToLower(start.Code), "", cookie, from)
	}
	check(t, approve(nil, origin), 401)
	check(t, approve(s, "https://elsewhere.example"), 403)
	check(t, approve(s, origin), 200)
	check(t, approve(s, origin), 400)
	var wg sync.WaitGroup
	results := make(chan *httptest.ResponseRecorder, 6)
	for range cap(results) {
		wg.Go(func() { results <- poll() })
	}
	wg.Wait()
	close(results)
	var token string
	for w := range results {
		if w.Code == 409 {
			continue
		}
		got := read[struct {
			Approved   bool
			Credential string
		}](t, w)
		if token != "" || !got.Approved || got.Credential == "" {
			t.Fatal("expected one success")
		}
		token = got.Credential
	}
	second := install(t, db, "devices", cfg)
	machine, err := auth.Authenticate(t.Context(), second, token)
	if err != nil || !strings.HasPrefix(machine.ID, "machine:") {
		t.Fatal(machine, err)
	}
	c, err := auth.ByIdentity(t.Context(), second, machine.ID)
	if err != nil || c.Label != "laptop" {
		t.Fatal(c, err)
	}
	// A hostname is a display label. Independent approvals must mint distinct IDs.
	start = read[struct{ Code, Poll string }](t, request(h, "/auth/device/start", `{"machine":"laptop"}`, "", nil, ""))
	check(t, approve(s, origin), 200)
	next := read[struct{ Credential string }](t, poll())
	peer, err := auth.Authenticate(t.Context(), second, next.Credential)
	if err != nil || peer.ID == machine.ID {
		t.Fatal("same hostname", peer, err)
	}
	if err := auth.Revoke(t.Context(), second, c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.Authenticate(t.Context(), h, token); err == nil {
		t.Fatal("revoked machine")
	}
}
