// Package sdk calls a Context Drop relay on behalf of one bearer identity.
package sdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"contextdrop.dev/context-drop/core"
)

// Method describes a callable method or an event with its JSON schemas.
type Method = core.Method

// Error is a structured relay failure. Use errors.As with *sdk.Error.
type Error = core.Error

// Client is safe for concurrent use. It never retries calls or follows redirects.
type Client struct {
	base  *url.URL
	token string
}

var transport = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// New accepts HTTPS or HTTP on a loopback IP. The URL may include a path prefix.
func New(endpoint, token string) (*Client, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || !(u.Scheme == "https" || u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback()) {
		return nil, errors.New("sdk: expected an HTTPS or loopback HTTP relay URL")
	}
	if token == "" || strings.ContainsAny(token, " \r\n\t") {
		return nil, errors.New("sdk: expected a bearer token")
	}
	return &Client{u, token}, nil
}

// Discover returns only the methods and events visible to this identity.
func (c *Client) Discover(ctx context.Context) ([]Method, error) {
	b, err := c.request(ctx, "GET", "discover", nil)
	if err != nil {
		return nil, err
	}
	var methods []Method
	if err = json.Unmarshal(b, &methods); err != nil {
		return nil, err
	}
	if methods == nil {
		return nil, errors.New("sdk: invalid discovery result")
	}
	for _, m := range methods {
		if m.Name == "" || len(m.Input) == 0 || (!m.Event && len(m.Output) == 0) {
			return nil, errors.New("sdk: incomplete method description")
		}
	}
	return methods, nil
}

// Invoke encodes input as JSON and returns the raw JSON result.
func (c *Client) Invoke(ctx context.Context, name string, input any) (json.RawMessage, error) {
	b, err := json.Marshal(struct {
		Name  string `json:"name"`
		Input any    `json:"input"`
	}{name, input})
	if err != nil {
		return nil, err
	}
	return c.request(ctx, "POST", "invoke", b)
}

// Call decodes the result of a method into T.
func Call[T any](ctx context.Context, c *Client, name string, input any) (T, error) {
	var out T
	b, err := c.Invoke(ctx, name, input)
	if err == nil {
		err = json.Unmarshal(b, &out)
	}
	return out, err
}

// Invoker binds a context for use with typed mods/*/api clients.
func (c *Client) Invoker(ctx context.Context) Invoker { return Invoker{c, ctx} }

// Invoker implements modkit.Invoker.
type Invoker struct {
	client *Client
	ctx    context.Context
}

func (i Invoker) Invoke(name string, input json.RawMessage) (json.RawMessage, error) {
	return i.client.Invoke(i.ctx, name, input)
}

// ErrUnauthorized indicates the relay rejected the bearer credential.
var ErrUnauthorized = errors.New("sdk: relay HTTP 401")

const maxResponse = 4 << 20

func (c *Client) request(ctx context.Context, verb, path string, body []byte) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, verb, c.base.JoinPath(path).String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := transport.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, ErrUnauthorized
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxResponse {
		return nil, errors.New("sdk: response too large")
	}
	var frame core.Response
	err = json.Unmarshal(b, &frame)
	if err == nil && frame.Error != nil {
		return nil, frame.Error
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("sdk: relay HTTP %d", resp.StatusCode)
	}
	if err != nil || frame.Op != "result" || len(frame.Result) == 0 {
		return nil, errors.New("sdk: invalid relay result")
	}
	return frame.Result, nil
}

// Schema looks up a qualified method or event in fresh discovery data.
// Absent and inaccessible names are indistinguishable.
func (c *Client) Schema(ctx context.Context, name string) (Method, error) {
	methods, err := c.Discover(ctx)
	if err != nil {
		return Method{}, err
	}
	for _, m := range methods {
		if m.Name == name {
			return m, nil
		}
	}
	return Method{}, fmt.Errorf("sdk: %q absent from discovery", name)
}
