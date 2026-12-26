// Package slack is the small part of the Slack platform Context Drop uses: Web API calls with a bot
// token, the OAuth v2 install exchange, request signature checks, and the app manifest.
package slack

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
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

// DefaultAPI is Slack's Web API base.
const DefaultAPI = "https://slack.com/api"

// Error is a Slack API error such as channel_not_found.
type Error struct {
	Method string
	Code   string
	// Detail is what Slack said was wrong with the arguments, when it said.
	Detail string
}

func (e *Error) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("slack %s: %s (%s)", e.Method, e.Code, e.Detail)
	}
	return fmt.Sprintf("slack %s: %s", e.Method, e.Code)
}

// Client calls the Web API with one bot token.
type Client struct {
	Token string
	// Base is the Web API base URL; empty means DefaultAPI.
	Base string
	HTTP *http.Client
}

func (c Client) base() string {
	if c.Base == "" {
		return DefaultAPI
	}
	return strings.TrimRight(c.Base, "/")
}

func (c Client) http() *http.Client {
	if c.HTTP == nil {
		return &http.Client{Timeout: 30 * time.Second}
	}
	return c.HTTP
}

// Call runs one Web API method with JSON arguments and returns the whole response.
func (c Client) Call(ctx context.Context, method string, args map[string]any) (json.RawMessage, error) {
	body, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base()+"/"+method, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Authorization", "Bearer "+c.Token)
	return c.do(req, method)
}

// Form runs one Web API method with form arguments. A few methods read their arguments from a form only
// (tooling.tokens.rotate is one): sent as JSON, Slack answers invalid_arguments, as if nothing had been
// sent. A client with no token sends none.
func (c Client) Form(ctx context.Context, method string, args url.Values) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base()+"/"+method, strings.NewReader(args.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	return c.do(req, method)
}

// Get runs a read method with query arguments. Some read methods (conversations.history, users.list)
// take only form or query arguments.
func (c Client) Get(ctx context.Context, method string, args url.Values) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base()+"/"+method+"?"+args.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	return c.do(req, method)
}

