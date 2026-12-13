package identity

import (
	"context"
	"crypto/subtle"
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
