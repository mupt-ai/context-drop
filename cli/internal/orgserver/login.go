package orgserver

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// People sign in to the dashboard through an OAuth app at GitHub or Google. The server asks only who
// they are: it keeps their verified email and name, and no provider token.

// Login is one way to sign in.
type Login struct {
	// Name is "github" or "google"; it is in the callback URL, /auth/NAME/callback.
	Name                   string
	ClientID, ClientSecret string
	// AuthURL is where the person approves, and TokenURL trades the code that comes back for a token.
	AuthURL, TokenURL string
	// UserURL says who the token is for: GitHub's API root, or Google's userinfo endpoint.
	UserURL string
	Scope   string
}

// GitHubLogin signs people in with a GitHub OAuth app. web and api are GitHub's origin and its API
// root; empty means github.com. GitHub Enterprise Server has its own: https://HOST and https://HOST/api/v3.
func GitHubLogin(clientID, clientSecret, web, api string) *Login {
	if web == "" {
		web = "https://github.com"
	}
	if api == "" {
		api = "https://api.github.com"
	}
	web, api = strings.TrimRight(web, "/"), strings.TrimRight(api, "/")
	return &Login{Name: "github", ClientID: clientID, ClientSecret: clientSecret,
		AuthURL: web + "/login/oauth/authorize", TokenURL: web + "/login/oauth/access_token", UserURL: api, Scope: "user:email"}
}

// GoogleLogin signs people in with a Google OAuth client.
func GoogleLogin(clientID, clientSecret string) *Login {
	return &Login{Name: "google", ClientID: clientID, ClientSecret: clientSecret,
		AuthURL: "https://accounts.google.com/o/oauth2/v2/auth", TokenURL: "https://oauth2.googleapis.com/token",
		UserURL: "https://openidconnect.googleapis.com/v1/userinfo", Scope: "openid email profile"}
}

// errUnverified means the provider has no verified email for the account, so it cannot be matched to a person.
var errUnverified = errors.New("the account has no verified email")

var loginHTTP = &http.Client{Timeout: 15 * time.Second}

// identity is who signed in at a provider. The email is one the provider verified.
type identity struct {
	subject, email, name string
}

// token trades the code a provider sent back for an access token.
func (l *Login) token(ctx context.Context, code, verifier, redirect string) (string, error) {
	form := url.Values{"grant_type": {"authorization_code"}, "client_id": {l.ClientID}, "client_secret": {l.ClientSecret},
		"code": {code}, "code_verifier": {verifier}, "redirect_uri": {redirect}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var out struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	// GitHub answers a refused code with 200 and an error in the body.
	if err := l.fetch(req, &out); err != nil && out.Error == "" {
		return "", err
	}
	if out.AccessToken == "" {
		return "", fmt.Errorf("%s gave no token: %s %s", l.Name, out.Error, out.Description)
	}
	return out.AccessToken, nil
}

// fetch sends a request to the provider and reads its JSON answer into out, which is filled even
// when the status is an error.
func (l *Login) fetch(req *http.Request, out any) error {
	req.Header.Set("Accept", "application/json")
	resp, err := loginHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	_ = json.Unmarshal(raw, out)
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: %s", l.Name, req.URL.Path, resp.Status)
	}
	return nil
}

func (l *Login) get(ctx context.Context, url, token string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return l.fetch(req, out)
}

// who reads the account a token is for.
func (l *Login) who(ctx context.Context, token string) (identity, error) {
	if l.Name == "google" {
		var u struct {
			Sub      string `json:"sub"`
			Email    string `json:"email"`
			Verified bool   `json:"email_verified"`
			Name     string `json:"name"`
		}
		if err := l.get(ctx, l.UserURL, token, &u); err != nil {
			return identity{}, err
		}
		if u.Sub == "" {
			return identity{}, errors.New("google named no account")
		}
		if u.Email == "" || !u.Verified {
			return identity{}, errUnverified
		}
		return identity{subject: u.Sub, email: u.Email, name: u.Name}, nil
	}
	var u struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Name  string `json:"name"`
	}
	if err := l.get(ctx, l.UserURL+"/user", token, &u); err != nil {
		return identity{}, err
	}
	if u.ID == 0 {
		return identity{}, errors.New("github named no account")
	}
	var emails []struct {
		Email    string `json:"email"`
		Primary  bool   `json:"primary"`
		Verified bool   `json:"verified"`
	}
	if err := l.get(ctx, l.UserURL+"/user/emails", token, &emails); err != nil {
		return identity{}, err
	}
	for _, e := range emails {
		if e.Primary && e.Verified {
			name := u.Name
			if name == "" {
				name = u.Login
			}
			return identity{subject: strconv.FormatInt(u.ID, 10), email: e.Email, name: name}, nil
		}
	}
	return identity{}, errUnverified
}

const (
	// oauthCookie holds a sign-in's state while the person is at the provider. It is Lax, not Strict,
	// so the browser sends it when the provider redirects back.
	oauthCookie = "cd_oauth"
	oauthTTL    = 10 * time.Minute
)

func (s *Server) registerLogin(mux *http.ServeMux) {
	mux.HandleFunc("GET /auth/{provider}/start", s.console(s.handleAuthStart))
	mux.HandleFunc("POST /auth/{provider}/start", s.console(s.handleAuthStart))
	mux.HandleFunc("GET /auth/{provider}/callback", s.console(s.handleAuthCallback))
}

