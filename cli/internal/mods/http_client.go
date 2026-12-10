package mods

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// SecretHeader carries the shared service-to-service secret between the org server and the mods service.
const SecretHeader = "X-Mods-Secret"

// BootHeader carries the mods service's startup epoch (Unix nanoseconds) on HTTP responses so
// the org server can reject tokens minted by an earlier crashed/restarted mods service boot.
const BootHeader = "X-Mods-Boot"

const (
	defaultMetadataURL = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/identity"
	// DefaultRequestTimeout bounds fast mods-service RPCs (list, get, put, delete, details, history).
	DefaultRequestTimeout = 30 * time.Second
	// DefaultDescribeTimeout bounds Describe, which runs Deno with a 30s execution cap.
	DefaultDescribeTimeout = 45 * time.Second
)

var defaultHTTPClient = &http.Client{
	Transport: &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	},
}

// HTTPClient is the remote ModsClient that talks to context-drop-mods over HTTP.
// Both remote Cloud Run deployments and in-process loopback mode use this client.
type HTTPClient struct {
	// BaseURL is the mods service origin, e.g. http://127.0.0.1:49201 or https://mods.run.app.
	BaseURL string
	// Secret is the shared service-to-service secret sent in X-Mods-Secret.
	Secret string
	// APIBase is the org server origin passed to mods so they can call back to the org server.
	APIBase string
	// IAMAuth controls Cloud Run IAM ID token authentication (Authorization: Bearer <id-token>).
	// nil auto-detects *.run.app hosts; *true always attaches an ID token; *false disables it.
	IAMAuth *bool
	// Timeout bounds one mod call (default DefaultTimeout). Call requests get this timeout plus a margin.
	Timeout time.Duration
	// RequestTimeout bounds non-Call requests (default DefaultRequestTimeout; Describe gets DefaultDescribeTimeout).
	RequestTimeout time.Duration
	// HTTP overrides the default HTTP client (e.g. in tests).
	HTTP *http.Client
	// MetadataURL overrides the GCP metadata server identity endpoint (for tests).
	MetadataURL string
	// ExtensionTypes, when set, supplies extension name -> TypeScript declarations for org so the
	// remote mods service exposes them via "@contextdrop/ext/<name>" in the Deno import map.
	ExtensionTypes func(org string) map[string]string

	idMu     sync.Mutex
	idToken  string
	idUntil  time.Time
	lastBoot atomic.Int64
}

// SetExtensionTypesProvider registers a provider of per-org extension TypeScript modules for the mod import map.
func (c *HTTPClient) SetExtensionTypesProvider(fn func(org string) map[string]string) {
	c.ExtensionTypes = fn
}

func (c *HTTPClient) extTypesFor(org string) map[string]string {
	if c.ExtensionTypes == nil {
		return nil
	}
	return c.ExtensionTypes(org)
}

var _ ModsClient = (*HTTPClient)(nil)

// LastBoot returns the highest X-Mods-Boot epoch observed from the mods service.
func (c *HTTPClient) LastBoot() int64 { return c.lastBoot.Load() }

func (c *HTTPClient) observeBoot(header string) {
	if header == "" {
		return
	}
	v, err := strconv.ParseInt(strings.TrimSpace(header), 10, 64)
	if err != nil || v <= 0 {
		return
	}
	for {
		cur := c.lastBoot.Load()
		if v <= cur {
			return
		}
		if c.lastBoot.CompareAndSwap(cur, v) {
			return
		}
	}
}

// CallTimeout returns the configured per-call timeout.
func (c *HTTPClient) CallTimeout() time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return DefaultTimeout
}

func (c *HTTPClient) callRequestTimeout() time.Duration {
	t := c.CallTimeout()
	margin := min(time.Minute, max(50*time.Millisecond, t/5))
	return t + margin
}

func (c *HTTPClient) requestTimeout() time.Duration {
	if c.RequestTimeout > 0 {
		return c.RequestTimeout
	}
	return DefaultRequestTimeout
}

func (c *HTTPClient) describeTimeout() time.Duration {
	if c.RequestTimeout > 0 {
		return c.RequestTimeout
	}
	return DefaultDescribeTimeout
}

