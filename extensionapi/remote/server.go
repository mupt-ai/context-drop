// Package remote serves extensions over HTTP and lets them call the org server’s Host API.
package remote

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

	"contextdrop.dev/context-drop/extensionapi"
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
	manifest   extensionapi.Manifest
	secret     string
	httpClient *http.Client

	onSend          func(*Context, extensionapi.RemoteSendRequest) (extensionapi.SendResult, *extensionapi.Error)
	onCall          map[string]func(*Context, extensionapi.Caller, json.RawMessage) (any, error)
	onCommand       map[string]func(*Context, extensionapi.CommandRequest) (extensionapi.CommandResponse, error)
	onSummary       func(*Context, string) (extensionapi.Summary, error)
	onDisconnect    func(*Context, string) (bool, error)
	onConnect       func(*Context, extensionapi.RemoteConnectRequest) (extensionapi.RemoteConnectResponse, error)
	onFinishConnect func(*Context, extensionapi.RemoteFinishConnectRequest) error
	onSetupForm     func(*Context, extensionapi.RemoteSetupFormRequest) error
	onWebhook       map[string]func(*Context, extensionapi.RemoteWebhookRequest) (extensionapi.RemoteWebhookResponse, error)
	onIcon          func(*Context, string, string, []byte) error
	onAgentIcon     func(*Context, string, string, string, []byte) error
}

// New creates a new extension HTTP server for manifest. It returns an error if manifest is invalid.
func New(manifest extensionapi.Manifest, opts ...Option) (*Server, error) {
	if manifest.APIVersion == "" {
		manifest.APIVersion = extensionapi.ManifestAPIVersion
	}
	if err := manifest.Validate(); err != nil {
		return nil, err
	}
	s := &Server{
		manifest:  manifest,
		onCall:    map[string]func(*Context, extensionapi.Caller, json.RawMessage) (any, error){},
		onCommand: map[string]func(*Context, extensionapi.CommandRequest) (extensionapi.CommandResponse, error){},
		onWebhook: map[string]func(*Context, extensionapi.RemoteWebhookRequest) (extensionapi.RemoteWebhookResponse, error){},
	}
	for _, opt := range opts {
		opt(s)
	}
	return s, nil
}

func (s *Server) OnSend(fn func(*Context, extensionapi.RemoteSendRequest) (extensionapi.SendResult, *extensionapi.Error)) *Server {
	s.onSend = fn
	return s
}

func (s *Server) OnCall(method string, fn func(*Context, extensionapi.Caller, json.RawMessage) (any, error)) *Server {
	s.onCall[method] = fn
	return s
}

// OnCommand registers a handler for a declarative command path (e.g. "status" or "issues/list").
func (s *Server) OnCommand(path string, fn func(*Context, extensionapi.CommandRequest) (extensionapi.CommandResponse, error)) *Server {
	s.onCommand[strings.Trim(path, "/")] = fn
	return s
}

func (s *Server) OnSummary(fn func(*Context, string) (extensionapi.Summary, error)) *Server {
	s.onSummary = fn
	return s
}

func (s *Server) OnDisconnect(fn func(*Context, string) (bool, error)) *Server {
	s.onDisconnect = fn
	return s
}

func (s *Server) OnConnect(fn func(*Context, extensionapi.RemoteConnectRequest) (extensionapi.RemoteConnectResponse, error)) *Server {
	s.onConnect = fn
	return s
}

func (s *Server) OnFinishConnect(fn func(*Context, extensionapi.RemoteFinishConnectRequest) error) *Server {
	s.onFinishConnect = fn
	return s
}

func (s *Server) OnSetupForm(fn func(*Context, extensionapi.RemoteSetupFormRequest) error) *Server {
	s.onSetupForm = fn
	return s
}

