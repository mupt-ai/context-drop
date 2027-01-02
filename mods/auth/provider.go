package auth

import (
	"context"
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
	brokered bool
	// Name is "github" or "google"; it is in the callback URL, /auth/NAME/callback.
	Name                   string
	ClientID, ClientSecret string
	// AuthURL is where the person approves, and TokenURL trades the code that comes back for a token.
	AuthURL, TokenURL string
	// UserURL says who the token is for: GitHub's API root, or Google's userinfo endpoint.
	UserURL   string
	Scope     string
	Transport http.RoundTripper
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

// identity is who signed in at a provider. The email is one the provider verified.
type identity struct {
	subject, email, name, avatar string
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
	if err := l.fetch(req, &out); err != nil {
		return "", err
	}
	if out.Error != "" || out.AccessToken == "" {
		return "", fmt.Errorf("%s gave no token: %s %s", l.Name, out.Error, out.Description)
	}
	return out.AccessToken, nil
}

// fetch sends a request to the provider and reads its JSON answer into out, which is filled even
// when the status is an error.
func (l *Login) fetch(req *http.Request, out any) error {
	req.Header.Set("Accept", "application/json")
	client := http.Client{Timeout: 15 * time.Second, Transport: l.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return err
	}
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
			Picture  string `json:"picture"`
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
		return identity{subject: u.Sub, email: u.Email, name: u.Name, avatar: u.Picture}, nil
	}
	var u struct {
		Avatar string `json:"avatar_url"`
		ID     int64  `json:"id"`
		Login  string `json:"login"`
		Name   string `json:"name"`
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
			return identity{subject: strconv.FormatInt(u.ID, 10), email: e.Email, name: name, avatar: u.Avatar}, nil
		}
	}
	return identity{}, errUnverified
}
