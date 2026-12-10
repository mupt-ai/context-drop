package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// ApprovalChallenge is returned when an owner must approve a privileged action (such as setup or
// disconnect) in the browser before the action proceeds.
type ApprovalChallenge struct {
	URL  string `json:"url"`
	Code string `json:"code"`
}

// SlackHost is the narrow host interface Slack depends on, matching Manifest.Needs 1:1:
// deliver, ask, address, agent_name, routing, approvals, entries.
// In-process mode wraps extensions.Host; standalone HTTP mode calls core's Host API with cde_ tokens.
type SlackHost interface {
	// NeedDeliver
	Deliver(ctx context.Context, org, agent, text, from string) *pool.Error
	DeliverWatched(ctx context.Context, org, agent, text, from string, w extensions.Watch, files ...pool.Attachment) *pool.Error

	// NeedAsk
	Ask(ctx context.Context, org, agent, question, from string) (string, *pool.Error)

	// NeedAddress
	Address(ctx context.Context, org, address string) (string, *pool.Error)

	// NeedAgentName
	AgentName(ctx context.Context, org, agent string) string
	MachinePhoto(ctx context.Context, org, machine string) string

	// NeedRouting
	Front(ctx context.Context, org string, from extensions.Sender) (agent string, ok bool)
	AsApp(ctx context.Context, org, agent string) bool
	Reached(ctx context.Context, org, agent, channel string)
	Listeners(ctx context.Context, org string, from extensions.Sender) []extensions.Listener
	MayReach(ctx context.Context, org, machine string, r extensions.Reach) error
	Style(ctx context.Context, org string) string
	HasOrg(ctx context.Context, org string) bool

	// NeedApprovals
	Approved(w http.ResponseWriter, r *http.Request, c extensions.Caller, action, what string) bool
	CheckApproval(ctx context.Context, c extensions.Caller, action, what string) (*ApprovalChallenge, error)

	// NeedEntries
	Connection(ctx context.Context, r *http.Request, org, by, name, workspace string, connected bool)

	// Runtime metadata & browser handoff
	PublicURL() string
	HandOff(w http.ResponseWriter, r *http.Request) bool
	Log() *slog.Logger
}

// hostSealer adapts extensions.Host.Seal/Unseal to Sealer for in-process compatibility.
type hostSealer struct{ h extensions.Host }

func (s hostSealer) Seal(plain string) (string, error)    { return s.h.Seal(plain) }
func (s hostSealer) Unseal(sealed string) (string, error) { return s.h.Unseal(sealed) }

// inProcessHost adapts the core extensions.Host to the narrowed SlackHost interface.
type inProcessHost struct {
	h extensions.Host
}

var _ SlackHost = (*inProcessHost)(nil)

func newInProcessHost(h extensions.Host) *inProcessHost { return &inProcessHost{h: h} }

func (h *inProcessHost) Deliver(ctx context.Context, org, agent, text, from string) *pool.Error {
	return h.h.Deliver(ctx, org, agent, text, from)
}

func (h *inProcessHost) DeliverWatched(ctx context.Context, org, agent, text, from string, w extensions.Watch, files ...pool.Attachment) *pool.Error {
	return h.h.DeliverWatched(ctx, org, agent, text, from, w, files...)
}

func (h *inProcessHost) Ask(ctx context.Context, org, agent, question, from string) (string, *pool.Error) {
	return h.h.Ask(ctx, org, agent, question, from)
}

func (h *inProcessHost) Address(_ context.Context, org, address string) (string, *pool.Error) {
	return h.h.Address(org, address)
}

func (h *inProcessHost) AgentName(_ context.Context, org, agent string) string {
	return h.h.AgentName(org, agent)
}

func (h *inProcessHost) MachinePhoto(_ context.Context, org, machine string) string {
	return h.h.MachinePhoto(org, machine)
}

func (h *inProcessHost) Front(_ context.Context, org string, from extensions.Sender) (string, bool) {
	return h.h.Front(org, from)
}

func (h *inProcessHost) AsApp(_ context.Context, org, agent string) bool {
	return h.h.AsApp(org, agent)
}

func (h *inProcessHost) Reached(_ context.Context, org, agent, channel string) {
	h.h.Reached(org, agent, channel)
}

func (h *inProcessHost) Listeners(_ context.Context, org string, from extensions.Sender) []extensions.Listener {
	return h.h.Listeners(org, from)
}

func (h *inProcessHost) MayReach(_ context.Context, org, machine string, r extensions.Reach) error {
	return h.h.MayReach(org, machine, r)
}

func (h *inProcessHost) Style(_ context.Context, org string) string {
	return h.h.Style(org)
}

func (h *inProcessHost) HasOrg(_ context.Context, org string) bool {
	return h.h.HasOrg(org)
}

