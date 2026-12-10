// Package sdk provides a Go server and Host API client for writing Context Drop remote extensions.
package sdk

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// Context is passed to every extension handler, carrying the request context, org, and a
// pre-authenticated HostClient scoped to this org and the extension's approved `needs`.
type Context struct {
	context.Context
	Org  string
	Host *HostClient
}

// Option configures an extension Server.
type Option func(*Server)

// WithSecret configures the shared HMAC-SHA256 signing secret used to verify requests from core.
func WithSecret(secret string) Option {
	return func(s *Server) { s.secret = secret }
}

// WithHTTPClient sets the HTTP client used by HostClient when calling back into core.
func WithHTTPClient(c *http.Client) Option {
	return func(s *Server) { s.httpClient = c }
}

// Server serves the Context Drop remote extension HTTP protocol for one extension Manifest.
type Server struct {
	manifest   extensions.Manifest
	secret     string
	httpClient *http.Client

	onSend          func(*Context, extensions.RemoteSendRequest) (pool.SendResult, *pool.Error)
	onCall          map[string]func(*Context, extensions.Caller, json.RawMessage) (any, error)
	onCommand       map[string]func(*Context, extensions.CommandRequest) (extensions.CommandResponse, error)
	onSummary       func(*Context, string) (extensions.Summary, error)
	onDisconnect    func(*Context, string) (bool, error)
	onConnect       func(*Context, extensions.RemoteConnectRequest) (extensions.RemoteConnectResponse, error)
	onFinishConnect func(*Context, extensions.RemoteFinishConnectRequest) error
	onSetupForm     func(*Context, extensions.RemoteSetupFormRequest) error
	onWebhook       map[string]func(*Context, extensions.RemoteWebhookRequest) (extensions.RemoteWebhookResponse, error)
	onIcon          func(*Context, string, string, []byte) error
	onAgentIcon     func(*Context, string, string, string, []byte) error
}

// New creates a new extension HTTP server for manifest. It returns an error if manifest is invalid.
func New(manifest extensions.Manifest, opts ...Option) (*Server, error) {
	if manifest.APIVersion == "" {
		manifest.APIVersion = extensions.ManifestAPIVersion
	}
	if err := manifest.Validate(); err != nil {
		return nil, err
	}
	s := &Server{
		manifest:  manifest,
		onCall:    map[string]func(*Context, extensions.Caller, json.RawMessage) (any, error){},
		onCommand: map[string]func(*Context, extensions.CommandRequest) (extensions.CommandResponse, error){},
		onWebhook: map[string]func(*Context, extensions.RemoteWebhookRequest) (extensions.RemoteWebhookResponse, error){},
	}
	for _, opt := range opts {
		opt(s)
	}
	return s, nil
}

func (s *Server) OnSend(fn func(*Context, extensions.RemoteSendRequest) (pool.SendResult, *pool.Error)) *Server {
	s.onSend = fn
	return s
}

func (s *Server) OnCall(method string, fn func(*Context, extensions.Caller, json.RawMessage) (any, error)) *Server {
	s.onCall[method] = fn
	return s
}

// OnCommand registers a handler for a declarative command path (e.g. "status" or "issues/list").
func (s *Server) OnCommand(path string, fn func(*Context, extensions.CommandRequest) (extensions.CommandResponse, error)) *Server {
	s.onCommand[strings.Trim(path, "/")] = fn
	return s
}

func (s *Server) OnSummary(fn func(*Context, string) (extensions.Summary, error)) *Server {
	s.onSummary = fn
	return s
}

func (s *Server) OnDisconnect(fn func(*Context, string) (bool, error)) *Server {
	s.onDisconnect = fn
	return s
}

func (s *Server) OnConnect(fn func(*Context, extensions.RemoteConnectRequest) (extensions.RemoteConnectResponse, error)) *Server {
	s.onConnect = fn
	return s
}

func (s *Server) OnFinishConnect(fn func(*Context, extensions.RemoteFinishConnectRequest) error) *Server {
	s.onFinishConnect = fn
	return s
}

func (s *Server) OnSetupForm(fn func(*Context, extensions.RemoteSetupFormRequest) error) *Server {
	s.onSetupForm = fn
	return s
}

func (s *Server) OnWebhook(path string, fn func(*Context, extensions.RemoteWebhookRequest) (extensions.RemoteWebhookResponse, error)) *Server {
	s.onWebhook["/"+strings.Trim(path, "/")] = fn
	return s
}