func (c Client) do(req *http.Request, method string) (json.RawMessage, error) {
	resp, err := c.http().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, &Error{Method: method, Code: "ratelimited (retry after " + resp.Header.Get("Retry-After") + "s)"}
	}
	var head struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
		// Metadata says what was wrong with the arguments, when Slack says.
		Metadata struct {
			Messages []string `json:"messages"`
		} `json:"response_metadata"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return nil, fmt.Errorf("slack %s: %s: %s", method, resp.Status, strings.TrimSpace(string(raw)))
	}
	if !head.OK {
		return nil, &Error{Method: method, Code: head.Error, Detail: strings.Join(head.Metadata.Messages, "; ")}
	}
	return raw, nil
}

// Install is what an OAuth v2 install returns.
type Install struct {
	Token     string
	TeamID    string
	TeamName  string
	BotUserID string
	// InstallerID is the person who approved the install.
	InstallerID string
	// Scopes are the bot scopes the install granted.
	Scopes []string
}

// Exchange trades an OAuth code for the workspace's bot token.
func Exchange(ctx context.Context, base, clientID, clientSecret, code, redirect string) (Install, error) {
	form := url.Values{"code": {code}, "redirect_uri": {redirect}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, Client{Base: base}.base()+"/oauth.v2.access", strings.NewReader(form.Encode()))
	if err != nil {
		return Install{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(clientID, clientSecret)
	raw, err := (Client{}).do(req, "oauth.v2.access")
	if err != nil {
		return Install{}, err
	}
	var out struct {
		AccessToken string `json:"access_token"`
		Scope       string `json:"scope"`
		BotUserID   string `json:"bot_user_id"`
		AuthedUser  struct {
			ID string `json:"id"`
		} `json:"authed_user"`
		Team struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"team"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return Install{}, err
	}
	if out.AccessToken == "" || out.Team.ID == "" {
		return Install{}, errors.New("slack oauth.v2.access returned no bot token")
	}
	var scopes []string
	for s := range strings.SplitSeq(out.Scope, ",") {
		if s = strings.TrimSpace(s); s != "" {
			scopes = append(scopes, s)
		}
	}
	return Install{Token: out.AccessToken, TeamID: out.Team.ID, TeamName: out.Team.Name, BotUserID: out.BotUserID, InstallerID: out.AuthedUser.ID, Scopes: scopes}, nil
}

// Scopes are the bot scopes the app asks for.
var Scopes = []string{
	"app_mentions:read",
	"channels:history", "channels:read", "channels:join",
	"groups:history", "groups:read",
	"im:history", "im:read", "im:write",
	"mpim:history", "mpim:read",
	"chat:write", "chat:write.public", "chat:write.customize",
	"users:read", "users:read.email",
	"reactions:read", "reactions:write",
	"pins:read", "pins:write",
	"files:read",
}

// AuthorizeURL is where an admin goes to install the app into a workspace.
func AuthorizeURL(clientID, redirect, state string) string {
	q := url.Values{"client_id": {clientID}, "scope": {strings.Join(Scopes, ",")}, "redirect_uri": {redirect}, "state": {state}}
	return "https://slack.com/oauth/v2/authorize?" + q.Encode()
}

// UserAuthorizeURL is where a person signs in with Slack (OpenID Connect), so the server learns who they
// are. It asks for identity only; the bot is not involved.
func UserAuthorizeURL(clientID, redirect, state string) string {
	q := url.Values{"response_type": {"code"}, "scope": {"openid profile"}, "client_id": {clientID}, "redirect_uri": {redirect}, "state": {state}}
	return "https://slack.com/openid/connect/authorize?" + q.Encode()
}

// Person is a Slack user who signed in.
type Person struct {
	ID     string
	TeamID string
	Name   string
}

// ExchangeUser trades a sign-in code for the signed-in person's identity: their user ID, workspace, and
// name, from Slack's OpenID Connect token and userInfo endpoints. The access token is used once and not kept.
func ExchangeUser(ctx context.Context, base, clientID, clientSecret, code, redirect string) (Person, error) {
	base = Client{Base: base}.base()
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect}, "client_id": {clientID}, "client_secret": {clientSecret}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/openid.connect.token", strings.NewReader(form.Encode()))
	if err != nil {
		return Person{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	raw, err := (Client{}).do(req, "openid.connect.token")
	if err != nil {
		return Person{}, err
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(raw, &tok); err != nil {
		return Person{}, err
	}
	if tok.AccessToken == "" {
		return Person{}, errors.New("slack returned no sign-in token")
	}
	info, err := Client{Token: tok.AccessToken, Base: base}.Get(ctx, "openid.connect.userInfo", url.Values{})
	if err != nil {
		return Person{}, err
	}
	var who struct {
		Sub    string `json:"sub"`
		Name   string `json:"name"`
		TeamID string `json:"https://slack.com/team_id"`
	}
	if err := json.Unmarshal(info, &who); err != nil {
		return Person{}, err
	}
	if who.Sub == "" || who.TeamID == "" {
		return Person{}, errors.New("slack did not say who signed in")
	}
	return Person{ID: who.Sub, TeamID: who.TeamID, Name: who.Name}, nil
}

// MaxSkew is how old a signed request may be.
const MaxSkew = 5 * time.Minute

// Verify checks a request's Slack signature (v0) against the app's signing secret.
func Verify(secret string, h http.Header, body []byte, now time.Time) error {
	if secret == "" {
		return errors.New("no signing secret is configured")
	}
	ts := h.Get("X-Slack-Request-Timestamp")
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return errors.New("missing request timestamp")
	}
	if d := now.Sub(time.Unix(sec, 0)); d > MaxSkew || d < -MaxSkew {
		return errors.New("request timestamp is too old")
	}
	if !hmac.Equal([]byte(signature(secret, ts, body)), []byte(h.Get("X-Slack-Signature"))) {
		return errors.New("bad signature")
	}
	return nil
}

// Sign makes the signature headers Verify accepts, for tests.
func Sign(secret string, body []byte, now time.Time) http.Header {
	ts := strconv.FormatInt(now.Unix(), 10)
	h := http.Header{}
	h.Set("X-Slack-Request-Timestamp", ts)
	h.Set("X-Slack-Signature", signature(secret, ts, body))
	return h
}

func signature(secret, ts string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "v0:%s:%s", ts, body)
	return "v0=" + hex.EncodeToString(mac.Sum(nil))
}

// Manifest is the Slack app manifest for a Context Drop server at base. Slack sends events to
// events; with events empty, the app subscribes to none yet (see CreateApp).
func Manifest(name, base, events string) map[string]any {
	base = strings.TrimRight(base, "/")
	settings := map[string]any{
		"org_deploy_enabled":     false,
		"socket_mode_enabled":    false,
		"token_rotation_enabled": false,
	}
	if events != "" {
		settings["event_subscriptions"] = map[string]any{
			"request_url": events,
			"bot_events":  []string{"message.channels", "message.groups", "message.im", "message.mpim"},
		}
	}
	return map[string]any{
		"display_information": map[string]any{
			"name":        name,
			"description": "Lets the org's coding agents message people, and people answer them.",
		},
		"features": map[string]any{
			"app_home": map[string]any{
				"home_tab_enabled":               false,
				"messages_tab_enabled":           true,
				"messages_tab_read_only_enabled": false,
			},
			"bot_user": map[string]any{"display_name": name, "always_online": true},
		},
		"oauth_config": map[string]any{
			"redirect_urls": []string{base + "/v1/slack/oauth"},
			"scopes":        map[string]any{"bot": Scopes, "user": []string{"openid", "profile"}},
		},
		"settings": settings,
	}
}

// MaxAppName is the longest app name Slack accepts.
const MaxAppName = 35

// App is a Slack app's ID and the credentials the server needs to install it and check its events.
type App struct {
	ID            string
	ClientID      string
	ClientSecret  string
	SigningSecret string
}

// CreateApp creates a Slack app from a manifest with an app configuration token, which a person makes
// at https://api.slack.com/apps for their workspace. The app can be installed only there.
func CreateApp(ctx context.Context, base, configToken string, manifest map[string]any) (App, error) {
	raw, err := json.Marshal(manifest)
	if err != nil {
		return App{}, err
	}
	resp, err := Client{Token: configToken, Base: base}.Call(ctx, "apps.manifest.create", map[string]any{"manifest": string(raw)})
	if err != nil {
		return App{}, err
	}
	var out struct {
		AppID       string `json:"app_id"`
		Credentials struct {
			ClientID      string `json:"client_id"`
			ClientSecret  string `json:"client_secret"`
			SigningSecret string `json:"signing_secret"`
		} `json:"credentials"`
	}
	if err := json.Unmarshal(resp, &out); err != nil {
		return App{}, err
	}
	c := out.Credentials
	if out.AppID == "" || c.ClientID == "" || c.ClientSecret == "" || c.SigningSecret == "" {
		return App{}, errors.New("slack apps.manifest.create returned no app credentials")
	}
	return App{ID: out.AppID, ClientID: c.ClientID, ClientSecret: c.ClientSecret, SigningSecret: c.SigningSecret}, nil
}

// UpdateApp replaces an app's manifest.
func UpdateApp(ctx context.Context, base, configToken, appID string, manifest map[string]any) error {
	raw, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	_, err = Client{Token: configToken, Base: base}.Call(ctx, "apps.manifest.update", map[string]any{"app_id": appID, "manifest": string(raw)})
	return err
}

// ExportApp reads an app's manifest, for an app the configuration token's owner can manage.
func ExportApp(ctx context.Context, base, configToken, appID string) (map[string]any, error) {
	resp, err := Client{Token: configToken, Base: base}.Call(ctx, "apps.manifest.export", map[string]any{"app_id": appID})
	if err != nil {
		return nil, err
	}
	var out struct {
		Manifest map[string]any `json:"manifest"`
	}
	if err := json.Unmarshal(resp, &out); err != nil {
		return nil, err
	}
	if out.Manifest == nil {
		return nil, errors.New("slack apps.manifest.export returned no manifest")
	}
	return out.Manifest, nil
}

// Adopt points an app someone brought at the server, keeping the rest of its manifest: ours fills in
// where events go, the OAuth redirect, the events it subscribes to, the scopes it asks for (added to
// its own), and a bot user if it has none. ours is the manifest the server would have made, events
// included.
func Adopt(theirs, ours map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range theirs {
		out[k] = v
	}
	sub := func(m map[string]any, k string) map[string]any {
		if v, ok := m[k].(map[string]any); ok {
			c := map[string]any{}
			for k2, v2 := range v {
				c[k2] = v2
			}
			m[k] = c
			return c
		}
		c := map[string]any{}
		m[k] = c
		return c
	}
	union := func(a, b any) []string {
		var out []string
		seen := map[string]bool{}
		for _, l := range []any{a, b} {
			switch l := l.(type) {
			case []any:
				for _, s := range l {
					if s, ok := s.(string); ok && !seen[s] {
						seen[s] = true
						out = append(out, s)
					}
				}
			case []string:
				for _, s := range l {
					if !seen[s] {
						seen[s] = true
						out = append(out, s)
					}
				}
			}
		}
		return out
	}
	oursOAuth, _ := ours["oauth_config"].(map[string]any)
	oursScopes, _ := oursOAuth["scopes"].(map[string]any)
	oauth := sub(out, "oauth_config")
	oauth["redirect_urls"] = union(oauth["redirect_urls"], oursOAuth["redirect_urls"])
	scopes := sub(oauth, "scopes")
	for _, kind := range []string{"bot", "user"} {
		if s := union(scopes[kind], oursScopes[kind]); len(s) > 0 {
			scopes[kind] = s
		}
	}
	features := sub(out, "features")
	if _, ok := features["bot_user"]; !ok {
		oursFeatures, _ := ours["features"].(map[string]any)
		features["bot_user"] = oursFeatures["bot_user"]
	}
	settings := sub(out, "settings")
	settings["socket_mode_enabled"] = false
	oursSettings, _ := ours["settings"].(map[string]any)
	oursSub, _ := oursSettings["event_subscriptions"].(map[string]any)
	es := sub(settings, "event_subscriptions")
	es["request_url"] = oursSub["request_url"]
	es["bot_events"] = union(es["bot_events"], oursSub["bot_events"])
	return out
}

// Rename sets the name an app has in Slack, and its bot user's, in a manifest.
func Rename(m map[string]any, name string) map[string]any {
	d, _ := m["display_information"].(map[string]any)
	if d == nil {
		d = map[string]any{}
	}
	d["name"] = name
	m["display_information"] = d
	if f, ok := m["features"].(map[string]any); ok {
		if bu, ok := f["bot_user"].(map[string]any); ok {
			bu["display_name"] = name
		}
	}
	return m
}
