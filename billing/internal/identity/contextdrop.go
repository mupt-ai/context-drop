package identity

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ContextDrop is Context Drop's server, which shares a secret with billing: it calls billing with the
// secret (as Callers checks), and answers billing's questions about orgs when billing calls with it.
type ContextDrop struct {
	URL, Token string
	HTTP       *http.Client
}

// Caller admits a request that carries the secret, as Context Drop's server.
func (c ContextDrop) Caller(r *http.Request) (string, error) {
	given := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if c.Token == "" || subtle.ConstantTimeCompare([]byte(given), []byte(c.Token)) != 1 {
		return "", errors.New("not Context Drop")
	}
	return "context-drop", nil
}

// Exists asks Context Drop's server whether o is still there.
func (c ContextDrop) Exists(ctx context.Context, o Org) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	u := strings.TrimRight(c.URL, "/") + "/v1/billing/orgs/" + url.PathEscape(o.ID) + "?created=" + url.QueryEscape(o.Created.UTC().Format(time.RFC3339Nano))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return false, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return false, fmt.Errorf("Context Drop answered %d", res.StatusCode)
	}
	var out struct {
		Exists *bool `json:"exists"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil || out.Exists == nil {
		return false, errors.New("Context Drop answered with something other than whether the org is there")
	}
	return *out.Exists, nil
}

// assertionKey is the key owner assertions are signed with: drawn from the shared secret, so that it
// signs nothing else, and the secret itself never signs.
func assertionKey(token string) []byte {
	m := hmac.New(sha256.New, []byte(token))
	m.Write([]byte("context-drop billing owner assertion v1"))
	return m.Sum(nil)
}

// assertion is what an owner assertion says, as Context Drop's console signs it.
type assertion struct {
	Computer string `json:"computer,omitempty"`
	Audience string `json:"aud"`
	User     string `json:"user"`
	Org      string `json:"org"`
	Created  string `json:"created"`
	Nonce    string `json:"nonce"`
	Expires  int64  `json:"exp"`
}

// Verify checks an owner assertion Context Drop's server signed, "v1." + the statement + "." + its
// signature, each base64url without padding. It says only what was signed; the server checks that it
// is still good and takes its nonce.
func (c ContextDrop) Verify(_ context.Context, signed string) (Owner, error) {
	bad := errors.New("not an owner assertion Context Drop signed")
	body, sig, ok := strings.Cut(strings.TrimPrefix(signed, "v1."), ".")
	if c.Token == "" || !ok || !strings.HasPrefix(signed, "v1.") || len(signed) > 4096 {
		return Owner{}, bad
	}
	m := hmac.New(sha256.New, assertionKey(c.Token))
	m.Write([]byte("v1." + body))
	given, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(given, m.Sum(nil)) {
		return Owner{}, bad
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return Owner{}, bad
	}
	var a assertion
	if err := json.Unmarshal(raw, &a); err != nil || a.Audience != "billing" {
		return Owner{}, bad
	}
	created, err := time.Parse(time.RFC3339Nano, a.Created)
	if err != nil {
		return Owner{}, bad
	}
	return Owner{Computer: a.Computer, User: a.User, Org: Org{ID: a.Org, Created: created}, Nonce: a.Nonce, Expires: time.Unix(a.Expires, 0)}, nil
}
