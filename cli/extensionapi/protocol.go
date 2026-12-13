package extensionapi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// HTTP headers for signed core <-> remote extension calls.
const (
	HeaderOrg       = "X-ContextDrop-Org"
	HeaderTimestamp = "X-ContextDrop-Timestamp"
	HeaderSignature = "X-ContextDrop-Signature"
	HeaderHostURL   = "X-ContextDrop-Host-URL"
	HeaderHostToken = "X-ContextDrop-Host-Token"

	// HostTokenPrefix starts every stateless HMAC-signed Host API token minted by the org server.
	HostTokenPrefix = "cde_"

	// DefaultSignatureSkew is the allowed clock skew on signed core -> extension requests.
	DefaultSignatureSkew = 5 * time.Minute
)

type approvalHeaderKey struct{}

// WithApprovalHeader attaches an X-ContextDrop-Approval header value to ctx so RemoteBinding
// and LocalBinding command handlers forward owner-approval handshakes end-to-end.
func WithApprovalHeader(ctx context.Context, value string) context.Context {
	if value == "" {
		return ctx
	}
	return context.WithValue(ctx, approvalHeaderKey{}, value)
}

// ApprovalHeader returns the X-ContextDrop-Approval value attached to ctx, if any.
func ApprovalHeader(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(approvalHeaderKey{}).(string)
	return v
}

// SignRequest computes the HMAC-SHA256 signature for a core -> extension HTTP request:
//
//	HMAC-SHA256(secret, timestamp + "." + method + "." + path + "." + sha256Hex(body))
//
// Returned with the "sha256=" prefix.
func SignRequest(secret, method, path string, body []byte, ts int64) string {
	bodySum := sha256.Sum256(body)
	payload := fmt.Sprintf("%d.%s.%s.%s", ts, strings.ToUpper(method), path, hex.EncodeToString(bodySum[:]))
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifyRequest checks the timestamp and HMAC-SHA256 signature on an incoming core -> extension request.
// When secret is empty, verification always fails so callers never accidentally accept unsigned calls.
func VerifyRequest(secret, method, path string, body []byte, tsHeader, sigHeader string, now time.Time) bool {
	if secret == "" || tsHeader == "" || sigHeader == "" {
		return false
	}
	ts, err := strconv.ParseInt(tsHeader, 10, 64)
	if err != nil {
		return false
	}
	diff := now.Unix() - ts
	if diff < 0 {
		diff = -diff
	}
	if time.Duration(diff)*time.Second > DefaultSignatureSkew {
		return false
	}
	want := SignRequest(secret, method, path, body, ts)
	return subtle.ConstantTimeCompare([]byte(want), []byte(sigHeader)) == 1
}

// HostGrant is the payload carried by a signed Host API token (`cde_...`) authorizing a remote
// extension to call back into the org server's Host API with only its approved `needs`.
type HostGrant struct {
	Org       string `json:"org"`
	Extension string `json:"ext"`
	Needs     []Need `json:"needs,omitempty"`
	Exp       int64  `json:"exp"`
}

// HasNeed reports whether the grant includes permission n.
func (g HostGrant) HasNeed(n Need) bool { return slices.Contains(g.Needs, n) }

// SignHostGrant mints a stateless HMAC-SHA256 signed Host API token (`cde_<payload>.<sig>`).
func SignHostGrant(secret string, g HostGrant) (string, error) {
	if secret == "" {
		return "", errors.New("host token signing secret is empty")
	}
	if g.Org == "" || g.Extension == "" {
		return "", errors.New("host grant requires org and extension")
	}
	raw, err := json.Marshal(g)
	if err != nil {
		return "", err
	}
	body := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(HostTokenPrefix + body))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return HostTokenPrefix + body + "." + sig, nil
}

// VerifyHostGrant validates a signed `cde_` Host API token and returns its grant.
func VerifyHostGrant(secret, token string, now time.Time) (HostGrant, bool) {
	if secret == "" || !strings.HasPrefix(token, HostTokenPrefix) {
		return HostGrant{}, false
	}
	rest := strings.TrimPrefix(token, HostTokenPrefix)
	body, sig, ok := strings.Cut(rest, ".")
	if !ok || body == "" || sig == "" {
		return HostGrant{}, false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(HostTokenPrefix + body))
	want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(want), []byte(sig)) != 1 {
		return HostGrant{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return HostGrant{}, false
	}
	var g HostGrant
	if err := json.Unmarshal(raw, &g); err != nil {
		return HostGrant{}, false
	}
	if g.Org == "" || g.Extension == "" || g.Exp <= now.Unix() {
		return HostGrant{}, false
	}
	return g, true
}

