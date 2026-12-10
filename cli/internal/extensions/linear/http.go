package linear

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// HTTPConfig configures the standalone HTTP server exposing Linear over the Context Drop
// remote extension protocol (cli/internal/extensions/protocol.go).
type HTTPConfig struct {
	// Secret verifies core -> extension HMAC-SHA256 signatures (X-ContextDrop-Signature).
	// When empty, signature verification is skipped (only for local development/tests).
	Secret string
	// Now overrides the clock for signature skew checks (defaults to time.Now).
	Now func() time.Time
}

// NewHTTPHandler returns an http.Handler serving Linear as a standalone extension service:
//   - GET  /healthz
//   - GET  /manifest
//   - POST /send
//   - POST /call/{method}
//   - POST /command and POST /command/{path...}
//   - POST /summary
//   - POST /disconnect
//   - POST /connect
//   - POST /connect/finish
//   - POST /webhook/events and POST /webhook/oauth (core-forwarded webhooks)
//   - POST /v1/linear/events and GET /v1/linear/oauth (direct provider endpoints)
func (e *Ext) NewHTTPHandler(cfg HTTPConfig) http.Handler {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		extensions.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	// Manifest is readable with or without signature (FetchManifest signs when a secret is set).
	mux.HandleFunc("GET /manifest", func(w http.ResponseWriter, r *http.Request) {
		if cfg.Secret != "" && r.Header.Get(extensions.HeaderSignature) != "" {
			if !extensions.VerifyRequest(cfg.Secret, r.Method, r.URL.Path, nil,
				r.Header.Get(extensions.HeaderTimestamp), r.Header.Get(extensions.HeaderSignature), nowFn()) {
				extensions.WriteError(w, http.StatusUnauthorized, "unauthorized", "invalid extension request signature")
				return
			}
		}
		extensions.WriteJSON(w, http.StatusOK, e.Manifest())
	})

	signed := func(fn func(http.ResponseWriter, *http.Request, []byte)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
			if err != nil {
				extensions.WriteError(w, http.StatusBadRequest, "bad_request", "could not read request body")
				return
			}
			if cfg.Secret != "" {
				if !extensions.VerifyRequest(cfg.Secret, r.Method, r.URL.Path, body,
					r.Header.Get(extensions.HeaderTimestamp), r.Header.Get(extensions.HeaderSignature), nowFn()) {
					extensions.WriteError(w, http.StatusUnauthorized, "unauthorized", "invalid extension request signature")
					return
				}
			}
			meta := hostMeta{
				HostURL:        r.Header.Get(extensions.HeaderHostURL),
				HostToken:      r.Header.Get(extensions.HeaderHostToken),
				ApprovalHeader: r.Header.Get(pool.ApprovalHeader),
			}
			if hc, ok := e.HostAPI.(*HTTPHostClient); ok {
				hc.Remember(r.Header.Get(extensions.HeaderOrg), meta.HostURL, meta.HostToken)
			}
			r = r.WithContext(withHostMeta(r.Context(), meta))
			fn(w, r, body)
		}
	}

	mux.HandleFunc("POST /send", signed(e.handleRemoteSend))
	mux.HandleFunc("POST /call/{method}", signed(e.handleRemoteCall))
	mux.HandleFunc("POST /command", signed(e.handleRemoteCommand))
	mux.HandleFunc("POST /command/{path...}", signed(e.handleRemoteCommand))
	mux.HandleFunc("POST /summary", signed(e.handleRemoteSummary))
	mux.HandleFunc("POST /disconnect", signed(e.handleRemoteDisconnect))
	mux.HandleFunc("POST /connect", signed(e.handleRemoteConnect))
	mux.HandleFunc("POST /connect/finish", signed(e.handleRemoteFinishConnect))
	mux.HandleFunc("POST /webhook/{path...}", signed(e.handleRemoteWebhook))

	// Direct provider endpoints keep the exact same /v1/linear/events and /v1/linear/oauth URLs
	// if an operator fronts the standalone service directly.
	mux.HandleFunc("POST /v1/linear/events", e.handleEvents)
	mux.HandleFunc("GET /v1/linear/oauth", e.handleOAuth)

	return mux
}

func (e *Ext) handleRemoteSend(w http.ResponseWriter, r *http.Request, body []byte) {
	var in extensions.RemoteSendRequest
	if err := json.Unmarshal(body, &in); err != nil {
		extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
		return
	}
	c := in.Caller.ToCaller()
	if c.Org == "" {
		c.Org = in.Org
	}
	res, perr := e.Send(r.Context(), c, in.Target, in.Text, in.From, in.ReplyTo)
	if perr != nil {
		extensions.Fail(w, perr)
		return
	}
	extensions.WriteJSON(w, http.StatusOK, res)
}