func (s *Server) OnIcon(fn func(*Context, string, string, []byte) error) *Server {
	s.onIcon = fn
	return s
}

func (s *Server) OnAgentIcon(fn func(*Context, string, string, string, []byte) error) *Server {
	s.onAgentIcon = fn
	return s
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/manifest" {
		extensions.WriteJSON(w, http.StatusOK, s.manifest)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		extensions.WriteError(w, http.StatusBadRequest, "bad_request", "could not read body")
		return
	}
	if s.secret != "" {
		if !extensions.VerifyRequest(s.secret, r.Method, r.URL.Path, body, r.Header.Get(extensions.HeaderTimestamp), r.Header.Get(extensions.HeaderSignature), time.Now()) {
			extensions.WriteError(w, http.StatusUnauthorized, "unauthorized", "invalid or expired request signature")
			return
		}
	}
	var hostClient *HostClient
	if hu, ht := r.Header.Get(extensions.HeaderHostURL), r.Header.Get(extensions.HeaderHostToken); hu != "" && ht != "" {
		hostClient = NewHostClient(hu, ht, s.httpClient)
	}
	ec := &Context{
		Context: r.Context(),
		Org:     r.Header.Get(extensions.HeaderOrg),
		Host:    hostClient,
	}

	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/send":
		if s.onSend == nil {
			extensions.WriteError(w, http.StatusNotImplemented, "unsupported", "send is not implemented")
			return
		}
		var in extensions.RemoteSendRequest
		if err := json.Unmarshal(body, &in); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		if ec.Org == "" {
			ec.Org = in.Org
		}
		res, perr := s.onSend(ec, in)
		if perr != nil {
			extensions.Fail(w, perr)
			return
		}
		extensions.WriteJSON(w, http.StatusOK, res)

	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/call/"):
		method := strings.TrimPrefix(r.URL.Path, "/call/")
		fn, ok := s.onCall[method]
		if !ok {
			extensions.WriteError(w, http.StatusNotFound, "unknown_method", fmt.Sprintf("unknown method %q", method))
			return
		}
		var in extensions.RemoteCallRequest
		if err := json.Unmarshal(body, &in); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		if ec.Org == "" {
			ec.Org = in.Org
		}
		out, err := fn(ec, in.Caller.ToCaller(), in.Input)
		if err != nil {
			writeHandlerError(w, err)
			return
		}
		extensions.WriteJSON(w, http.StatusOK, out)

	case r.Method == http.MethodPost && (r.URL.Path == "/command" || strings.HasPrefix(r.URL.Path, "/command/")):
		var wire struct {
			Org          string                  `json:"org"`
			Caller       extensions.RemoteCaller `json:"caller"`
			Command      []string                `json:"command"`
			Args         []string                `json:"args"`
			Flags        map[string]any          `json:"flags"`
			FormValues   map[string]string       `json:"form_values"`
			Continuation string                  `json:"continuation"`
			Poll         bool                    `json:"poll"`
		}
		if err := json.Unmarshal(body, &wire); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		if ec.Org == "" {
			ec.Org = wire.Org
		}
		key := strings.Join(wire.Command, "/")
		if key == "" {
			key = strings.Trim(strings.TrimPrefix(r.URL.Path, "/command"), "/")
		}
		fn, ok := s.onCommand[key]
		if !ok {
			fn, ok = s.onCommand["*"]
		}
		if !ok {
			extensions.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("unknown command %q", key))
			return
		}
		resp, err := fn(ec, extensions.CommandRequest{
			Org: ec.Org, Caller: wire.Caller.ToCaller(), Command: wire.Command,
			Args: wire.Args, Flags: wire.Flags, FormValues: wire.FormValues,
			Continuation: wire.Continuation, Poll: wire.Poll,
		})
		if err != nil {
			writeHandlerError(w, err)
			return
		}
		extensions.WriteJSON(w, http.StatusOK, resp)

	case r.Method == http.MethodPost && r.URL.Path == "/summary":
		if s.onSummary == nil {
			extensions.WriteJSON(w, http.StatusOK, extensions.Summary{Name: s.manifest.Name, Title: s.manifest.DisplayTitle()})
			return
		}
		var in extensions.RemoteOrgRequest
		_ = json.Unmarshal(body, &in)
		org := in.Org
		if org == "" {
			org = ec.Org
		}
		sum, err := s.onSummary(ec, org)
		if err != nil {
			writeHandlerError(w, err)
			return
		}
		extensions.WriteJSON(w, http.StatusOK, sum)

	case r.Method == http.MethodPost && r.URL.Path == "/disconnect":
		if s.onDisconnect == nil {
			extensions.WriteJSON(w, http.StatusOK, extensions.RemoteDisconnectResponse{})
			return
		}
		var in extensions.RemoteOrgRequest
		_ = json.Unmarshal(body, &in)
		org := in.Org
		if org == "" {
			org = ec.Org
		}
		was, err := s.onDisconnect(ec, org)
		if err != nil {
			writeHandlerError(w, err)
			return
		}
		extensions.WriteJSON(w, http.StatusOK, extensions.RemoteDisconnectResponse{WasConnected: was})

	case r.Method == http.MethodPost && r.URL.Path == "/connect":
		if s.onConnect == nil {
			extensions.WriteJSON(w, http.StatusOK, extensions.RemoteConnectResponse{OK: false})
			return
		}
		var in extensions.RemoteConnectRequest
		if err := json.Unmarshal(body, &in); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		res, err := s.onConnect(ec, in)
		if err != nil {
			writeHandlerError(w, err)
			return
		}
		extensions.WriteJSON(w, http.StatusOK, res)

	case r.Method == http.MethodPost && r.URL.Path == "/connect/finish":
		if s.onFinishConnect == nil {
			extensions.WriteError(w, http.StatusNotImplemented, "unsupported", "connect finish is not implemented")
			return
		}
		var in extensions.RemoteFinishConnectRequest
		if err := json.Unmarshal(body, &in); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		if err := s.onFinishConnect(ec, in); err != nil {
			if errors.Is(err, extensions.ErrTaken) {
				extensions.WriteError(w, http.StatusConflict, "taken", err.Error())
				return
			}
			writeHandlerError(w, err)
			return
		}
		extensions.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case r.Method == http.MethodPost && r.URL.Path == "/setup":
		if s.onSetupForm == nil {
			extensions.WriteError(w, http.StatusNotImplemented, "unsupported", "form setup is not implemented")
			return
		}
		var in extensions.RemoteSetupFormRequest
		if err := json.Unmarshal(body, &in); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		if err := s.onSetupForm(ec, in); err != nil {
			writeHandlerError(w, err)
			return
		}
		extensions.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/webhook/"):
		var in extensions.RemoteWebhookRequest
		if err := json.Unmarshal(body, &in); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		whPath := "/" + strings.Trim(in.Path, "/")
		fn, ok := s.onWebhook[whPath]
		if !ok {
			fn, ok = s.onWebhook["/*"]
		}
		if !ok {
			extensions.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("unknown webhook %q", whPath))
			return
		}
		res, err := fn(ec, in)
		if err != nil {
			writeHandlerError(w, err)
			return
		}
		if res.Status == 0 {
			res.Status = http.StatusOK
		}
		extensions.WriteJSON(w, http.StatusOK, res)

	case r.Method == http.MethodPost && r.URL.Path == "/icon":
		if s.onIcon == nil {
			extensions.WriteError(w, http.StatusNotImplemented, "unsupported", "icons are not implemented")
			return
		}
		var in extensions.RemoteIconRequest
		if err := json.Unmarshal(body, &in); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		img, err := base64.StdEncoding.DecodeString(in.ImageBase64)
		if err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid base64 image")
			return
		}
		if err := s.onIcon(ec, in.Org, in.App, img); err != nil {
			writeHandlerError(w, err)
			return
		}
		extensions.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case r.Method == http.MethodPost && r.URL.Path == "/agent-icon":
		if s.onAgentIcon == nil {
			extensions.WriteError(w, http.StatusNotImplemented, "unsupported", "agent icons are not implemented")
			return
		}
		var in extensions.RemoteIconRequest
		if err := json.Unmarshal(body, &in); err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		img, err := base64.StdEncoding.DecodeString(in.ImageBase64)
		if err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", "invalid base64 image")
			return
		}
		if err := s.onAgentIcon(ec, in.Org, in.Agent, in.App, img); err != nil {
			writeHandlerError(w, err)
			return
		}
		extensions.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})

	default:
		extensions.WriteError(w, http.StatusNotFound, "not_found", "unknown endpoint")
	}
}

func writeHandlerError(w http.ResponseWriter, err error) {
	var perr *pool.Error
	if errors.As(err, &perr) {
		extensions.Fail(w, perr)
		return
	}
	extensions.WriteError(w, http.StatusUnprocessableEntity, "failed", err.Error())
}
