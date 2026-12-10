package linear

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// HostAPIClient is the narrow extension -> core Host API surface Linear needs when running
// standalone (matching manifest needs: ["deliver", "approvals"]).
type HostAPIClient interface {
	Deliver(ctx context.Context, org, agent, text, from string) *pool.Error
	CheckApproval(ctx context.Context, org, machine, action, what, approvalHeader string) *pool.Error
	Style(ctx context.Context, org string) string
}

// hostMeta holds per-request core callback metadata carried on incoming signed HTTP requests.
type hostMeta struct {
	HostURL        string
	HostToken      string
	ApprovalHeader string
}

type hostMetaKey struct{}

func withHostMeta(ctx context.Context, m hostMeta) context.Context {
	return context.WithValue(ctx, hostMetaKey{}, m)
}

func hostMetaFromContext(ctx context.Context) hostMeta {
	if ctx == nil {
		return hostMeta{}
	}
	m, _ := ctx.Value(hostMetaKey{}).(hostMeta)
	return m
}

func hostURLFromContext(ctx context.Context) string {
	return hostMetaFromContext(ctx).HostURL
}

func approvalHeaderFromContext(ctx context.Context) string {
	if h := hostMetaFromContext(ctx).ApprovalHeader; h != "" {
		return h
	}
	return extensions.ApprovalHeader(ctx)
}

// WithApprovalHeader attaches an X-ContextDrop-Approval header value to ctx for declarative commands.
func WithApprovalHeader(ctx context.Context, header string) context.Context {
	m := hostMetaFromContext(ctx)
	m.ApprovalHeader = header
	return withHostMeta(ctx, m)
}

// HTTPHostClient calls the org server's Extension Host API (/v1/ext-host/*) over HTTP.
//
// For synchronous core -> extension calls it uses the per-request X-ContextDrop-Host-URL and
// X-ContextDrop-Host-Token headers. For asynchronous webhook deliveries (where Linear calls
// /v1/linear/events without an org header), it resolves the token from:
//  1. the per-request host token,
//  2. MintHostToken (or HostSecret, signing a short-lived cde_ HostGrant for org),
//  3. a configured static org install token (Token / OrgTokens), or
//  4. a cached token learned from a recent signed core request for that org.
type HTTPHostClient struct {
	// BaseURL is the default org server URL (used when a request carries no X-ContextDrop-Host-URL).
	BaseURL string
	// HostSecret, if set, signs short-lived cde_ HostGrant tokens for async webhook deliveries.
	HostSecret string
	// Token is an optional static Host API token (e.g. a cdet_ org install token).
	Token string
	// MintHostToken optionally mints a Host API token for org.
	MintHostToken func(org string) (string, error)
	// Client is the HTTP client used for Host API calls (defaults to a 30s timeout client).
	Client *http.Client

	mu        sync.RWMutex
	lastURL   string
	orgTokens map[string]string
}

var _ HostAPIClient = (*HTTPHostClient)(nil)

// Remember records a host URL and/or org-scoped host token observed on an authenticated core request.
func (c *HTTPHostClient) Remember(org, hostURL, hostToken string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if u := strings.TrimRight(strings.TrimSpace(hostURL), "/"); u != "" {
		c.lastURL = u
	}
	if org != "" && strings.TrimSpace(hostToken) != "" {
		if c.orgTokens == nil {
			c.orgTokens = map[string]string{}
		}
		c.orgTokens[org] = strings.TrimSpace(hostToken)
	}
}

func (c *HTTPHostClient) resolveURL(ctx context.Context) string {
	if u := strings.TrimRight(strings.TrimSpace(hostMetaFromContext(ctx).HostURL), "/"); u != "" {
		return u
	}
	if u := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/"); u != "" {
		return u
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lastURL
}

func (c *HTTPHostClient) resolveToken(ctx context.Context, org string) (string, error) {
	if tok := strings.TrimSpace(hostMetaFromContext(ctx).HostToken); tok != "" {
		return tok, nil
	}
	if c.MintHostToken != nil {
		if tok, err := c.MintHostToken(org); err == nil && tok != "" {
			return tok, nil
		}
	}
	if c.HostSecret != "" && org != "" {
		return extensions.SignHostGrant(c.HostSecret, extensions.HostGrant{
			Org:       org,
			Extension: Name,
			Needs:     []extensions.Need{extensions.NeedDeliver, extensions.NeedApprovals},
			Exp:       time.Now().Add(5 * time.Minute).Unix(),
		})
	}
	if tok := strings.TrimSpace(c.Token); tok != "" {
		return tok, nil
	}
	c.mu.RLock()
	tok := c.orgTokens[org]
	c.mu.RUnlock()
	if tok != "" {
		return tok, nil
	}
	return "", fmt.Errorf("no host API token available for org %s", org)
}

func (c *HTTPHostClient) httpClient() *http.Client {
	if c.Client != nil {
		return c.Client
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (c *HTTPHostClient) post(ctx context.Context, org, path string, payload any) (int, []byte, error) {
	base := c.resolveURL(ctx)
	if base == "" {
		return 0, nil, fmt.Errorf("no core host URL configured for %s", path)
	}
	tok, err := c.resolveToken(ctx, org)
	if err != nil {
		return 0, nil, err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	return resp.StatusCode, data, err
}

// Deliver calls POST /v1/ext-host/deliver on the core org server.
func (c *HTTPHostClient) Deliver(ctx context.Context, org, agent, text, from string) *pool.Error {
	status, data, err := c.post(ctx, org, "/v1/ext-host/deliver", map[string]any{
		"org":   org,
		"agent": agent,
		"text":  text,
		"from":  from,
	})
	if err != nil {
		return pool.Errorf("unavailable", "host deliver: %v", err)
	}
	if status >= 300 {
		return decodeHostPoolError(status, data)
	}
	return nil
}

// CheckApproval calls POST /v1/ext-host/approvals/check on the core org server.
func (c *HTTPHostClient) CheckApproval(ctx context.Context, org, machine, action, what, approvalHeader string) *pool.Error {
	status, data, err := c.post(ctx, org, "/v1/ext-host/approvals/check", map[string]any{
		"org":             org,
		"machine":         machine,
		"action":          action,
		"what":            what,
		"approval_header": approvalHeader,
	})
	if err != nil {
		return pool.Errorf("unavailable", "host approval check: %v", err)
	}
	if status >= 300 {
		return decodeHostPoolError(status, data)
	}
	return nil
}

// Style returns the org's style note (empty in standalone mode when core applies style or none is fetched).
func (c *HTTPHostClient) Style(_ context.Context, _ string) string {
	return ""
}

func decodeHostPoolError(status int, body []byte) *pool.Error {
	var fail struct {
		Error *pool.Error `json:"error"`
	}
	if json.Unmarshal(body, &fail) == nil && fail.Error != nil && fail.Error.Message != "" {
		if fail.Error.Code == "" {
			fail.Error.Code = "failed"
		}
		return fail.Error
	}
	code := "failed"
	switch status {
	case http.StatusUnauthorized:
		code = "unauthorized"
	case http.StatusForbidden:
		code = "forbidden"
	case http.StatusNotFound:
		code = "not_found"
	case http.StatusBadRequest:
		code = "bad_request"
	case http.StatusGone:
		code = "expired"
	case http.StatusTooManyRequests:
		code = "rate_limited"
	case http.StatusServiceUnavailable:
		code = "unavailable"
	}
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		msg = http.StatusText(status)
	}
	return &pool.Error{Code: code, Message: msg}
}
