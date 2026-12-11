package slack

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// ServiceConfig configures Ext.ServiceHandler for running Slack as a standalone HTTP service
// speaking the Context Drop extension protocol (cli/internal/extensions/protocol.go).
type ServiceConfig struct {
	// Secret verifies incoming HMAC-SHA256 signed requests from core (X-ContextDrop-Timestamp,
	// X-ContextDrop-Signature). Required; when empty, all signed endpoints fail closed with 401.
	Secret string
	// Now returns the current time for signature skew checks (defaults to time.Now).
	Now func() time.Time
}

// ServiceHandler returns an http.Handler implementing the complete remote extension HTTP protocol
// for Slack: /healthz, /manifest, /send, /call/{method}, /command[/{path...}], /summary,
// /disconnect, /connect, /connect/finish, /setup, /icon, /agent-icon, /webhook/{path...},
// persistent-agent Source/Attacher/Watcher endpoints, and per-org handover admin endpoints.
func (e *Ext) ServiceHandler(cfg ServiceConfig) http.Handler {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	// Internal webhook mux matching the exact Slack public/private webhook routes.
	webhookMux := http.NewServeMux()
	webhookMux.HandleFunc("POST /events", e.handleEvents)
	webhookMux.HandleFunc("POST /events/{org}", e.handleOrgEvents)
	webhookMux.HandleFunc("POST /bots/events/{app}", e.handleBotEvents)
	webhookMux.HandleFunc("GET /bots/approve", e.handleBotApprove)
	webhookMux.HandleFunc("GET /icons/{name}", handleIcon)
	webhookMux.HandleFunc("GET /oauth", e.handleOAuth)
	webhookMux.HandleFunc("GET /link", e.handleLink)
	// Also accept full /v1/slack/... paths when forwarded directly.
	webhookMux.HandleFunc("POST /v1/slack/events", e.handleEvents)
	webhookMux.HandleFunc("POST /v1/slack/events/{org}", e.handleOrgEvents)
	webhookMux.HandleFunc("POST /v1/slack/bots/events/{app}", e.handleBotEvents)
	webhookMux.HandleFunc("GET /v1/slack/bots/approve", e.handleBotApprove)
	webhookMux.HandleFunc("GET /v1/slack/icons/{name}", handleIcon)
	webhookMux.HandleFunc("GET /v1/slack/oauth", e.handleOAuth)
	webhookMux.HandleFunc("GET /v1/slack/link", e.handleLink)

	signed := func(next func(http.ResponseWriter, *http.Request, []byte)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
			if err != nil {
				extensions.WriteError(w, http.StatusBadRequest, "bad_request", "could not read request body")
				return
			}
			ts := r.Header.Get(extensions.HeaderTimestamp)
			sig := r.Header.Get(extensions.HeaderSignature)
			if !extensions.VerifyRequest(cfg.Secret, r.Method, r.URL.Path, body, ts, sig, nowFn()) {
				extensions.WriteError(w, http.StatusUnauthorized, "unauthorized", "invalid extension request signature")
				return
			}
			// Propagate core's Host API URL, signed cde_ token, and any approval header into context
			// for downstream SlackHost calls and async webhook goroutines.
			ctx := r.Context()
			if hostURL := r.Header.Get(extensions.HeaderHostURL); hostURL != "" {
				ctx = WithHostContext(ctx, HostCallContext{
					URL:   hostURL,
					Token: r.Header.Get(extensions.HeaderHostToken),
				})
			}
			if hdr := r.Header.Get(pool.ApprovalHeader); hdr != "" {
				ctx = extensions.WithApprovalHeader(ctx, hdr)
			}
			r = r.WithContext(ctx)
			r.Body = io.NopCloser(bytes.NewReader(body))
			next(w, r, body)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		extensions.WriteJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"name":    Name,
			"version": e.Manifest().Version,
		})
	})
	mux.HandleFunc("GET /manifest", signed(func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		extensions.WriteJSON(w, http.StatusOK, e.Manifest())
	}))

	mux.HandleFunc("POST /send", signed(func(w http.ResponseWriter, r *http.Request, body []byte) {
		var req extensions.RemoteSendRequest
		if err := json.Unmarshal(body, &req); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		c := req.Caller.ToCaller()
		if c.Org == "" {
			c.Org = req.Org
		}
		res, perr := e.Send(r.Context(), c, req.Target, req.Text, req.From, req.ReplyTo)
		if perr != nil {
			extensions.Fail(w, perr)
			return
		}
		extensions.WriteJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("POST /call/{method}", signed(func(w http.ResponseWriter, r *http.Request, body []byte) {
		method := r.PathValue("method")
		var req extensions.RemoteCallRequest
		if err := json.Unmarshal(body, &req); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		c := req.Caller.ToCaller()
		if c.Org == "" {
			c.Org = req.Org
		}
		input := req.Input
		if len(bytes.TrimSpace(input)) == 0 {
			input = json.RawMessage("{}")
		}
		innerReq := r.Clone(r.Context())
		innerReq.Body = io.NopCloser(bytes.NewReader(input))
		innerReq.ContentLength = int64(len(input))
		if !e.HandleMethod(w, innerReq, c, method) {
			extensions.WriteError(w, http.StatusNotFound, "unknown_method", fmt.Sprintf("slack has no method %q", method))
		}
	}))

	handleCmd := signed(func(w http.ResponseWriter, r *http.Request, body []byte) {
		var wire struct {
			Org          string                  `json:"org"`
			Caller       extensions.RemoteCaller `json:"caller"`
			Command      []string                `json:"command"`
			Args         []string                `json:"args,omitempty"`
			Flags        map[string]any          `json:"flags,omitempty"`
			FormValues   map[string]string       `json:"form_values,omitempty"`
			Continuation string                  `json:"continuation,omitempty"`
			Poll         bool                    `json:"poll,omitempty"`
		}
		if err := json.Unmarshal(body, &wire); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		c := wire.Caller.ToCaller()
		if c.Org == "" {
			c.Org = wire.Org
		}
		resp, err := e.HandleCommand(r.Context(), extensions.CommandRequest{
			Org:          wire.Org,
			Caller:       c,
			Command:      wire.Command,
			Args:         wire.Args,
			Flags:        wire.Flags,
			FormValues:   wire.FormValues,
			Continuation: wire.Continuation,
			Poll:         wire.Poll,
		})
		if err != nil {
			extensions.Fail(w, asPoolError(err))
			return
		}
		extensions.WriteJSON(w, http.StatusOK, resp)
	})
	mux.HandleFunc("POST /command", handleCmd)
	mux.HandleFunc("POST /command/{path...}", handleCmd)

	mux.HandleFunc("POST /summary", signed(func(w http.ResponseWriter, r *http.Request, body []byte) {
		var req extensions.RemoteOrgRequest
		if err := json.Unmarshal(body, &req); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		extensions.WriteJSON(w, http.StatusOK, e.Summary(r.Context(), req.Org))
	}))

	mux.HandleFunc("POST /disconnect", signed(func(w http.ResponseWriter, r *http.Request, body []byte) {
		var req extensions.RemoteOrgRequest
		if err := json.Unmarshal(body, &req); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		was, err := e.Disconnect(r.Context(), req.Org)
		if err != nil {
			extensions.Fail(w, asPoolError(err))
			return
		}
		extensions.WriteJSON(w, http.StatusOK, extensions.RemoteDisconnectResponse{WasConnected: was})
	}))

	mux.HandleFunc("POST /connect", signed(func(w http.ResponseWriter, _ *http.Request, body []byte) {
		var req extensions.RemoteConnectRequest
		if err := json.Unmarshal(body, &req); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		link, ok := e.ConnectURL(req.Org, req.State)
		extensions.WriteJSON(w, http.StatusOK, extensions.RemoteConnectResponse{URL: link, OK: ok})
	}))

	mux.HandleFunc("POST /connect/finish", signed(func(w http.ResponseWriter, r *http.Request, body []byte) {
		var req extensions.RemoteFinishConnectRequest
		if err := json.Unmarshal(body, &req); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		if err := e.FinishConnect(r, req.Org, req.By, req.Code); err != nil {
			if errors.Is(err, extensions.ErrTaken) {
				extensions.WriteError(w, http.StatusConflict, "taken", err.Error())
				return
			}
			extensions.Fail(w, asPoolError(err))
			return
		}
		extensions.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))

	mux.HandleFunc("POST /setup", signed(func(w http.ResponseWriter, r *http.Request, body []byte) {
		var req extensions.RemoteSetupFormRequest
		if err := json.Unmarshal(body, &req); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		if err := e.SetupForm(r.Context(), req.Org, req.By, req.Values); err != nil {
			extensions.Fail(w, asPoolError(err))
			return
		}
		extensions.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))

	mux.HandleFunc("POST /icon", signed(func(w http.ResponseWriter, r *http.Request, body []byte) {
		var req extensions.RemoteIconRequest
		if err := json.Unmarshal(body, &req); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		img, err := base64.StdEncoding.DecodeString(req.ImageBase64)
		if err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid image_base64")
			return
		}
		if err := e.SetIcon(r.Context(), req.Org, req.App, img); err != nil {
			extensions.Fail(w, asPoolError(err))
			return
		}
		extensions.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))

	mux.HandleFunc("POST /agent-icon", signed(func(w http.ResponseWriter, r *http.Request, body []byte) {
		var req extensions.RemoteIconRequest
		if err := json.Unmarshal(body, &req); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		img, err := base64.StdEncoding.DecodeString(req.ImageBase64)
		if err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid image_base64")
			return
		}
		if err := e.SetAgentIcon(r.Context(), req.Org, req.Agent, req.App, img); err != nil {
			extensions.Fail(w, asPoolError(err))
			return
		}
		extensions.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))

	mux.HandleFunc("POST /webhook/{path...}", signed(func(w http.ResponseWriter, r *http.Request, body []byte) {
		var req extensions.RemoteWebhookRequest
		if err := json.Unmarshal(body, &req); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		rawBody, err := base64.StdEncoding.DecodeString(req.BodyBase64)
		if err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid body_base64")
			return
		}
		method := req.Method
		if method == "" {
			method = http.MethodPost
		}
		targetPath := "/" + strings.TrimPrefix(req.Path, "/")
		if req.Query != "" {
			targetPath += "?" + req.Query
		}
		innerReq, err := http.NewRequestWithContext(r.Context(), method, targetPath, bytes.NewReader(rawBody))
		if err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		for k, vs := range req.Headers {
			for _, v := range vs {
				innerReq.Header.Add(k, v)
			}
		}
		rec := httptest.NewRecorder()
		webhookMux.ServeHTTP(rec, innerReq)
		hdrs := map[string][]string{}
		for k, vs := range rec.Header() {
			hdrs[k] = append([]string(nil), vs...)
		}
		extensions.WriteJSON(w, http.StatusOK, extensions.RemoteWebhookResponse{
			Status:     rec.Code,
			Headers:    hdrs,
			BodyBase64: base64.StdEncoding.EncodeToString(rec.Body.Bytes()),
		})
	}))

	// ── Source / Attacher / Watcher endpoints for persistent agents ─────────
	mux.HandleFunc("POST /source/apps", signed(func(w http.ResponseWriter, r *http.Request, body []byte) {
		var req struct {
			Org   string `json:"org"`
			Agent string `json:"agent"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		extensions.WriteJSON(w, http.StatusOK, e.Apps(r.Context(), req.Org, req.Agent))
	}))
	mux.HandleFunc("POST /source/add-app", signed(func(w http.ResponseWriter, r *http.Request, body []byte) {
		var req struct {
			Org   string `json:"org"`
			By    string `json:"by"`
			Agent string `json:"agent"`
			Name  string `json:"name"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		app, err := e.AddApp(r.Context(), req.Org, req.By, req.Agent, req.Name)
		if err != nil {
			extensions.Fail(w, asPoolError(err))
			return
		}
		extensions.WriteJSON(w, http.StatusOK, app)
	}))
	mux.HandleFunc("POST /source/remove-app", signed(func(w http.ResponseWriter, r *http.Request, body []byte) {
		var req struct {
			Org   string `json:"org"`
			Agent string `json:"agent"`
			Name  string `json:"name"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		if err := e.RemoveApp(r.Context(), req.Org, req.Agent, req.Name); err != nil {
			extensions.Fail(w, asPoolError(err))
			return
		}
		extensions.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /source/remove-apps", signed(func(w http.ResponseWriter, r *http.Request, body []byte) {
		var req struct {
			Org   string `json:"org"`
			Agent string `json:"agent"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		if err := e.RemoveApps(r.Context(), req.Org, req.Agent); err != nil {
			extensions.Fail(w, asPoolError(err))
			return
		}
		extensions.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /source/places", signed(func(w http.ResponseWriter, r *http.Request, body []byte) {
		var req struct {
			Org   string   `json:"org"`
			Names []string `json:"names"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		ids, err := e.Places(r.Context(), req.Org, req.Names)
		if err != nil {
			extensions.Fail(w, asPoolError(err))
			return
		}
		extensions.WriteJSON(w, http.StatusOK, map[string][]string{"ids": ids})
	}))
	mux.HandleFunc("POST /attachment", signed(func(w http.ResponseWriter, r *http.Request, body []byte) {
		var req struct {
			Org        string          `json:"org"`
			Agent      string          `json:"agent"`
			Attachment pool.Attachment `json:"attachment"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		file, err := e.Attachment(r.Context(), req.Org, req.Agent, req.Attachment)
		if err != nil {
			extensions.WriteError(w, http.StatusForbidden, "forbidden", err.Error())
			return
		}
		extensions.WriteJSON(w, http.StatusOK, map[string]string{
			"type":        file.Type,
			"data_base64": base64.StdEncoding.EncodeToString(file.Data),
		})
	}))
	mux.HandleFunc("POST /receipts", signed(func(w http.ResponseWriter, r *http.Request, body []byte) {
		var req struct {
			Org      string               `json:"org"`
			Receipts []extensions.Receipt `json:"receipts"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		e.Receipts(r.Context(), req.Org, req.Receipts)
		extensions.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))

	// ── Handover admin endpoints for zero-interruption per-org cutover ──────
	mux.HandleFunc("POST /admin/handover/import", signed(func(w http.ResponseWriter, r *http.Request, body []byte) {
		var req struct {
			Snapshot OrgSnapshot   `json:"snapshot"`
			Options  ImportOptions `json:"options"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		res, err := e.ImportOrg(r.Context(), req.Snapshot, req.Options)
		if err != nil {
			if errors.Is(err, ErrSharedApp) {
				extensions.WriteError(w, http.StatusConflict, "shared_app", err.Error())
				return
			}
			extensions.Fail(w, asPoolError(err))
			return
		}
		extensions.WriteJSON(w, http.StatusOK, res)
	}))
	mux.HandleFunc("POST /admin/handover/export", signed(func(w http.ResponseWriter, r *http.Request, body []byte) {
		var req struct {
			Org            string `json:"org"`
			ResealToLegacy bool   `json:"reseal_to_legacy,omitempty"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		var targetSealer Sealer
		if req.ResealToLegacy {
			if kr, ok := e.sealer.(*KeyRing); ok {
				targetSealer = kr.LegacySealer()
			}
			if targetSealer == nil {
				extensions.WriteError(w, http.StatusPreconditionFailed, "missing_legacy_key", "cannot re-seal snapshot to legacy key: CONTEXT_DROP_LEGACY_TOKEN_KEY is not configured")
				return
			}
		}
		snap, err := e.ExportOrg(r.Context(), req.Org, targetSealer)
		if err != nil {
			extensions.Fail(w, asPoolError(err))
			return
		}
		extensions.WriteJSON(w, http.StatusOK, snap)
	}))
	mux.HandleFunc("POST /admin/handover/verify", signed(func(w http.ResponseWriter, r *http.Request, body []byte) {
		var req struct {
			Org string `json:"org"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		res, err := e.VerifyOrg(r.Context(), req.Org)
		if err != nil {
			extensions.Fail(w, asPoolError(err))
			return
		}
		extensions.WriteJSON(w, http.StatusOK, res)
	}))

	// Legacy per-org HTTP routes can also be forwarded via /v1/{org}/slack/* when needed,
	// while standard direct webhook calls (if exposed directly) can hit /v1/slack/*.
	mux.HandleFunc("GET /v1/slack/icons/{name}", handleIcon)

	return mux
}

// RemoteServiceClient calls Slack's extended remote endpoints (/source/*, /attachment, /receipts,
// /admin/handover/*) alongside extensions.RemoteBinding when Slack runs as a standalone service.
type RemoteServiceClient struct {
	URL           string
	Secret        string
	HostURL       func() string
	MintHostToken func(org string) (string, error)
	Client        *http.Client
}

func (c *RemoteServiceClient) do(ctx context.Context, org, path string, payload, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	base := strings.TrimRight(c.URL, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if org != "" {
		req.Header.Set(extensions.HeaderOrg, org)
	}
	if c.HostURL != nil {
		if hu := strings.TrimRight(c.HostURL(), "/"); hu != "" {
			req.Header.Set(extensions.HeaderHostURL, hu)
		}
	}
	if org != "" && c.MintHostToken != nil {
		if tok, err := c.MintHostToken(org); err == nil && tok != "" {
			req.Header.Set(extensions.HeaderHostToken, tok)
		}
	}
	if strings.TrimSpace(c.Secret) == "" {
		return errors.New("remote slack service signing secret is empty")
	}
	ts := time.Now().Unix()
	req.Header.Set(extensions.HeaderTimestamp, fmt.Sprintf("%d", ts))
	req.Header.Set(extensions.HeaderSignature, extensions.SignRequest(c.Secret, http.MethodPost, path, body, ts))
	cl := c.Client
	if cl == nil {
		cl = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := cl.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		perr := parseHostPoolError(resp.StatusCode, data)
		if perr.Code == "shared_app" {
			return fmt.Errorf("%s: %w", perr.Message, ErrSharedApp)
		}
		return perr
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

func (c *RemoteServiceClient) ImportOrg(ctx context.Context, snap OrgSnapshot, opts ImportOptions) (ImportResult, error) {
	var out ImportResult
	err := c.do(ctx, snap.Org, "/admin/handover/import", map[string]any{"snapshot": snap, "options": opts}, &out)
	return out, err
}

func (c *RemoteServiceClient) ExportOrg(ctx context.Context, org string) (OrgSnapshot, error) {
	var out OrgSnapshot
	err := c.do(ctx, org, "/admin/handover/export", map[string]any{"org": org}, &out)
	return out, err
}

// ExportOrgForRollback requests an export with secrets re-sealed under the extension's configured
// legacy key (CONTEXT_DROP_LEGACY_TOKEN_KEY) so core can re-import post-flip mutations without
// holding the extension's primary key.
func (c *RemoteServiceClient) ExportOrgForRollback(ctx context.Context, org string) (OrgSnapshot, error) {
	var out OrgSnapshot
	err := c.do(ctx, org, "/admin/handover/export", map[string]any{"org": org, "reseal_to_legacy": true}, &out)
	return out, err
}

func (c *RemoteServiceClient) VerifyOrg(ctx context.Context, org string) (VerifyResult, error) {
	var out VerifyResult
	err := c.do(ctx, org, "/admin/handover/verify", map[string]string{"org": org}, &out)
	return out, err
}

func (c *RemoteServiceClient) Apps(ctx context.Context, org, agent string) extensions.AgentSource {
	var out extensions.AgentSource
	_ = c.do(ctx, org, "/source/apps", map[string]string{"org": org, "agent": agent}, &out)
	return out
}

func (c *RemoteServiceClient) AddApp(ctx context.Context, org, by, agent, name string) (extensions.App, error) {
	var out extensions.App
	err := c.do(ctx, org, "/source/add-app", map[string]string{"org": org, "by": by, "agent": agent, "name": name}, &out)
	return out, err
}

func (c *RemoteServiceClient) RemoveApp(ctx context.Context, org, agent, name string) error {
	return c.do(ctx, org, "/source/remove-app", map[string]string{"org": org, "agent": agent, "name": name}, nil)
}

func (c *RemoteServiceClient) RemoveApps(ctx context.Context, org, agent string) error {
	return c.do(ctx, org, "/source/remove-apps", map[string]string{"org": org, "agent": agent}, nil)
}

func (c *RemoteServiceClient) Places(ctx context.Context, org string, names []string) ([]string, error) {
	var out struct {
		IDs []string `json:"ids"`
	}
	err := c.do(ctx, org, "/source/places", map[string]any{"org": org, "names": names}, &out)
	return out.IDs, err
}

func (c *RemoteServiceClient) Attachment(ctx context.Context, org, agent string, a pool.Attachment) (extensions.File, error) {
	var out struct {
		Type       string `json:"type"`
		DataBase64 string `json:"data_base64"`
	}
	if err := c.do(ctx, org, "/attachment", map[string]any{"org": org, "agent": agent, "attachment": a}, &out); err != nil {
		return extensions.File{}, err
	}
	data, err := base64.StdEncoding.DecodeString(out.DataBase64)
	if err != nil {
		return extensions.File{}, err
	}
	return extensions.File{Data: data, Type: out.Type}, nil
}

func (c *RemoteServiceClient) Receipts(ctx context.Context, org string, rs []extensions.Receipt) {
	_ = c.do(ctx, org, "/receipts", map[string]any{"org": org, "receipts": rs}, nil)
}