// Wire types for the core -> remote extension HTTP protocol.

// RemoteCaller is the JSON-serializable form of Caller sent to remote extensions.
type RemoteCaller struct {
	FollowUpRef   string   `json:"follow_up_ref,omitempty"`
	Org           string   `json:"org"`
	Machine       string   `json:"machine,omitempty"`
	Mod           string   `json:"mod,omitempty"`
	ReplyTo       string   `json:"reply_to,omitempty"`
	Can           []string `json:"can,omitempty"`
	OriginMachine string   `json:"origin_machine,omitempty"`
	OriginHost    string   `json:"origin_host,omitempty"`
}

// ToRemoteCaller converts Caller to RemoteCaller.
func ToRemoteCaller(c Caller) RemoteCaller {
	var can []string
	for k, ok := range c.can {
		if ok {
			can = append(can, k)
		}
	}
	slices.Sort(can)
	return RemoteCaller{
		Org:           c.Org,
		Machine:       c.Machine,
		Mod:           c.Mod,
		ReplyTo:       c.ReplyTo,
		Can:           can,
		OriginMachine: c.OriginMachine,
		OriginHost:    c.OriginHost,
		FollowUpRef:   c.FollowUpRef,
	}
}

// ToCaller converts RemoteCaller back to Caller.
func (rc RemoteCaller) ToCaller() Caller {
	var can map[string]bool
	if len(rc.Can) > 0 {
		can = make(map[string]bool, len(rc.Can))
		for _, k := range rc.Can {
			can[k] = true
		}
	}
	c := NewCaller(rc.Org, rc.Machine, rc.Mod, can)
	c.ReplyTo = rc.ReplyTo
	c.OriginMachine = rc.OriginMachine
	c.OriginHost = rc.OriginHost
	c.FollowUpRef = rc.FollowUpRef
	return c
}

type RemoteSendRequest struct {
	Org     string       `json:"org"`
	Caller  RemoteCaller `json:"caller"`
	Target  string       `json:"target"`
	Text    string       `json:"text"`
	From    string       `json:"from"`
	ReplyTo string       `json:"reply_to,omitempty"`
}

type RemoteCallRequest struct {
	Org    string          `json:"org"`
	Caller RemoteCaller    `json:"caller"`
	Input  json.RawMessage `json:"input"`
}

type RemoteConnectRequest struct {
	Org         string `json:"org"`
	State       string `json:"state"`
	RedirectURL string `json:"redirect_url,omitempty"`
}

type RemoteConnectResponse struct {
	URL string `json:"url"`
	OK  bool   `json:"ok"`
}

type RemoteFinishConnectRequest struct {
	Org   string              `json:"org"`
	By    string              `json:"by"`
	Code  string              `json:"code"`
	State string              `json:"state,omitempty"`
	Query map[string][]string `json:"query,omitempty"`
}

type RemoteSetupFormRequest struct {
	Org    string            `json:"org"`
	By     string            `json:"by"`
	Values map[string]string `json:"values"`
}

type RemoteOrgRequest struct {
	Org string `json:"org"`
}

type RemoteDisconnectResponse struct {
	WasConnected bool `json:"was_connected"`
}

type RemoteIconRequest struct {
	Org         string `json:"org"`
	Agent       string `json:"agent,omitempty"`
	App         string `json:"app"`
	ImageBase64 string `json:"image_base64"`
}

type RemoteWebhookRequest struct {
	Org        string              `json:"org,omitempty"`
	Method     string              `json:"method"`
	Path       string              `json:"path"`
	Query      string              `json:"query,omitempty"`
	Headers    map[string][]string `json:"headers,omitempty"`
	BodyBase64 string              `json:"body_base64,omitempty"`
}

type RemoteWebhookResponse struct {
	Status     int                 `json:"status"`
	Headers    map[string][]string `json:"headers,omitempty"`
	BodyBase64 string              `json:"body_base64,omitempty"`
}