func (c *HTTPClient) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return defaultHTTPClient
}

func (c *HTTPClient) useIAM() bool {
	if c.IAMAuth != nil {
		return *c.IAMAuth
	}
	u, err := url.Parse(c.BaseURL)
	return err == nil && strings.HasSuffix(u.Hostname(), ".run.app")
}

func (c *HTTPClient) identityToken(ctx context.Context) (string, error) {
	c.idMu.Lock()
	if c.idToken != "" && time.Now().Before(c.idUntil) {
		tok := c.idToken
		c.idMu.Unlock()
		return tok, nil
	}
	c.idMu.Unlock()

	u, err := url.Parse(c.BaseURL)
	if err != nil {
		return "", err
	}
	audience := u.Scheme + "://" + u.Host
	metaURL := c.MetadataURL
	if metaURL == "" {
		metaURL = defaultMetadataURL
	}
	metaCtx, cancel := context.WithTimeout(ctx, min(c.requestTimeout(), 10*time.Second))
	defer cancel()
	req, err := http.NewRequestWithContext(metaCtx, http.MethodGet, metaURL+"?audience="+url.QueryEscape(audience), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	res, err := c.httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<16))
	if err != nil {
		return "", err
	}
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("metadata server answered %d: %s", res.StatusCode, strings.TrimSpace(string(raw)))
	}
	tok := strings.TrimSpace(string(raw))
	c.idMu.Lock()
	c.idToken = tok
	c.idUntil = time.Now().Add(45 * time.Minute)
	c.idMu.Unlock()
	return tok, nil
}

