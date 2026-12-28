// Package logintest stands in for GitHub and Google sign-in in tests: one HTTP server that plays
// both, and approves each sign-in as whoever the test seated at the browser. Like the real ones, it
// only gives a token for a code it issued, to the app's secret, the same redirect URI, and the PKCE
// verifier that matches the challenge.
package logintest

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
)

// Person is an account at the provider.
type Person struct {
	// ID is the provider's own ID for the account; GitHub's are numbers.
	ID    string
	Email string
	Name  string
	// Verified says the provider checked the email.
	Verified bool
}

// Provider is the stand-in. GitHub is at URL with its API under /api; Google is under /google.
type Provider struct {
	*httptest.Server
	ClientID, ClientSecret string

	mu     sync.Mutex
	seated Person
	codes  map[string]grant
	tokens map[string]Person
}

type grant struct {
	person              Person
	challenge, redirect string
}

// New starts a provider.
func New() *Provider {
	p := &Provider{ClientID: "client-id", ClientSecret: "client-secret", codes: map[string]grant{}, tokens: map[string]Person{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /login/oauth/authorize", p.authorize)
	mux.HandleFunc("POST /login/oauth/access_token", p.token)
	mux.HandleFunc("GET /api/user", p.as(func(who Person) any {
		id, _ := strconv.ParseInt(who.ID, 10, 64)
		return map[string]any{"id": id, "login": "octo-" + who.ID, "name": who.Name}
	}))
	mux.HandleFunc("GET /api/user/emails", p.as(func(who Person) any {
		// A verified address that is not the primary one must not be taken for the account's.
		return []map[string]any{
			{"email": "old-" + who.ID + "@example.com", "primary": false, "verified": true},
			{"email": who.Email, "primary": true, "verified": who.Verified},
		}
	}))
	mux.HandleFunc("GET /google/auth", p.authorize)
	mux.HandleFunc("POST /google/token", p.token)
	mux.HandleFunc("GET /google/userinfo", p.as(func(who Person) any {
		return map[string]any{"sub": who.ID, "email": who.Email, "email_verified": who.Verified, "name": who.Name}
	}))
	p.Server = httptest.NewServer(mux)
	return p
}

// Seat puts a person at the browser: the next sign-ins are theirs. Nobody (the zero Person) says no
// at the provider instead.
func (p *Provider) Seat(who Person) {
	p.mu.Lock()
	p.seated = who
	p.mu.Unlock()
}

func token() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (p *Provider) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	back, err := url.Parse(q.Get("redirect_uri"))
	if err != nil || q.Get("client_id") != p.ClientID || q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" {
		http.Error(w, "bad authorization request", http.StatusBadRequest)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	out := url.Values{"state": {q.Get("state")}}
	if p.seated.ID == "" {
		out.Set("error", "access_denied")
	} else {
		code := token()
		p.codes[code] = grant{person: p.seated, challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri")}
		out.Set("code", code)
	}
	back.RawQuery = out.Encode()
	http.Redirect(w, r, back.String(), http.StatusFound)
}

func (p *Provider) token(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	g, ok := p.codes[r.FormValue("code")]
	delete(p.codes, r.FormValue("code")) // a code works once
	sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
	w.Header().Set("Content-Type", "application/json")
	if !ok || r.FormValue("client_id") != p.ClientID || r.FormValue("client_secret") != p.ClientSecret ||
		r.FormValue("redirect_uri") != g.redirect || base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "bad_verification_code"}) // with 200, as GitHub does
		return
	}
	tok := token()
	p.tokens[tok] = g.person
	_ = json.NewEncoder(w).Encode(map[string]string{"access_token": tok, "token_type": "bearer"})
}

// as answers an API call with what the token's owner would see.
func (p *Provider) as(view func(Person) any) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		who, ok := p.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		p.mu.Unlock()
		if !ok {
			http.Error(w, "bad credentials", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(view(who))
	}
}