func (s *Server) login(name string) *Login {
	for _, l := range s.Logins {
		if l.Name == name {
			return l
		}
	}
	return nil
}

// localPath is where to go back to after sign-in: the dashboard page next names, or its front page.
// Only the path and query are kept, so it never leads to another site.
func localPath(next string) string {
	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" ||
		(u.Path != "/" && u.Path != "/new" && u.Path != "/device" && u.Path != "/approve" && u.Path != "/oauth/authorize" && !strings.HasPrefix(u.Path, "/join/")) {
		return "/"
	}
	return u.RequestURI()
}

func (s *Server) oauthCookie(r *http.Request, value string, age int) *http.Cookie {
	return &http.Cookie{Name: oauthCookie, Value: value, Path: "/auth/", MaxAge: age,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.secureCookies(r)}
}

// handleAuthStart sends the person to the provider. The state it sends along is kept in a cookie, so
// the callback only completes a sign-in this browser began.
func (s *Server) handleAuthStart(w http.ResponseWriter, r *http.Request) {
	l := s.login(r.PathValue("provider"))
	if l == nil {
		http.NotFound(w, r)
		return
	}
	// Only the console's explicit consent action may request an email alert.
	// A link or cross-site form cannot set the custom header. Bind the choice
	// to this attempt through PKCE, not a reusable preference or callback URL.
	consent := r.Method == http.MethodPost
	if consent && (r.Header.Get(webHeader) != "web" || r.Header.Get("Origin") != s.consoleOrigin(r)) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	state, verifier := secret(), secret()+secret()
	if optedOut(r) {
		verifier = "private~" + verifier
	} else if consent && s.SignupEmail {
		verifier = "email~" + verifier
	}
	next := base64.RawURLEncoding.EncodeToString([]byte(localPath(r.URL.Query().Get("next"))))
	challenge := sha256.Sum256([]byte(verifier))
	q := url.Values{"response_type": {"code"}, "client_id": {l.ClientID}, "scope": {l.Scope}, "state": {state},
		"redirect_uri":   {s.consoleOrigin(r) + "/auth/" + l.Name + "/callback"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])}, "code_challenge_method": {"S256"}}
	webHeaders(w)
	http.SetCookie(w, s.oauthCookie(r, state+"."+verifier+"."+next, int(oauthTTL.Seconds())))
	target := l.AuthURL + "?" + q.Encode()
	if consent {
		writeJSON(w, http.StatusOK, map[string]string{"url": target})
		return
	}
	http.Redirect(w, r, target, http.StatusFound)
}

// handleAuthCallback finishes a sign-in: it checks the state, asks the provider who signed in, and
// starts their session. A refusal goes back to the page with the reason in the fragment (#signin=WHY).
func (s *Server) handleAuthCallback(w http.ResponseWriter, r *http.Request) {
	l := s.login(r.PathValue("provider"))
	if l == nil {
		http.NotFound(w, r)
		return
	}
	webHeaders(w)
	http.SetCookie(w, s.oauthCookie(r, "", -1))
	next := "/"
	refuse := func(why string) { http.Redirect(w, r, next+"#signin="+why, http.StatusFound) }
	var parts []string
	if ck, err := r.Cookie(oauthCookie); err == nil {
		parts = strings.Split(ck.Value, ".")
	}
	q := r.URL.Query()
	if len(parts) != 3 || subtle.ConstantTimeCompare([]byte(parts[0]), []byte(q.Get("state"))) != 1 {
		refuse("failed")
		return
	}
	if b, err := base64.RawURLEncoding.DecodeString(parts[2]); err == nil {
		next = localPath(string(b))
	}
	if q.Get("code") == "" { // the person said no at the provider
		refuse("cancelled")
		return
	}
	token, err := l.token(r.Context(), q.Get("code"), parts[1], s.consoleOrigin(r)+"/auth/"+l.Name+"/callback")
	var who identity
	if err == nil {
		who, err = l.who(r.Context(), token)
	}
	if errors.Is(err, errUnverified) {
		refuse("unverified")
		return
	}
	var u User
	var created bool
	session := "cdu_" + secret()
	if err == nil {
		u, created, err = s.store.signIn(l.Name, who.subject, who.email, who.name, session)
	}
	if err != nil {
		s.log.Warn("sign-in failed", "provider", l.Name)
		refuse("failed")
		return
	}
	s.setSession(w, r, session, userSessionTTL)
	// A signup belongs to the person, even before they join an org.
	if created && s.Telemetry != nil && s.Telemetry.Analytics() && !optedOut(r) && !strings.HasPrefix(parts[1], "private~") {
		if s.SignupEmail && strings.HasPrefix(parts[1], "email~") && u.Email != "" {
			// Never attach an address to the stable ID used for other activity.
			s.Telemetry.Capture("console_signed_up", secret(), "", map[string]string{"signup_email": u.Email})
		} else {
			s.Telemetry.Capture("console_signed_up", s.Telemetry.Pseudonym("person", u.ID), "", nil)
		}
	}
	s.log.Info("dashboard sign-in", "user", u.ID, "provider", l.Name)
	// A person signs in to every org they are in at once, so each org's log has it.
	if orgs, err := s.store.OrgsOf(u.ID); err == nil {
		for _, o := range orgs {
			s.record(r, o.ID, Event{Event: evSignIn, Actor: u.Name, Detail: l.Name})
		}
	}
	http.Redirect(w, r, next, http.StatusFound)
}