func (c *HTTPClient) do(ctx context.Context, timeout time.Duration, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.BaseURL, "/")+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Secret != "" {
		req.Header.Set(SecretHeader, c.Secret)
	}
	if c.useIAM() {
		tok, err := c.identityToken(ctx)
		if err != nil {
			return Errorf("unavailable", "authenticating to the mods service: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	res, err := c.httpClient().Do(req)
	if err != nil {
		return Errorf("unavailable", "the mods service did not answer: %v", err)
	}
	defer res.Body.Close()
	c.observeBoot(res.Header.Get(BootHeader))
	raw, err := io.ReadAll(io.LimitReader(res.Body, 32<<20))
	if err != nil {
		return Errorf("unavailable", "reading response from the mods service: %v", err)
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		var fail struct {
			Error *Error `json:"error"`
		}
		if json.Unmarshal(raw, &fail) == nil && fail.Error != nil && fail.Error.Message != "" {
			if fail.Error.Code == "" {
				fail.Error.Code = codeForStatus(res.StatusCode)
			}
			return fail.Error
		}
		msg := strings.TrimSpace(string(raw))
		if msg == "" {
			msg = http.StatusText(res.StatusCode)
		}
		return &Error{Code: codeForStatus(res.StatusCode), Message: msg}
	}
	if out == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func codeForStatus(status int) string {
	switch status {
	case http.StatusNotFound:
		return "not_found"
	case http.StatusBadRequest:
		return "bad_request"
	case http.StatusUnprocessableEntity:
		return "mod_failed"
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return "unavailable"
	default:
		return "failed"
	}
}

// Describe checks a mod's source against capabilities and returns its metadata.
func (c *HTTPClient) Describe(ctx context.Context, source string, capabilities []string) (Meta, error) {
	return c.DescribeWithTypes(ctx, source, capabilities, c.extTypesFor(""))
}

// DescribeWithTypes checks a mod's source against capabilities with per-org extension TypeScript
// declarations carried to the mods service over HTTP for the Deno import map.
func (c *HTTPClient) DescribeWithTypes(ctx context.Context, source string, capabilities []string, extTypes map[string]string) (Meta, error) {
	var out Meta
	body := map[string]any{
		"source":       source,
		"capabilities": capabilities,
	}
	if len(extTypes) > 0 {
		body["extension_types"] = extTypes
	}
	err := c.do(ctx, c.describeTimeout(), http.MethodPost, "/v1/describe", body, &out)
	return out, err
}

// Put stores a validated mod.
func (c *HTTPClient) Put(ctx context.Context, org, author, source string, meta Meta) (Summary, error) {
	var out Summary
	err := c.do(ctx, c.requestTimeout(), http.MethodPut, "/v1/orgs/"+url.PathEscape(org)+"/mods/"+url.PathEscape(meta.Name), map[string]any{
		"author": author,
		"source": source,
		"meta":   meta,
	}, &out)
	return out, err
}

// List returns the org's mods.
func (c *HTTPClient) List(ctx context.Context, org string) ([]Summary, error) {
	var out []Summary
	err := c.do(ctx, c.requestTimeout(), http.MethodGet, "/v1/orgs/"+url.PathEscape(org)+"/mods", nil, &out)
	if err == nil && out == nil {
		out = []Summary{}
	}
	return out, err
}

// Get returns a deployed mod and its source.
func (c *HTTPClient) Get(ctx context.Context, org, name string) (*Mod, string, error) {
	var out struct {
		Mod    *Mod   `json:"mod"`
		Source string `json:"source"`
	}
	err := c.do(ctx, c.requestTimeout(), http.MethodGet, "/v1/orgs/"+url.PathEscape(org)+"/mods/"+url.PathEscape(name), nil, &out)
	return out.Mod, out.Source, err
}

// Delete removes a mod and its stored data.
func (c *HTTPClient) Delete(ctx context.Context, org, name string) error {
	return c.do(ctx, c.requestTimeout(), http.MethodDelete, "/v1/orgs/"+url.PathEscape(org)+"/mods/"+url.PathEscape(name), nil, nil)
}

// CallRequest is the wire payload for POST /v1/orgs/{org}/mods/{name}/call.
type CallRequest struct {
	Input            json.RawMessage   `json:"input"`
	Caller           Caller            `json:"caller"`
	OriginHost       string            `json:"origin_host,omitempty"`
	OriginMachine    string            `json:"origin_machine,omitempty"`
	BlockGitHubWrite bool              `json:"block_github_write,omitempty"`
	Depth            int               `json:"depth,omitempty"`
	APIBase          string            `json:"api_base,omitempty"`
	ExtensionTypes   map[string]string `json:"extension_types,omitempty"`
}

// Call executes a mod on the mods service.
func (c *HTTPClient) Call(ctx context.Context, org, name string, input json.RawMessage, caller Caller, depth int) (json.RawMessage, error) {
	var out struct {
		Output json.RawMessage `json:"output"`
	}
	err := c.do(ctx, c.callRequestTimeout(), http.MethodPost, "/v1/orgs/"+url.PathEscape(org)+"/mods/"+url.PathEscape(name)+"/call", CallRequest{
		Input:            input,
		Caller:           caller,
		OriginHost:       caller.OriginHost,
		OriginMachine:    caller.OriginMachine,
		BlockGitHubWrite: caller.BlockGitHubWrite,
		Depth:            depth,
		APIBase:          c.APIBase,
		ExtensionTypes:   c.extTypesFor(org),
	}, &out)
	return out.Output, err
}

// DeleteOrg removes every mod an org has and all of their data. It is idempotent.
func (c *HTTPClient) DeleteOrg(ctx context.Context, org string) error {
	return c.do(ctx, c.requestTimeout(), http.MethodDelete, "/v1/orgs/"+url.PathEscape(org), nil, nil)
}

// Details returns the org's mods with their source and call usage.
func (c *HTTPClient) Details(ctx context.Context, org string) ([]Detail, error) {
	var out []Detail
	err := c.do(ctx, c.requestTimeout(), http.MethodGet, "/v1/orgs/"+url.PathEscape(org)+"/details", nil, &out)
	if err == nil && out == nil {
		out = []Detail{}
	}
	return out, err
}

// History returns one mod with its past sources and call usage.
func (c *HTTPClient) History(ctx context.Context, org, name string) (History, error) {
	var out History
	err := c.do(ctx, c.requestTimeout(), http.MethodGet, "/v1/orgs/"+url.PathEscape(org)+"/mods/"+url.PathEscape(name)+"/history", nil, &out)
	return out, err
}
