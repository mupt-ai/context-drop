package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensions/sdk"
)

// App credentials belong to the server. Only the installation ID is stored for each org.
type App struct {
	Slug, ClientID string
	ClientSecret   string `json:"-"`
	PrivateKey     string `json:"-"`
}

func (a App) key() (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(a.PrivateKey))
	if block != nil {
		if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
			return k, nil
		}
		if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
			if rsaKey, ok := k.(*rsa.PrivateKey); ok {
				return rsaKey, nil
			}
		}
	}
	return nil, errors.New("GitHub App needs an RSA private key in PEM format")
}
func (a App) jwt(now time.Time) (string, error) {
	key, err := a.key()
	if err != nil {
		return "", err
	}
	payload, _ := json.Marshal(map[string]any{"iat": now.Add(-time.Minute).Unix(), "exp": now.Add(9 * time.Minute).Unix(), "iss": a.ClientID})
	encode := base64.RawURLEncoding.EncodeToString
	claim := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode(payload)
	sum := sha256.Sum256([]byte(claim))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return claim + "." + encode(sig), nil
}

func (e *Ext) ConnectURL(org, state string) (string, bool) {
	if e.App.Slug == "" {
		return "", false
	}
	return "https://github.com/apps/" + url.PathEscape(e.App.Slug) + "/installations/new?state=" + url.QueryEscape(state), true
}
func (e *Ext) FinishConnect(r *http.Request, org, by, code string) error {
	ctx := r.Context()
	id, err := strconv.ParseInt(r.URL.Query().Get("installation_id"), 10, 64)
	if code == "" || id <= 0 || err != nil || e.App.Slug == "" {
		return errors.New("missing GitHub installation authorization")
	}
	var auth struct {
		Token string `json:"access_token"`
	}
	err = (apiClient{base: e.login}).json(ctx, "POST", "/login/oauth/access_token", map[string]string{"client_id": e.App.ClientID, "client_secret": e.App.ClientSecret, "code": code}, &auth)
	if err != nil || auth.Token == "" {
		return errors.New("GitHub user authorization failed")
	}
	user := apiClient{e.base, auth.Token}
	// GitHub supplies installation_id in the browser. Prove both app ownership and the
	// authorizing user's authority over its account before binding it to this org.
	jwt, err := e.App.jwt(time.Now())
	if err != nil {
		return err
	}
	var inst struct {
		Account     struct{ Login, Type string }
		SuspendedAt *time.Time `json:"suspended_at"`
	}
	if err = (apiClient{e.base, jwt}).get(ctx, fmt.Sprintf("/app/installations/%d", id), &inst); err != nil {
		return err
	}
	if inst.SuspendedAt != nil || inst.Account.Login == "" {
		return errors.New("GitHub installation is unavailable")
	}
	var available struct{ Repositories []repository }
	if err = user.get(ctx, fmt.Sprintf("/user/installations/%d/repositories?per_page=1", id), &available); err != nil {
		return errors.New("this GitHub user cannot access the installation")
	}
	switch inst.Account.Type {
	case "User":
		var me struct{ Login string }
		if user.get(ctx, "/user", &me) != nil || !strings.EqualFold(me.Login, inst.Account.Login) {
			return errors.New("the GitHub account owner must authorize this installation")
		}
	case "Organization":
		var member struct{ Role, State string }
		if user.get(ctx, "/user/memberships/orgs/"+url.PathEscape(inst.Account.Login), &member) != nil || member.Role != "admin" || member.State != "active" {
			return errors.New("an owner of the GitHub organization must authorize this installation")
		}
	default:
		return errors.New("unsupported GitHub installation account")
	}
	return e.save(ctx, org, install{ID: id, Organization: inst.Account.Type == "Organization", Account: inst.Account.Login, By: by, Since: time.Now().UTC()})
}
func (e *Ext) callback(w http.ResponseWriter, r *http.Request) {
	if e.host.HandOff(w, r) {
		return
	}
	f, ok := sdk.OpenState(e.host, r.URL.Query().Get("state"), 3)
	if !ok || f[0] != "github.install" || !e.host.Once("github-install", r.URL.Query().Get("state")) {
		sdk.Page(w, 400, "GitHub connection expired", "Run cdrop github install again.")
		return
	}
	if err := e.FinishConnect(r, f[1], f[2], r.URL.Query().Get("code")); err != nil {
		sdk.Page(w, 403, "GitHub connection refused", "Check the installation and authorize it again.")
		return
	}
	sdk.Page(w, 200, "GitHub connected", "You can close this tab.")
}

type cachedToken struct {
	token   string
	expires time.Time
}
type tokenKey struct {
	org, agent, repos, profile string
	install                    int64
	since                      time.Time
}