// RemoteConfig configures a RemoteBinding communicating with an external extension service over HTTP.
type RemoteConfig struct {
	URL      string
	Manifest Manifest
	// Secret signs core -> extension HTTP requests with HMAC-SHA256.
	Secret string
	// ApprovedNeeds are the Host API permissions the org owner approved for this extension.
	ApprovedNeeds []Need
	// HostURL is the org server base URL sent in X-ContextDrop-Host-URL so the extension can call the Host API.
	HostURL func() string
	// MintHostToken mints a short-lived Host API token for (org, ext, ApprovedNeeds).
	MintHostToken func(org string) (string, error)
	// Client is the HTTP client to use (defaults to a 30s timeout client).
	Client *http.Client
}

// RemoteBinding implements Binding by forwarding calls to a remote extension service over signed HTTP.
type RemoteBinding struct {
	cfg    RemoteConfig
	client *http.Client
}

var _ Binding = (*RemoteBinding)(nil)

// NewRemoteBinding constructs a RemoteBinding for a remote HTTP extension.
func NewRemoteBinding(cfg RemoteConfig) *RemoteBinding {
	cfg.URL = strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	cl := cfg.Client
	if cl == nil {
		cl = &http.Client{Timeout: 30 * time.Second}
	}
	return &RemoteBinding{cfg: cfg, client: noRedirects(cl)}
}

// noRedirects is client, never following a redirect. A call to an extension carries the org's Host API
// token and a signed body, and Go keeps headers of its own making across hosts: followed, a redirect
// would hand both to wherever the extension pointed, an address inside the server's network included.
func noRedirects(client *http.Client) *http.Client {
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &c
}

func (b *RemoteBinding) Manifest() Manifest   { return b.cfg.Manifest }
func (b *RemoteBinding) Remote() bool         { return true }
func (b *RemoteBinding) URL() string          { return b.cfg.URL }
func (b *RemoteBinding) InProcess() Extension { return nil }
func (b *RemoteBinding) Owns(target string) bool {
	return b.cfg.Manifest.MatchesTarget(target)
}