func (h *inProcessHost) Approved(w http.ResponseWriter, r *http.Request, c extensions.Caller, action, what string) bool {
	return h.h.Approved(w, r, c, action, what)
}

// CheckApproval invokes extensions.Host.Approved via a synthetic recorder so declarative commands
// can surface owner-approval challenges as open_and_wait steps without an HTTP ResponseWriter.
func (h *inProcessHost) CheckApproval(ctx context.Context, c extensions.Caller, action, what string) (*ApprovalChallenge, error) {
	rec := &approvalRecorder{header: http.Header{}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/"+url.PathEscape(c.Org)+"/slack/"+action, nil)
	if err != nil {
		return nil, err
	}
	if h.h.Approved(rec, req, c, action, what) {
		return nil, nil
	}
	var body struct {
		Approval *ApprovalChallenge `json:"approval"`
		Error    *pool.Error        `json:"error"`
	}
	if json.Unmarshal(rec.buf.Bytes(), &body) == nil {
		if body.Approval != nil && body.Approval.URL != "" {
			return body.Approval, nil
		}
		if body.Error != nil && body.Error.Message != "" {
			return nil, body.Error
		}
	}
	return nil, pool.Errorf("forbidden", "owner approval required for %s", action)
}

func (h *inProcessHost) Connection(_ context.Context, r *http.Request, org, by, name, workspace string, connected bool) {
	h.h.Connection(r, org, by, name, workspace, connected)
}

func (h *inProcessHost) PublicURL() string { return h.h.PublicURL() }

func (h *inProcessHost) HandOff(w http.ResponseWriter, r *http.Request) bool {
	return h.h.HandOff(w, r)
}

func (h *inProcessHost) Log() *slog.Logger { return h.h.Log() }

type approvalRecorder struct {
	header http.Header
	code   int
	buf    bytes.Buffer
}

func (r *approvalRecorder) Header() http.Header         { return r.header }
func (r *approvalRecorder) WriteHeader(code int)        { r.code = code }
func (r *approvalRecorder) Write(p []byte) (int, error) { return r.buf.Write(p) }

// ── HTTP Host API client for standalone Slack service ───────────────────────

// HostCallContext carries the per-request Host API URL and signed cde_ token sent by core on
// X-ContextDrop-Host-URL / X-ContextDrop-Host-Token headers. Carrying it in context.Context lets
// async webhook delivery goroutines authenticate Host API callbacks cleanly.
type HostCallContext struct {
	URL   string
	Token string
}

type hostCtxKey struct{}

// WithHostContext attaches per-request Host API credentials to ctx.
func WithHostContext(ctx context.Context, hc HostCallContext) context.Context {
	return context.WithValue(ctx, hostCtxKey{}, hc)
}

// HostContextFrom extracts per-request Host API credentials from ctx.
func HostContextFrom(ctx context.Context) (HostCallContext, bool) {
	hc, ok := ctx.Value(hostCtxKey{}).(HostCallContext)
	return hc, ok && hc.URL != "" && hc.Token != ""
}

// HTTPHost implements SlackHost by calling Context Drop core's Host API over HTTP using signed
// cde_ tokens. Used when Slack runs as a standalone extension service.
type HTTPHost struct {
	// DefaultHostURL is the fallback Host API base URL when ctx has no X-ContextDrop-Host-URL.
	DefaultHostURL string
	// PublicBaseURL is the public origin Slack reaches for webhooks, OAuth redirects, and icons.
	PublicBaseURL string
	// TokenForOrg optionally supplies a Host API token for org when ctx carries none (e.g. bot
	// webhooks resolved locally or tests).
	TokenForOrg func(ctx context.Context, org string) (string, error)
	Client      *http.Client
	Logger      *slog.Logger
}

var _ SlackHost = (*HTTPHost)(nil)

func (h *HTTPHost) httpClient() *http.Client {
	if h.Client != nil {
		return h.Client
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (h *HTTPHost) resolveHost(ctx context.Context, org string) (baseURL, token string, err error) {
	if hc, ok := HostContextFrom(ctx); ok {
		return strings.TrimRight(hc.URL, "/"), hc.Token, nil
	}
	baseURL = strings.TrimRight(h.DefaultHostURL, "/")
	if baseURL == "" {
		return "", "", errors.New("no host API URL available")
	}
	if h.TokenForOrg != nil {
		token, err = h.TokenForOrg(ctx, org)
		if err != nil {
			return "", "", err
		}
	}
	if token == "" {
		return "", "", errors.New("no host API token available")
	}
	return baseURL, token, nil
}

func (h *HTTPHost) post(ctx context.Context, org, path string, reqBody, out any) (int, []byte, error) {
	baseURL, tok, err := h.resolveHost(ctx, org)
	if err != nil {
		return 0, nil, err
	}
	var body []byte
	if reqBody != nil {
		body, err = json.Marshal(reqBody)
		if err != nil {
			return 0, nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/ext-host/"+strings.TrimPrefix(path, "/"), bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set(extensions.HeaderOrg, org)
	resp, err := h.httpClient().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if resp.StatusCode >= 300 {
		return resp.StatusCode, data, parseHostPoolError(resp.StatusCode, data)
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, data, err
		}
	}
	return resp.StatusCode, data, nil
}

func parseHostPoolError(status int, body []byte) *pool.Error {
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
	case http.StatusNotFound:
		code = "not_found"
	case http.StatusForbidden:
		code = "forbidden"
	case http.StatusBadRequest:
		code = "bad_request"
	case http.StatusServiceUnavailable:
		code = "unavailable"
	}
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		msg = http.StatusText(status)
	}
	return &pool.Error{Code: code, Message: msg}
}

func asHostPoolErr(err error) *pool.Error {
	if err == nil {
		return nil
	}
	var pe *pool.Error
	if errors.As(err, &pe) {
		return pe
	}
	return pool.Errorf("unavailable", "%v", err)
}

func (h *HTTPHost) Deliver(ctx context.Context, org, agent, text, from string) *pool.Error {
	_, _, err := h.post(ctx, org, "deliver", map[string]any{
		"org": org, "agent": agent, "text": text, "from": from,
	}, nil)
	return asHostPoolErr(err)
}

func (h *HTTPHost) DeliverWatched(ctx context.Context, org, agent, text, from string, w extensions.Watch, files ...pool.Attachment) *pool.Error {
	_, _, err := h.post(ctx, org, "deliver", map[string]any{
		"org":          org,
		"agent":        agent,
		"text":         text,
		"from":         from,
		"watch":        map[string]string{"message": w.Message, "conversation": w.Conversation},
		"attachments":  files,
	}, nil)
	return asHostPoolErr(err)
}

func (h *HTTPHost) Ask(ctx context.Context, org, agent, question, from string) (string, *pool.Error) {
	var out struct {
		Answer string `json:"answer"`
	}
	_, _, err := h.post(ctx, org, "ask", map[string]any{
		"org": org, "agent": agent, "question": question, "from": from,
	}, &out)
	if err != nil {
		return "", asHostPoolErr(err)
	}
	return out.Answer, nil
}

func (h *HTTPHost) Address(ctx context.Context, org, address string) (string, *pool.Error) {
	var out struct {
		ID string `json:"id"`
	}
	_, _, err := h.post(ctx, org, "address", map[string]any{
		"org": org, "address": address,
	}, &out)
	if err != nil {
		return "", asHostPoolErr(err)
	}
	return out.ID, nil
}

func (h *HTTPHost) AgentName(ctx context.Context, org, agent string) string {
	var out struct {
		Name string `json:"name"`
	}
	if _, _, err := h.post(ctx, org, "agent-name", map[string]any{"org": org, "agent": agent}, &out); err != nil {
		return agent
	}
	if out.Name == "" {
		return agent
	}
	return out.Name
}

func (h *HTTPHost) MachinePhoto(ctx context.Context, org, machine string) string {
	var out struct {
		MachinePhoto string `json:"machine_photo"`
		URL          string `json:"url"`
	}
	if _, _, err := h.post(ctx, org, "agent-name", map[string]any{"org": org, "machine": machine}, &out); err != nil {
		return ""
	}
	if out.MachinePhoto != "" {
		return out.MachinePhoto
	}
	return out.URL
}

func (h *HTTPHost) Front(ctx context.Context, org string, from extensions.Sender) (string, bool) {
	var out struct {
		Agent string `json:"agent"`
		OK    bool   `json:"ok"`
	}
	if _, _, err := h.post(ctx, org, "routing/front", map[string]any{
		"org": org, "machine": from.Machine, "channel": from.Channel, "invited": from.Invited,
	}, &out); err != nil {
		return "", false
	}
	return out.Agent, out.OK && out.Agent != ""
}

func (h *HTTPHost) AsApp(ctx context.Context, org, agent string) bool {
	var out struct {
		AsApp bool `json:"as_app"`
	}
	if _, _, err := h.post(ctx, org, "routing/as-app", map[string]any{"org": org, "agent": agent}, &out); err != nil {
		return false
	}
	return out.AsApp
}

func (h *HTTPHost) Reached(ctx context.Context, org, agent, channel string) {
	_, _, _ = h.post(ctx, org, "routing/reached", map[string]any{"org": org, "agent": agent, "channel": channel}, nil)
}

func (h *HTTPHost) Listeners(ctx context.Context, org string, from extensions.Sender) []extensions.Listener {
	var out struct {
		Listeners []extensions.Listener `json:"listeners"`
	}
	if _, _, err := h.post(ctx, org, "routing/listeners", map[string]any{
		"org": org, "machine": from.Machine, "channel": from.Channel, "invited": from.Invited,
	}, &out); err != nil {
		return nil
	}
	return out.Listeners
}

func (h *HTTPHost) MayReach(ctx context.Context, org, machine string, r extensions.Reach) error {
	var out struct {
		Allowed bool   `json:"allowed"`
		Error   string `json:"error,omitempty"`
	}
	_, _, err := h.post(ctx, org, "routing/may-reach", map[string]any{
		"org":          org,
		"machine":      machine,
		"kind":         r.Kind,
		"channel":      r.Channel,
		"user":         r.User,
		"user_machine": r.UserMachine,
		"read":         r.Read,
		"overheard":    r.Overheard,
		"member":       r.Member,
	}, &out)
	if err != nil {
		return err
	}
	if !out.Allowed && out.Error != "" {
		return errors.New(out.Error)
	}
	return nil
}

func (h *HTTPHost) Style(ctx context.Context, org string) string {
	var out struct {
		Style string `json:"style"`
	}
	if _, _, err := h.post(ctx, org, "routing/style", map[string]any{"org": org}, &out); err != nil {
		return ""
	}
	return out.Style
}

func (h *HTTPHost) HasOrg(ctx context.Context, org string) bool {
	var out struct {
		Exists bool `json:"exists"`
	}
	if _, _, err := h.post(ctx, org, "routing/has-org", map[string]any{"org": org}, &out); err != nil {
		return false
	}
	return out.Exists
}

func (h *HTTPHost) Approved(w http.ResponseWriter, r *http.Request, c extensions.Caller, action, what string) bool {
	ch, err := h.CheckApproval(r.Context(), c, action, what)
	if err != nil {
		if pe := asHostPoolErr(err); pe != nil {
			extensions.Fail(w, pe)
		} else {
			extensions.WriteError(w, http.StatusForbidden, "forbidden", err.Error())
		}
		return false
	}
	if ch != nil {
		extensions.WriteJSON(w, http.StatusAccepted, map[string]any{"approval": ch})
		return false
	}
	return true
}

func (h *HTTPHost) CheckApproval(ctx context.Context, c extensions.Caller, action, what string) (*ApprovalChallenge, error) {
	var out struct {
		Approved bool               `json:"approved"`
		Approval *ApprovalChallenge `json:"approval,omitempty"`
	}
	payload := map[string]any{
		"org": c.Org, "machine": c.Machine, "action": action, "what": what,
	}
	if hdr := extensions.ApprovalHeader(ctx); hdr != "" {
		payload["approval_header"] = hdr
	}
	status, data, err := h.post(ctx, c.Org, "approvals/check", payload, &out)
	if err != nil {
		// Core's approvals.approved returns 403/202 with either top-level {"approval": ...}
		// or {"error": {"code": "approval_required", "approval": {"url":..., "code":...}}}.
		var pending struct {
			Approval *ApprovalChallenge `json:"approval"`
			Error    *struct {
				Code     string             `json:"code"`
				Approval *ApprovalChallenge `json:"approval"`
			} `json:"error"`
		}
		if (status == http.StatusAccepted || status == http.StatusForbidden) && json.Unmarshal(data, &pending) == nil {
			if pending.Approval != nil && pending.Approval.URL != "" {
				return pending.Approval, nil
			}
			if pending.Error != nil && pending.Error.Approval != nil && pending.Error.Approval.URL != "" {
				return pending.Error.Approval, nil
			}
		}
		return nil, err
	}
	if out.Approved {
		return nil, nil
	}
	if out.Approval != nil {
		return out.Approval, nil
	}
	return nil, pool.Errorf("forbidden", "owner approval required for %s", action)
}

func (h *HTTPHost) Connection(ctx context.Context, _ *http.Request, org, by, name, workspace string, connected bool) {
	_, _, _ = h.post(ctx, org, "entries/connection", map[string]any{
		"org": org, "by": by, "name": name, "workspace": workspace, "connected": connected,
	}, nil)
}

func (h *HTTPHost) PublicURL() string {
	if h.PublicBaseURL != "" {
		return strings.TrimRight(h.PublicBaseURL, "/")
	}
	return strings.TrimRight(h.DefaultHostURL, "/")
}

func (h *HTTPHost) HandOff(_ http.ResponseWriter, _ *http.Request) bool { return false }

func (h *HTTPHost) Log() *slog.Logger {
	if h.Logger != nil {
		return h.Logger
	}
	return slog.Default()
}

// String helper for debugging.
func (hc HostCallContext) String() string {
	return fmt.Sprintf("host(%s)", hc.URL)
}
