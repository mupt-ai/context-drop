package bridge

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"contextdrop.dev/context-drop/extensions"
)

var ErrProvider = errors.New("provider request failed")

func endpoint(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Hostname() != "" && u.User == nil && u.Fragment == "" && u.RawQuery == "" &&
		(u.Scheme == "https" || u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback())
}

type Client struct {
	Config    extensions.Config
	temporary *bool
}

func (c Client) request(ctx context.Context, endpoint, token, content string, body io.Reader, out any) error {
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
	}
	return c.do(ctx, method, endpoint, token, content, body, out)
}
func (c Client) do(ctx context.Context, method, endpoint, token, content string, body io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return ErrProvider
	}
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if content != "" {
		req.Header.Set("Content-Type", content)
	}
	client := http.Client{Transport: c.Config.Transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		if c.temporary != nil && ctx.Err() == nil {
			*c.temporary = true
		}
		return ErrProvider
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		if c.temporary != nil && (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 && resp.StatusCode < 600) {
			*c.temporary = true
		}
		return ErrProvider
	}
	if out == nil {
		if resp.StatusCode != http.StatusCreated {
			return ErrProvider
		}
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil && c.temporary != nil && ctx.Err() == nil {
		*c.temporary = true
	}
	if err != nil || len(raw) > 1<<20 || json.Unmarshal(raw, out) != nil {
		return ErrProvider
	}
	return nil
}

func (c Client) JSON(ctx context.Context, token, path string, in, out any) error {
	endpoint := c.Config.APIURL + path
	if in == nil {
		return c.request(ctx, endpoint, token, "", nil, out)
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return ErrProvider
	}
	return c.request(ctx, endpoint, token, "application/json", bytes.NewReader(raw), out)
}

type Token struct {
	Access  string    `json:"access_token"`
	Refresh string    `json:"refresh_token"`
	Seconds int64     `json:"expires_in"`
	Expires time.Time `json:"expires_at"`
}

type Exchange struct {
	Token
	OK    bool                `json:"ok"`
	Team  struct{ ID string } `json:"team"`
	Bot   string              `json:"bot_user_id"`
	Error string              `json:"error"`
}

func (c Client) exchange(ctx context.Context, form url.Values) (Exchange, error) {
	form.Set("client_id", c.Config.ClientID)
	form.Set("client_secret", c.Config.ClientSecret)
	var x Exchange
	err := c.request(ctx, c.Config.TokenURL, "", "application/x-www-form-urlencoded", bytes.NewBufferString(form.Encode()), &x)
	if err != nil || x.Error != "" || x.Access == "" || x.Seconds < 0 || x.Seconds > 315360000 {
		return Exchange{}, ErrProvider
	}
	if x.Seconds > 0 {
		x.Expires = time.Now().Add(time.Duration(x.Seconds) * time.Second)
	}
	return x, nil
}

func Verify(secret, signature string, body []byte) bool {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return secret != "" && hmac.Equal([]byte(signature), []byte(hex.EncodeToString(mac.Sum(nil))))
}
func Fresh(t time.Time, window time.Duration) bool {
	age := time.Since(t)
	return age >= -window && age <= window
}

// Patch sends a bounded provider update. Created handles an empty 201 response.
func (c Client) Patch(ctx context.Context, token, path string, in, out any) error {
	raw, err := json.Marshal(in)
	if err != nil {
		return ErrProvider
	}
	return c.do(ctx, http.MethodPatch, c.Config.APIURL+path, token, "application/json", bytes.NewReader(raw), out)
}
func (c Client) Created(ctx context.Context, token, path string) error {
	return c.do(ctx, http.MethodPost, c.Config.APIURL+path, token, "", nil, nil)
}