func (s *Server) OnWebhook(path string, fn func(*Context, extensionapi.RemoteWebhookRequest) (extensionapi.RemoteWebhookResponse, error)) *Server {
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
		extensionapi.WriteJSON(w, http.StatusOK, s.manifest)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "could not read body")
		return
	}
	if !extensionapi.VerifyRequest(s.secret, r.Method, r.URL.Path, body, r.Header.Get(extensionapi.HeaderTimestamp), r.Header.Get(extensionapi.HeaderSignature), time.Now()) {
		extensionapi.WriteError(w, http.StatusUnauthorized, "unauthorized", "invalid or expired request signature")
		return
	}
	var hostClient *HostClient
	if hu, ht := r.Header.Get(extensionapi.HeaderHostURL), r.Header.Get(extensionapi.HeaderHostToken); hu != "" && ht != "" {
		hostClient = NewHostClient(hu, ht, s.httpClient)
	}
	ec := &Context{
		Context: r.Context(),
		Org:     r.Header.Get(extensionapi.HeaderOrg),
		Host:    hostClient,
	}

	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/send":
		if s.onSend == nil {
			extensionapi.WriteError(w, http.StatusNotImplemented, "unsupported", "send is not implemented")
			return
		}
		var in extensionapi.RemoteSendRequest
		if err := json.Unmarshal(body, &in); err != nil {
			extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		if ec.Org == "" {
			ec.Org = in.Org
		}
		res, perr := s.onSend(ec, in)
		if perr != nil {
			extensionapi.Fail(w, perr)
			return
		}
		extensionapi.WriteJSON(w, http.StatusOK, res)

	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/call/"):
		method := strings.TrimPrefix(r.URL.Path, "/call/")
		fn, ok := s.onCall[method]
		if !ok {
			extensionapi.WriteError(w, http.StatusNotFound, "unknown_method", fmt.Sprintf("unknown method %q", method))
			return
		}
		var in extensionapi.RemoteCallRequest
		if err := json.Unmarshal(body, &in); err != nil {
			extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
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
		extensionapi.WriteJSON(w, http.StatusOK, out)

	case r.Method == http.MethodPost && (r.URL.Path == "/command" || strings.HasPrefix(r.URL.Path, "/command/")):
		var wire struct {
			Org          string                    `json:"org"`
			Caller       extensionapi.RemoteCaller `json:"caller"`
			Command      []string                  `json:"command"`
			Args         []string                  `json:"args"`
			Flags        map[string]any            `json:"flags"`
			FormValues   map[string]string         `json:"form_values"`
			Continuation string                    `json:"continuation"`
			Poll         bool                      `json:"poll"`
		}
		if err := json.Unmarshal(body, &wire); err != nil {
			extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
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
			extensionapi.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("unknown command %q", key))
			return
		}
		resp, err := fn(ec, extensionapi.CommandRequest{
			Org: ec.Org, Caller: wire.Caller.ToCaller(), Command: wire.Command,
			Args: wire.Args, Flags: wire.Flags, FormValues: wire.FormValues,
			Continuation: wire.Continuation, Poll: wire.Poll,
		})
		if err != nil {
			writeHandlerError(w, err)
			return
		}
		extensionapi.WriteJSON(w, http.StatusOK, resp)

	case r.Method == http.MethodPost && r.URL.Path == "/summary":
		if s.onSummary == nil {
			extensionapi.WriteJSON(w, http.StatusOK, extensionapi.Summary{Name: s.manifest.Name, Title: s.manifest.DisplayTitle()})
			return
		}
		var in extensionapi.RemoteOrgRequest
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
		extensionapi.WriteJSON(w, http.StatusOK, sum)

	case r.Method == http.MethodPost && r.URL.Path == "/disconnect":
		if s.onDisconnect == nil {
			extensionapi.WriteJSON(w, http.StatusOK, extensionapi.RemoteDisconnectResponse{})
			return
		}
		var in extensionapi.RemoteOrgRequest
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
		extensionapi.WriteJSON(w, http.StatusOK, extensionapi.RemoteDisconnectResponse{WasConnected: was})

	case r.Method == http.MethodPost && r.URL.Path == "/connect":
		if s.onConnect == nil {
			extensionapi.WriteJSON(w, http.StatusOK, extensionapi.RemoteConnectResponse{OK: false})
			return
		}
		var in extensionapi.RemoteConnectRequest
		if err := json.Unmarshal(body, &in); err != nil {
			extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		res, err := s.onConnect(ec, in)
		if err != nil {
			writeHandlerError(w, err)
			return
		}
		extensionapi.WriteJSON(w, http.StatusOK, res)

	case r.Method == http.MethodPost && r.URL.Path == "/connect/finish":
		if s.onFinishConnect == nil {
			extensionapi.WriteError(w, http.StatusNotImplemented, "unsupported", "connect finish is not implemented")
			return
		}
		var in extensionapi.RemoteFinishConnectRequest
		if err := json.Unmarshal(body, &in); err != nil {
			extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		if err := s.onFinishConnect(ec, in); err != nil {
			if errors.Is(err, extensionapi.ErrTaken) {
				extensionapi.WriteError(w, http.StatusConflict, "taken", err.Error())
				return
			}
			writeHandlerError(w, err)
			return
		}
		extensionapi.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case r.Method == http.MethodPost && r.URL.Path == "/setup":
		if s.onSetupForm == nil {
			extensionapi.WriteError(w, http.StatusNotImplemented, "unsupported", "form setup is not implemented")
			return
		}
		var in extensionapi.RemoteSetupFormRequest
		if err := json.Unmarshal(body, &in); err != nil {
			extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		if err := s.onSetupForm(ec, in); err != nil {
			writeHandlerError(w, err)
			return
		}
		extensionapi.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/webhook/"):
		var in extensionapi.RemoteWebhookRequest
		if err := json.Unmarshal(body, &in); err != nil {
			extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		whPath := "/" + strings.Trim(in.Path, "/")
		fn, ok := s.onWebhook[whPath]
		if !ok {
			fn, ok = s.onWebhook["/*"]
		}
		if !ok {
			extensionapi.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("unknown webhook %q", whPath))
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
		extensionapi.WriteJSON(w, http.StatusOK, res)

	case r.Method == http.MethodPost && r.URL.Path == "/icon":
		if s.onIcon == nil {
			extensionapi.WriteError(w, http.StatusNotImplemented, "unsupported", "icons are not implemented")
			return
		}
		var in extensionapi.RemoteIconRequest
		if err := json.Unmarshal(body, &in); err != nil {
			extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		img, err := base64.StdEncoding.DecodeString(in.ImageBase64)
		if err != nil {
			extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "invalid base64 image")
			return
		}
		if err := s.onIcon(ec, in.Org, in.App, img); err != nil {
			writeHandlerError(w, err)
			return
		}
		extensionapi.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})

	case r.Method == http.MethodPost && r.URL.Path == "/agent-icon":
		if s.onAgentIcon == nil {
			extensionapi.WriteError(w, http.StatusNotImplemented, "unsupported", "agent icons are not implemented")
			return
		}
		var in extensionapi.RemoteIconRequest
		if err := json.Unmarshal(body, &in); err != nil {
			extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return
		}
		img, err := base64.StdEncoding.DecodeString(in.ImageBase64)
		if err != nil {
			extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "invalid base64 image")
			return
		}
		if err := s.onAgentIcon(ec, in.Org, in.Agent, in.App, img); err != nil {
			writeHandlerError(w, err)
			return
		}
		extensionapi.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})

	default:
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", "unknown endpoint")
	}
}

func writeHandlerError(w http.ResponseWriter, err error) {
	var perr *extensionapi.Error
	if errors.As(err, &perr) {
		extensionapi.Fail(w, perr)
		return
	}
	extensionapi.WriteError(w, http.StatusUnprocessableEntity, "failed", err.Error())
}