// FetchManifest fetches and validates GET <baseURL>/manifest from a remote extension.
func FetchManifest(ctx context.Context, client *http.Client, baseURL, secret string) (Manifest, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return Manifest{}, fmt.Errorf("invalid extension URL %q (must start with http:// or https://)", baseURL)
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	client = noRedirects(client)
	path := "/manifest"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+path, nil)
	if err != nil {
		return Manifest{}, err
	}
	if secret != "" {
		ts := time.Now().Unix()
		req.Header.Set(HeaderTimestamp, strconv.FormatInt(ts, 10))
		req.Header.Set(HeaderSignature, SignRequest(secret, http.MethodGet, path, nil, ts))
	}
	resp, err := client.Do(req)
	if err != nil {
		return Manifest{}, fmt.Errorf("reach extension at %s: %w", baseURL, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return Manifest{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return Manifest{}, fmt.Errorf("extension %s/manifest returned HTTP %d: %s", baseURL, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, fmt.Errorf("decode manifest from %s: %w", baseURL, err)
	}
	if err := m.Validate(); err != nil {
		return Manifest{}, fmt.Errorf("invalid manifest from %s: %w", baseURL, err)
	}
	return m, nil
}

func (b *RemoteBinding) do(ctx context.Context, org, method, path string, payload any) (int, []byte, error) {
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, b.cfg.URL+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if org != "" {
		req.Header.Set(HeaderOrg, org)
	}
	if b.cfg.HostURL != nil {
		if hu := strings.TrimRight(b.cfg.HostURL(), "/"); hu != "" {
			req.Header.Set(HeaderHostURL, hu)
		}
	}
	if org != "" && b.cfg.MintHostToken != nil {
		if tok, err := b.cfg.MintHostToken(org); err == nil && tok != "" {
			req.Header.Set(HeaderHostToken, tok)
		}
	}
	if hdr := ApprovalHeader(ctx); hdr != "" {
		req.Header.Set(HeaderApproval, hdr)
	}
	if strings.TrimSpace(b.cfg.Secret) == "" {
		return 0, nil, errors.New("remote extension signing secret is empty")
	}
	ts := time.Now().Unix()
	req.Header.Set(HeaderTimestamp, strconv.FormatInt(ts, 10))
	req.Header.Set(HeaderSignature, SignRequest(b.cfg.Secret, method, path, body, ts))
	resp, err := b.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	return resp.StatusCode, data, err
}

func parseRemotePoolError(status int, body []byte) *Error {
	var fail struct {
		Error *Error `json:"error"`
	}
	if json.Unmarshal(body, &fail) == nil && fail.Error != nil && fail.Error.Message != "" {
		if fail.Error.Code == "" {
			fail.Error.Code = "failed"
		}
		return fail.Error
	}
	code := "failed"
	switch status {
	case http.StatusNotFound:
		code = "not_found"
	case http.StatusForbidden:
		code = "forbidden"
	case http.StatusBadRequest:
		code = "bad_request"
	case http.StatusConflict:
		code = "refused"
	case http.StatusServiceUnavailable:
		code = "unavailable"
	}
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		msg = http.StatusText(status)
	}
	return &Error{Code: code, Message: msg}
}

func (b *RemoteBinding) Send(ctx context.Context, c Caller, target, text, from, replyTo string) (SendResult, *Error) {
	status, data, err := b.do(ctx, c.Org, http.MethodPost, "/send", RemoteSendRequest{
		Org: c.Org, Caller: ToRemoteCaller(c), Target: target, Text: text, From: from, ReplyTo: replyTo,
	})
	if err != nil {
		return SendResult{}, Errorf("unavailable", "extension %s: %v", b.cfg.Manifest.Name, err)
	}
	if status >= 300 {
		return SendResult{}, parseRemotePoolError(status, data)
	}
	var res SendResult
	if err := json.Unmarshal(data, &res); err != nil {
		return SendResult{}, Errorf("failed", "extension %s returned invalid send result: %v", b.cfg.Manifest.Name, err)
	}
	return res, nil
}

func (b *RemoteBinding) CallMethod(w http.ResponseWriter, r *http.Request, c Caller, method string) bool {
	// Check whether method is known if capabilities declare explicit methods, or forward directly.
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		WriteError(w, http.StatusBadRequest, "bad_request", "could not read request body")
		return true
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = []byte("{}")
	}
	ctx := r.Context()
	if hdr := r.Header.Get(HeaderApproval); hdr != "" {
		ctx = WithApprovalHeader(ctx, hdr)
	}
	status, data, err := b.do(ctx, c.Org, http.MethodPost, "/call/"+url.PathEscape(method), RemoteCallRequest{
		Org: c.Org, Caller: ToRemoteCaller(c), Input: json.RawMessage(raw),
	})
	if err != nil {
		WriteError(w, http.StatusBadGateway, "unavailable", fmt.Sprintf("extension %s: %v", b.cfg.Manifest.Name, err))
		return true
	}
	if status == http.StatusNotFound {
		var fail struct {
			Error *Error `json:"error"`
		}
		if json.Unmarshal(data, &fail) == nil && fail.Error != nil && fail.Error.Code == "unknown_method" {
			return false
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
	return true
}

func (b *RemoteBinding) CallTool(ctx context.Context, c Caller, tool string, args json.RawMessage) (string, error) {
	method := tool
	for _, ts := range b.cfg.Manifest.Tools {
		if ts.Name == tool {
			method = ts.EffectiveMethod()
			break
		}
	}
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage("{}")
	}
	status, data, err := b.do(ctx, c.Org, http.MethodPost, "/call/"+url.PathEscape(method), RemoteCallRequest{
		Org: c.Org, Caller: ToRemoteCaller(c), Input: args,
	})
	if err != nil {
		return "", fmt.Errorf("extension %s: %w", b.cfg.Manifest.Name, err)
	}
	return decodeMethodResponse(status, data)
}

func (b *RemoteBinding) RunCommand(ctx context.Context, req CommandRequest) (CommandResponse, error) {
	parts := make([]string, len(req.Command))
	for i, p := range req.Command {
		parts[i] = url.PathEscape(p)
	}
	path := "/command"
	if len(parts) > 0 {
		path += "/" + strings.Join(parts, "/")
	}
	wire := struct {
		Org          string            `json:"org"`
		Caller       RemoteCaller      `json:"caller"`
		Command      []string          `json:"command"`
		Args         []string          `json:"args,omitempty"`
		Flags        map[string]any    `json:"flags,omitempty"`
		FormValues   map[string]string `json:"form_values,omitempty"`
		Continuation string            `json:"continuation,omitempty"`
		Poll         bool              `json:"poll,omitempty"`
	}{
		Org: req.Org, Caller: ToRemoteCaller(req.Caller), Command: req.Command,
		Args: req.Args, Flags: req.Flags, FormValues: req.FormValues,
		Continuation: req.Continuation, Poll: req.Poll,
	}
	status, data, err := b.do(ctx, req.Org, http.MethodPost, path, wire)
	if err != nil {
		return CommandResponse{}, Errorf("unavailable", "extension %s: %v", b.cfg.Manifest.Name, err)
	}
	if status >= 300 {
		return CommandResponse{}, parseRemotePoolError(status, data)
	}
	var out CommandResponse
	if err := json.Unmarshal(data, &out); err != nil {
		return CommandResponse{}, fmt.Errorf("extension %s returned invalid command response: %w", b.cfg.Manifest.Name, err)
	}
	return out, nil
}

func (b *RemoteBinding) Summary(ctx context.Context, org string) (Summary, bool) {
	if !b.cfg.Manifest.HasFeature(FeatureSummary) && b.cfg.Manifest.Summary == nil {
		return Summary{}, false
	}
	status, data, err := b.do(ctx, org, http.MethodPost, "/summary", RemoteOrgRequest{Org: org})
	if err != nil || status >= 300 {
		return Summary{
			Name:      b.cfg.Manifest.Name,
			Title:     b.cfg.Manifest.DisplayTitle(),
			Connected: false,
			Detail:    "unreachable",
		}, true
	}
	var sum Summary
	if err := json.Unmarshal(data, &sum); err != nil {
		return Summary{Name: b.cfg.Manifest.Name, Title: b.cfg.Manifest.DisplayTitle()}, true
	}
	sum.Name = b.cfg.Manifest.Name
	if sum.Title == "" {
		sum.Title = b.cfg.Manifest.DisplayTitle()
	}
	return sum, true
}

func (b *RemoteBinding) Disconnect(ctx context.Context, org string) (bool, error) {
	if !b.cfg.Manifest.HasFeature(FeatureDisconnect) {
		return false, nil
	}
	status, data, err := b.do(ctx, org, http.MethodPost, "/disconnect", RemoteOrgRequest{Org: org})
	if err != nil {
		return false, err
	}
	if status >= 300 {
		return false, parseRemotePoolError(status, data)
	}
	var res RemoteDisconnectResponse
	if err := json.Unmarshal(data, &res); err != nil {
		return false, err
	}
	return res.WasConnected, nil
}

func (b *RemoteBinding) ConnectURL(ctx context.Context, org, state string) (string, bool) {
	if !b.cfg.Manifest.HasFeature(FeatureConnect) {
		return "", false
	}
	status, data, err := b.do(ctx, org, http.MethodPost, "/connect", RemoteConnectRequest{Org: org, State: state})
	if err != nil || status >= 300 {
		return "", false
	}
	var res RemoteConnectResponse
	if err := json.Unmarshal(data, &res); err != nil {
		return "", false
	}
	return res.URL, res.OK && res.URL != ""
}

func (b *RemoteBinding) FinishConnect(r *http.Request, org, by, code, state string) error {
	if !b.cfg.Manifest.HasFeature(FeatureConnect) {
		return Errorf("unsupported", "extension %q does not support connect", b.cfg.Manifest.Name)
	}
	var q map[string][]string
	if r != nil && r.URL != nil {
		q = r.URL.Query()
	}
	ctx := context.Background()
	if r != nil {
		ctx = r.Context()
	}
	status, data, err := b.do(ctx, org, http.MethodPost, "/connect/finish", RemoteFinishConnectRequest{
		Org: org, By: by, Code: code, State: state, Query: q,
	})
	if err != nil {
		return err
	}
	if status >= 300 {
		perr := parseRemotePoolError(status, data)
		if perr.Code == "taken" {
			return fmt.Errorf("%s: %w", perr.Message, ErrTaken)
		}
		return perr
	}
	return nil
}

func (b *RemoteBinding) SetupForm(ctx context.Context, org, by string, values map[string]string) error {
	if !b.cfg.Manifest.HasFeature(FeatureForm) {
		return Errorf("unsupported", "extension %q does not support form setup", b.cfg.Manifest.Name)
	}
	status, data, err := b.do(ctx, org, http.MethodPost, "/setup", RemoteSetupFormRequest{Org: org, By: by, Values: values})
	if err != nil {
		return err
	}
	if status >= 300 {
		return parseRemotePoolError(status, data)
	}
	return nil
}

func (b *RemoteBinding) SetIcon(ctx context.Context, org, app string, image []byte) error {
	if !b.cfg.Manifest.HasFeature(FeatureIcons) {
		return Errorf("unsupported", "extension %q does not support icons", b.cfg.Manifest.Name)
	}
	status, data, err := b.do(ctx, org, http.MethodPost, "/icon", RemoteIconRequest{
		Org: org, App: app, ImageBase64: base64.StdEncoding.EncodeToString(image),
	})
	if err != nil {
		return err
	}
	if status >= 300 {
		return parseRemotePoolError(status, data)
	}
	return nil
}

func (b *RemoteBinding) SetAgentIcon(ctx context.Context, org, agent, app string, image []byte) error {
	if !b.cfg.Manifest.HasFeature(FeatureAgentIcons) {
		return Errorf("unsupported", "extension %q does not support agent icons", b.cfg.Manifest.Name)
	}
	status, data, err := b.do(ctx, org, http.MethodPost, "/agent-icon", RemoteIconRequest{
		Org: org, Agent: agent, App: app, ImageBase64: base64.StdEncoding.EncodeToString(image),
	})
	if err != nil {
		return err
	}
	if status >= 300 {
		return parseRemotePoolError(status, data)
	}
	return nil
}

// webhookAnswer reports whether a header of an extension's answer to a webhook reaches whoever called it:
// what describes the answer, and the extension's own X- headers. The rest are dropped: the answer is served
// from the server's origin, where a Set-Cookie or a CORS header would be the server's.
func webhookAnswer(header string) bool {
	h := http.CanonicalHeaderKey(header)
	return strings.HasPrefix(h, "X-") || slices.Contains([]string{"Content-Type", "Content-Language", "Cache-Control", "Retry-After", "Location"}, h)
}

// webhookCredential reports whether a webhook's header says who its caller is to the server, not to the
// extension: a browser signed in to the console sends its session to any path on the server's origin.
func webhookCredential(header string) bool {
	switch http.CanonicalHeaderKey(header) {
	case "Cookie", "Authorization", "Proxy-Authorization", http.CanonicalHeaderKey(HeaderHostToken), http.CanonicalHeaderKey(HeaderApproval):
		return true
	}
	return false
}

func (b *RemoteBinding) ForwardWebhook(w http.ResponseWriter, r *http.Request, org, path string) bool {
	if !b.cfg.Manifest.HasFeature(FeatureWebhooks) && len(b.cfg.Manifest.Webhooks) == 0 {
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		WriteError(w, http.StatusBadRequest, "bad_request", "could not read webhook body")
		return true
	}
	cleanPath := "/" + strings.TrimPrefix(path, "/")
	headers := map[string][]string{}
	for k, v := range r.Header {
		if !webhookCredential(k) {
			headers[k] = slices.Clone(v)
		}
	}
	status, data, err := b.do(r.Context(), org, http.MethodPost, "/webhook"+cleanPath, RemoteWebhookRequest{
		Org:        org,
		Method:     r.Method,
		Path:       cleanPath,
		Query:      r.URL.RawQuery,
		Headers:    headers,
		BodyBase64: base64.StdEncoding.EncodeToString(raw),
	})
	if err != nil {
		WriteError(w, http.StatusBadGateway, "unavailable", fmt.Sprintf("extension %s: %v", b.cfg.Manifest.Name, err))
		return true
	}
	if status >= 300 && !json.Valid(data) {
		http.Error(w, string(data), status)
		return true
	}
	var res RemoteWebhookResponse
	if json.Unmarshal(data, &res) == nil && res.Status >= 100 && res.Status <= 599 {
		for k, vs := range res.Headers {
			if !webhookAnswer(k) {
				continue
			}
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		// The answer is the extension's, served from the server's own origin: nothing in it runs there.
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(res.Status)
		if res.BodyBase64 != "" {
			if decoded, err := base64.StdEncoding.DecodeString(res.BodyBase64); err == nil {
				_, _ = w.Write(decoded)
			}
		}
		return true
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
	return true
}

// Approved reports the host permissions granted to this remote binding.
func (b *RemoteBinding) Approved(n Need) bool { return slices.Contains(b.cfg.ApprovedNeeds, n) }