func (e *Ext) invalidate(org, agent string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for k := range e.tokens {
		if k.org == org && (agent == "" || k.agent == agent) {
			delete(e.tokens, k)
		}
	}
}
func (e *Ext) ForgetAgent(org, agent string) { e.invalidate(org, agent) }
func (e *Ext) mint(ctx context.Context, org string, i install, agent string, names []string, profile string) (string, error) {
	key := tokenKey{org, agent, strings.Join(names, ","), profile, i.ID, i.Since}
	e.mu.Lock()
	cached := e.tokens[key]
	e.mu.Unlock()
	if profile != "cloud" && time.Now().Before(cached.expires) {
		return cached.token, nil
	}
	jwt, err := e.App.jwt(time.Now())
	if err != nil {
		return "", err
	}
	permissions := map[string]string{"contents": "read"}
	body := map[string]any{"permissions": permissions}
	if profile == "read" {
		permissions["issues"] = "read"
		permissions["pull_requests"] = "read"
		permissions["checks"] = "read"
		permissions["actions"] = "read"
	} else {
		switch profile {
		case "clone":
			if agent == "" {
				return "", errors.New("missing clone identity")
			}
		case "cloud":
			permissions["contents"] = "write"
			permissions["pull_requests"] = "write"
			permissions["issues"] = "read"
			permissions["checks"] = "read"
			permissions["statuses"] = "read"
			permissions["actions"] = "read"
		case "issue", "comment":
			permissions["issues"] = "write"
		case "close_pr", "rebase_pr":
			permissions["pull_requests"] = "write"
			if profile == "rebase_pr" {
				permissions["contents"] = "write"
			}
		case "delete_branch":
			permissions["contents"] = "write"
			permissions["pull_requests"] = "read"
		case "rerun_failed_ci":
			permissions["actions"] = "write"
		case "squash_merge_pr":
			permissions["contents"] = "write"
			permissions["pull_requests"] = "read"
			permissions["checks"] = "read"
			permissions["statuses"] = "read"
		default:
			return "", errors.New("unknown GitHub credential profile")
		}
		if profile != "clone" && len(names) != 1 {
			return "", errors.New("a GitHub write needs one repository")
		}
		if len(names) == 0 || len(names) > 500 {
			return "", errors.New("a scoped GitHub clone token needs 1 to 500 repositories")
		}
		short := make([]string, 0, len(names))
		for _, name := range names {
			owner, n, ok := strings.Cut(name, "/")
			if !ok || !strings.EqualFold(owner, i.Account) {
				return "", errors.New("repository outside installation account")
			}
			short = append(short, n)
		}
		body["repositories"] = short
	}
	var out struct {
		Token   string
		Expires time.Time `json:"expires_at"`
	}
	err = (apiClient{e.base, jwt}).json(ctx, "POST", fmt.Sprintf("/app/installations/%d/access_tokens", i.ID), body, &out)
	if err != nil {
		return "", err
	}
	now := time.Now()
	expiry := now.Add(45 * time.Minute)
	if margin := out.Expires.Add(-time.Minute); margin.Before(expiry) {
		expiry = margin
	}
	if out.Token == "" || !expiry.After(now) {
		return "", errors.New("GitHub returned an expired installation token")
	}
	if profile == "cloud" {
		return out.Token, nil
	}
	e.mu.Lock()
	for k, t := range e.tokens {
		if !now.Before(t.expires) {
			delete(e.tokens, k)
		}
	}
	e.tokens[key] = cachedToken{out.Token, expiry}
	e.mu.Unlock()
	return out.Token, nil
}

// cloneScript puts repositories on a hire's computer.
//
//go:embed clone.sh
var cloneScript string

func (e *Ext) Setup(ctx context.Context, org, agent string, scope []string) ([]sdk.Setup, error) {
	i, err := e.load(org)
	if agent == "" {
		return nil, errors.New("missing agent identity for GitHub clone")
	}
	if err != nil || i.ID == 0 || len(scope) == 0 {
		return nil, err
	}
	c, err := e.client(ctx, org, i)
	if err != nil {
		return nil, err
	}
	names, err := c.catalog(ctx, true)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(scope, "*") {
		names = slices.DeleteFunc(names, func(n string) bool { return !slices.Contains(scope, n) })
	}
	// GitHub accepts up to 500 names per installation token. Keep every token
	// explicitly scoped, including for installations larger than one request.
	var setup []sdk.Setup
	for batch := range slices.Chunk(names, 500) {
		token, err := e.mint(ctx, org, i, agent, batch, "clone")
		if err != nil {
			return nil, err
		}
		setup = append(setup, sdk.Setup{Script: cloneScript, Env: map[string]string{"BASE": "https://github.com", "REPOS": strings.Join(batch, " "), "TOKEN": token}})
	}
	return setup, nil
}

// CloudRepositoryToken mints a fresh credential only for the exact installation
// delegated in the server's cloud grant. A linked personal token cannot stand in.
func (e *Ext) CloudRepositoryToken(ctx context.Context, org string, app int64, repo string) (string, error) {
	denied := errors.New("cloud repository grant unavailable")
	name, err := RepoName(repo)
	if err != nil || app <= 0 || org == "" || e.host == nil {
		return "", denied
	}
	i, err := e.load(org)
	if err != nil || i.ID != app {
		return "", denied
	}
	owner, ok, err := e.host.Owner(Name, strconv.FormatInt(app, 10))
	if err != nil || !ok || owner != org {
		return "", denied
	}
	return e.mint(ctx, org, i, "", []string{name}, "cloud")
}