func (e *Ext) handleRemoteCall(w http.ResponseWriter, r *http.Request, body []byte) {
	method := r.PathValue("method")
	var in extensions.RemoteCallRequest
	if err := json.Unmarshal(body, &in); err != nil {
		extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
		return
	}
	c := in.Caller.ToCaller()
	if c.Org == "" {
		c.Org = in.Org
	}
	input := in.Input
	if len(bytes.TrimSpace(input)) == 0 {
		input = json.RawMessage("{}")
	}
	subReq := r.Clone(r.Context())
	subReq.Body = io.NopCloser(bytes.NewReader(input))
	subReq.ContentLength = int64(len(input))
	if !e.HandleMethod(w, subReq, c, method) {
		extensions.WriteError(w, http.StatusNotFound, "unknown_method", "linear has no method "+method)
	}
}

func (e *Ext) handleRemoteCommand(w http.ResponseWriter, r *http.Request, body []byte) {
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
	if len(wire.Command) == 0 {
		if path := strings.Trim(r.PathValue("path"), "/"); path != "" {
			wire.Command = strings.Split(path, "/")
		}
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
		var perr *pool.Error
		if errors.As(err, &perr) {
			extensions.WriteJSON(w, approvalHTTPStatus(perr), map[string]*pool.Error{"error": perr})
			return
		}
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	extensions.WriteJSON(w, http.StatusOK, resp)
}

func (e *Ext) handleRemoteSummary(w http.ResponseWriter, r *http.Request, body []byte) {
	var in extensions.RemoteOrgRequest
	if err := json.Unmarshal(body, &in); err != nil {
		extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
		return
	}
	sum := e.Summary(r.Context(), in.Org)
	sum.Name = Name
	extensions.WriteJSON(w, http.StatusOK, sum)
}

func (e *Ext) handleRemoteDisconnect(w http.ResponseWriter, r *http.Request, body []byte) {
	var in extensions.RemoteOrgRequest
	if err := json.Unmarshal(body, &in); err != nil {
		extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
		return
	}
	was, err := e.Disconnect(r.Context(), in.Org)
	if err != nil {
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	extensions.WriteJSON(w, http.StatusOK, extensions.RemoteDisconnectResponse{WasConnected: was})
}

func (e *Ext) handleRemoteConnect(w http.ResponseWriter, r *http.Request, body []byte) {
	var in extensions.RemoteConnectRequest
	if err := json.Unmarshal(body, &in); err != nil {
		extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
		return
	}
	link, ok := e.connectURL(r.Context(), in.State)
	extensions.WriteJSON(w, http.StatusOK, extensions.RemoteConnectResponse{URL: link, OK: ok})
}

func (e *Ext) handleRemoteFinishConnect(w http.ResponseWriter, r *http.Request, body []byte) {
	var in extensions.RemoteFinishConnectRequest
	if err := json.Unmarshal(body, &in); err != nil {
		extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
		return
	}
	subReq := r.Clone(r.Context())
	if len(in.Query) > 0 {
		q := url.Values(in.Query)
		u := *r.URL
		u.RawQuery = q.Encode()
		subReq.URL = &u
	}
	if err := e.FinishConnect(subReq, in.Org, in.By, in.Code); err != nil {
		if isTakenError(err) {
			extensions.WriteError(w, http.StatusConflict, "taken", err.Error())
			return
		}
		extensions.WriteError(w, http.StatusBadGateway, "failed", err.Error())
		return
	}
	extensions.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (e *Ext) handleRemoteWebhook(w http.ResponseWriter, r *http.Request, body []byte) {
	var in extensions.RemoteWebhookRequest
	if err := json.Unmarshal(body, &in); err != nil {
		extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
		return
	}
	rawBody, err := base64.StdEncoding.DecodeString(in.BodyBase64)
	if err != nil {
		extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid body_base64: "+err.Error())
		return
	}
	cleanPath := "/" + strings.TrimPrefix(in.Path, "/")
	if cleanPath == "/" {
		cleanPath = "/" + strings.TrimPrefix(r.PathValue("path"), "/")
	}
	target := cleanPath
	if in.Query != "" {
		target += "?" + in.Query
	}
	method := in.Method
	if method == "" {
		method = http.MethodPost
	}
	subReq, err := http.NewRequestWithContext(r.Context(), method, target, bytes.NewReader(rawBody))
	if err != nil {
		extensions.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	for k, vs := range in.Headers {
		for _, v := range vs {
			subReq.Header.Add(k, v)
		}
	}

	rec := httptest.NewRecorder()
	switch cleanPath {
	case "/events", "/v1/linear/events":
		e.handleEvents(rec, subReq)
	case "/oauth", "/v1/linear/oauth":
		e.handleOAuth(rec, subReq)
	default:
		extensions.WriteError(w, http.StatusNotFound, "not_found", "unknown linear webhook path "+cleanPath)
		return
	}
	resHeaders := map[string][]string{}
	for k, vs := range rec.Header() {
		resHeaders[k] = append([]string(nil), vs...)
	}
	extensions.WriteJSON(w, http.StatusOK, extensions.RemoteWebhookResponse{
		Status:     rec.Code,
		Headers:    resHeaders,
		BodyBase64: base64.StdEncoding.EncodeToString(rec.Body.Bytes()),
	})
}
