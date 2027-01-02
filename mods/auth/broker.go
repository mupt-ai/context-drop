package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"contextdrop.dev/context-drop/modkit"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

// GoogleBrokerLogin is a public, PKCE-only client. It never receives a Google token.
func GoogleBrokerLogin(origin, broker string) (*Login, error) {
	if tenantSlug(origin) == "" || broker != brokerOrigin {
		return nil, errors.New("invalid Google broker or tenant origin")
	}
	return &Login{Name: "google", ClientID: origin, AuthURL: broker + "/auth/broker/start", TokenURL: broker + "/auth/broker/redeem", Scope: "openid email profile", brokered: true}, nil
}

const brokerOrigin = "https://console.contextdrop.dev"
const directoryOrigin = "https://native-02.native.contextdrop.dev"
const brokerCookie = "__Host-cdrop-broker"

var tenantURL = regexp.MustCompile(`^https://([a-z][a-z0-9-]{1,30}[a-z0-9])[.]cdrop[.]dev$`)
var nonce = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

type pendingLogin struct{ Origin, State, Challenge string }
type handoff struct{ Origin, Subject, Email, Name, Avatar string }
type redemption struct{ Origin, Code, Verifier string }

func tenantSlug(origin string) string {
	m := tenantURL.FindStringSubmatch(origin)
	if len(m) != 2 || strings.Contains(m[1], "--") {
		return ""
	}
	switch m[1] {
	case "app", "www", "console", "docs":
		return ""
	}
	return m[1]
}

// The directory is authoritative. Never dereference an origin supplied by a browser.
func (l *Login) ready(ctx context.Context, origin string) bool {
	slug := tenantSlug(origin)
	if slug == "" {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, "GET", directoryOrigin+"/.well-known/cdrop/tenants/"+slug, nil)
	if err != nil {
		return false
	}
	var out struct {
		Origin string `json:"origin"`
	}
	return l.brokerRequest(req, &out) == nil && out.Origin == origin
}

func (l *Login) brokerRequest(req *http.Request, out any) error {
	client := http.Client{Transport: l.Transport, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return denied
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return denied
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16385))
	if err != nil || len(b) > 16384 || json.Unmarshal(b, out) != nil {
		return denied
	}
	return nil
}

func (l *Login) exchange(ctx context.Context, code, verifier, redirect string) (identity, error) {
	if !l.brokered {
		token, err := l.token(ctx, code, verifier, redirect)
		if err != nil {
			return identity{}, err
		}
		return l.who(ctx, token)
	}
	if !nonce.MatchString(code) {
		return identity{}, denied
	}
	raw, _ := json.Marshal(redemption{l.ClientID, code, verifier})
	req, err := http.NewRequestWithContext(ctx, "POST", l.TokenURL, bytes.NewReader(raw))
	if err != nil {
		return identity{}, denied
	}
	req.Header.Set("Content-Type", "application/json")
	var id handoff
	if l.brokerRequest(req, &id) != nil || id.Origin != l.ClientID || id.Email == "" || id.Subject == "" {
		return identity{}, denied
	}
	return identity{subject: id.Subject, email: id.Email, name: id.Name, avatar: id.Avatar}, nil
}

func privateResponse(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

func (cfg Config) brokerStart(l *Login) handler {
	return func(ctx modkit.Context, w http.ResponseWriter, r *http.Request) {
		privateResponse(w)
		q := r.URL.Query()
		pending := pendingLogin{q.Get("client_id"), q.Get("state"), q.Get("code_challenge")}
		if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || !nonce.MatchString(pending.State) || !nonce.MatchString(pending.Challenge) || q.Get("redirect_uri") != pending.Origin+"/auth/google/callback" || !l.ready(ctx, pending.Origin) {
			w.WriteHeader(403)
			return
		}
		state, verifier := "broker."+secret(), secret()
		payload, _ := json.Marshal(pending)
		_, err := storage.Query[string](ctx, "begin", args{"proof": hash(state + "." + verifier), "next": string(payload)})
		if err != nil {
			w.WriteHeader(503)
			return
		}
		http.SetCookie(w, cfg.cookie(brokerCookie, verifier, 600))
		cfg.authorize(w, r, l, state, verifier)
	}
}

func (cfg Config) brokerCallback(ctx modkit.Context, w http.ResponseWriter, r *http.Request, l *Login) {
	privateResponse(w)
	q := r.URL.Query()
	state := q.Get("state")
	cookie, err := r.Cookie(brokerCookie)
	if err != nil || !nonce.MatchString(cookie.Value) || !nonce.MatchString(strings.TrimPrefix(state, "broker.")) {
		w.WriteHeader(400)
		return
	}
	raw, err := one[string](ctx, "finish", args{"proof": hash(state + "." + cookie.Value)})
	var p pendingLogin
	if err != nil || json.Unmarshal([]byte(raw), &p) != nil {
		w.WriteHeader(400)
		return
	}
	http.SetCookie(w, cfg.cookie(brokerCookie, "", -1))
	if q.Get("code") == "" || q.Has("error") || !l.ready(ctx, p.Origin) {
		w.WriteHeader(403)
		return
	}
	who, err := l.exchange(ctx, q.Get("code"), cookie.Value, cfg.redirect(l))
	if err != nil {
		w.WriteHeader(403)
		return
	}
	code := secret()
	payload, _ := json.Marshal(handoff{p.Origin, who.subject, who.email, who.name, who.avatar})
	_, err = storage.Query[string](ctx, "handoff", args{"proof": proof(p.Origin, code, p.Challenge), "next": string(payload)})
	if err != nil {
		w.WriteHeader(503)
		return
	}
	http.Redirect(w, r, p.Origin+"/auth/google/callback?"+url.Values{"state": {p.State}, "code": {code}}.Encode(), 302)
}

func proof(origin, code, challenge string) string {
	return hash("handoff." + origin + "." + code + "." + challenge)
}

func (l *Login) redeem(ctx modkit.Context, w http.ResponseWriter, r *http.Request) {
	privateResponse(w)
	var in redemption
	r.Body = http.MaxBytesReader(w, r.Body, 2048)
	if !decode(r, &in) || !nonce.MatchString(in.Code) || !nonce.MatchString(in.Verifier) || !tenantURL.MatchString(in.Origin) {
		w.WriteHeader(400)
		return
	}
	// DELETE RETURNING consumes this code atomically, without exposing any Google bearer.
	payload, err := one[string](ctx, "finish", args{"proof": proof(in.Origin, in.Code, hash(in.Verifier))})
	if err != nil || !l.ready(ctx, in.Origin) {
		w.WriteHeader(403)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, payload)
}
