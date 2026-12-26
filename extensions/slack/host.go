package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// ApprovalChallenge is returned when an owner must approve a privileged action (such as setup or
// disconnect) in the browser before the action proceeds.
type ApprovalChallenge struct {
	URL  string `json:"url"`
	Code string `json:"code"`
}

// SlackHost is the narrow host interface Slack uses in-process against extensionapi.Host.
type SlackHost interface {
	Deliver(ctx context.Context, org, agent, text, from string) *pool.Error
	DeliverWatched(ctx context.Context, org, agent, text, from string, w extensionapi.Watch, files ...pool.Attachment) *pool.Error
	Ask(ctx context.Context, org, agent, question, from string) (string, *pool.Error)
	Address(ctx context.Context, org, address string) (string, *pool.Error)
	AgentName(ctx context.Context, org, agent string) string
	MachinePhoto(ctx context.Context, org, machine string) string
	Front(ctx context.Context, org string, from extensionapi.Sender) (agent string, ok bool)
	AsApp(ctx context.Context, org, agent string) bool
	Reached(ctx context.Context, org, agent, channel string)
	Listeners(ctx context.Context, org string, from extensionapi.Sender) []extensionapi.Listener
	MayReach(ctx context.Context, org, machine string, r extensionapi.Reach) error
	Style(ctx context.Context, org string) string
	HasOrg(ctx context.Context, org string) bool
	Approved(w http.ResponseWriter, r *http.Request, c extensionapi.Caller, action, what string) bool
	CheckApproval(ctx context.Context, c extensionapi.Caller, action, what string) (*ApprovalChallenge, error)
	Connection(ctx context.Context, r *http.Request, org, by, name, workspace string, connected bool)
	PublicURL() string
	HandOff(w http.ResponseWriter, r *http.Request) bool
	Log() *slog.Logger
}

// inProcessHost adapts the core extensionapi.Host to the narrowed SlackHost interface.
type inProcessHost struct {
	h extensionapi.Host
}

var _ SlackHost = (*inProcessHost)(nil)

func newInProcessHost(h extensionapi.Host) *inProcessHost { return &inProcessHost{h: h} }

func (h *inProcessHost) Deliver(ctx context.Context, org, agent, text, from string) *pool.Error {
	return h.h.Deliver(ctx, org, agent, text, from)
}

func (h *inProcessHost) DeliverWatched(ctx context.Context, org, agent, text, from string, w extensionapi.Watch, files ...pool.Attachment) *pool.Error {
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

func (h *inProcessHost) Front(_ context.Context, org string, from extensionapi.Sender) (string, bool) {
	return h.h.Front(org, from)
}

func (h *inProcessHost) AsApp(_ context.Context, org, agent string) bool {
	return h.h.AsApp(org, agent)
}

func (h *inProcessHost) Reached(_ context.Context, org, agent, channel string) {
	h.h.Reached(org, agent, channel)
}

func (h *inProcessHost) Listeners(_ context.Context, org string, from extensionapi.Sender) []extensionapi.Listener {
	return h.h.Listeners(org, from)
}

func (h *inProcessHost) MayReach(_ context.Context, org, machine string, r extensionapi.Reach) error {
	return h.h.MayReach(org, machine, r)
}

func (h *inProcessHost) Style(_ context.Context, org string) string {
	return h.h.Style(org)
}

func (h *inProcessHost) HasOrg(_ context.Context, org string) bool {
	return h.h.HasOrg(org)
}

func (h *inProcessHost) Approved(w http.ResponseWriter, r *http.Request, c extensionapi.Caller, action, what string) bool {
	return h.h.Approved(w, r, c, action, what)
}

// CheckApproval invokes extensionapi.Host.Approved via a synthetic recorder so declarative commands
// can surface owner-approval challenges as open_and_wait steps without an HTTP ResponseWriter.
func (h *inProcessHost) CheckApproval(ctx context.Context, c extensionapi.Caller, action, what string) (*ApprovalChallenge, error) {
	rec := &approvalRecorder{header: http.Header{}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/"+url.PathEscape(c.Org)+"/slack/"+action, nil)
	if err != nil {
		return nil, err
	}
	if hdr := extensionapi.ApprovalHeader(ctx); hdr != "" {
		req.Header.Set(pool.ApprovalHeader, hdr)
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
