// Package remote serves extensions over HTTP and lets them call the org server’s Host API.
package remote

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"contextdrop.dev/context-drop/legacy/extensions/sdk"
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

// Server serves the Context Drop remote extension HTTP protocol for one extension Manifest.
type Server struct {
	manifest sdk.Manifest
	secret   string

	onSend          func(*Context, sdk.RemoteSendRequest) (sdk.SendResult, *sdk.Error)
	onCall          map[string]func(*Context, sdk.Caller, json.RawMessage) (any, error)
	onCommand       map[string]func(*Context, sdk.CommandRequest) (sdk.CommandResponse, error)
	onSummary       func(*Context, string) (sdk.Summary, error)
	onDisconnect    func(*Context, string) (bool, error)
	onConnect       func(*Context, sdk.RemoteConnectRequest) (sdk.RemoteConnectResponse, error)
	onFinishConnect func(*Context, sdk.RemoteFinishConnectRequest) error
	onSetupForm     func(*Context, sdk.RemoteSetupFormRequest) error
	onWebhook       map[string]func(*Context, sdk.RemoteWebhookRequest) (sdk.RemoteWebhookResponse, error)
	onIcon          func(*Context, string, string, []byte) error
	onAgentIcon     func(*Context, string, string, string, []byte) error
}

// New creates a new extension HTTP server for manifest. It returns an error if manifest is invalid.
func New(manifest sdk.Manifest, opts ...Option) (*Server, error) {
	if manifest.APIVersion == "" {
		manifest.APIVersion = sdk.ManifestAPIVersion
	}
	if err := manifest.Validate(); err != nil {
		return nil, err
	}
	s := &Server{
		manifest:  manifest,
		onCall:    map[string]func(*Context, sdk.Caller, json.RawMessage) (any, error){},
		onCommand: map[string]func(*Context, sdk.CommandRequest) (sdk.CommandResponse, error){},
		onWebhook: map[string]func(*Context, sdk.RemoteWebhookRequest) (sdk.RemoteWebhookResponse, error){},
	}
	for _, opt := range opts {
		opt(s)
	}
	return s, nil
}

func (s *Server) OnSend(fn func(*Context, sdk.RemoteSendRequest) (sdk.SendResult, *sdk.Error)) *Server {
	s.onSend = fn
	return s
}

func (s *Server) OnCall(method string, fn func(*Context, sdk.Caller, json.RawMessage) (any, error)) *Server {
	s.onCall[method] = fn
	return s
}

// OnCommand registers a handler for a declarative command path (e.g. "status" or "issues/list").
func (s *Server) OnCommand(path string, fn func(*Context, sdk.CommandRequest) (sdk.CommandResponse, error)) *Server {
	s.onCommand[strings.Trim(path, "/")] = fn
	return s
}

func (s *Server) OnSummary(fn func(*Context, string) (sdk.Summary, error)) *Server {
	s.onSummary = fn
	return s
}

func (s *Server) OnDisconnect(fn func(*Context, string) (bool, error)) *Server {
	s.onDisconnect = fn
	return s
}

func (s *Server) OnConnect(fn func(*Context, sdk.RemoteConnectRequest) (sdk.RemoteConnectResponse, error)) *Server {
	s.onConnect = fn
	return s
}

func (s *Server) OnFinishConnect(fn func(*Context, sdk.RemoteFinishConnectRequest) error) *Server {
	s.onFinishConnect = fn
	return s
}

func (s *Server) OnSetupForm(fn func(*Context, sdk.RemoteSetupFormRequest) error) *Server {
	s.onSetupForm = fn
	return s
}

func (s *Server) OnWebhook(path string, fn func(*Context, sdk.RemoteWebhookRequest) (sdk.RemoteWebhookResponse, error)) *Server {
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
		sdk.WriteJSON(w, http.StatusOK, s.manifest)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		sdk.WriteError(w, http.StatusBadRequest, "bad_request", "could not read body")
		return
	}
	if !sdk.VerifyRequest(s.secret, r.Method, r.URL.Path, body, r.Header.Get(sdk.HeaderTimestamp), r.Header.Get(sdk.HeaderSignature), time.Now()) {
		sdk.WriteError(w, http.StatusUnauthorized, "unauthorized", "invalid or expired request signature")
		return
	}
	var hostClient *HostClient
	if hu, ht := r.Header.Get(sdk.HeaderHostURL), r.Header.Get(sdk.HeaderHostToken); hu != "" && ht != "" {
		hostClient = NewHostClient(hu, ht, nil)
	}
	ec := &Context{
		Context: r.Context(),
		Org:     r.Header.Get(sdk.HeaderOrg),
		Host:    hostClient,
	}
	decode := func(in any) bool {
		if err := json.Unmarshal(body, in); err != nil {
			sdk.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
			return false
		}
		return true
	}
	unsupported := func(what string) {
		sdk.WriteError(w, http.StatusNotImplemented, "unsupported", what+" is not implemented")
	}
	decodeIcon := func() (in sdk.RemoteIconRequest, image []byte, ok bool) {
		if !decode(&in) {
			return in, nil, false
		}
		image, err := base64.StdEncoding.DecodeString(in.ImageBase64)
		if err != nil {
			sdk.WriteError(w, http.StatusBadRequest, "bad_request", "invalid base64 image")
		}
		return in, image, err == nil
	}

	if r.Method != http.MethodPost {
		sdk.WriteError(w, http.StatusNotFound, "not_found", "unknown endpoint")
		return
	}
	switch path := r.URL.Path; {
	case path == "/send":
		if s.onSend == nil {
			unsupported("send")
			return
		}
		var in sdk.RemoteSendRequest
		if !decode(&in) {
			return
		}
		ec.Org = cmp.Or(ec.Org, in.Org)
		res, perr := s.onSend(ec, in)
		if perr != nil {
			sdk.Fail(w, perr)
			return
		}
		sdk.WriteJSON(w, http.StatusOK, res)

	case strings.HasPrefix(path, "/call/"):
		method := strings.TrimPrefix(path, "/call/")
		fn, ok := s.onCall[method]
		if !ok {
			sdk.WriteError(w, http.StatusNotFound, "unknown_method", fmt.Sprintf("unknown method %q", method))
			return
		}
		var in sdk.RemoteCallRequest
		if !decode(&in) {
			return
		}
		ec.Org = cmp.Or(ec.Org, in.Org)
		out, err := fn(ec, in.Caller.ToCaller(), in.Input)
		answer(w, out, err)

	case path == "/command", strings.HasPrefix(path, "/command/"):
		var wire struct {
			Org          string            `json:"org"`
			Caller       sdk.RemoteCaller  `json:"caller"`
			Command      []string          `json:"command"`
			Args         []string          `json:"args"`
			Flags        map[string]any    `json:"flags"`
			FormValues   map[string]string `json:"form_values"`
			Continuation string            `json:"continuation"`
			Poll         bool              `json:"poll"`
		}
		if !decode(&wire) {
			return
		}
		ec.Org = cmp.Or(ec.Org, wire.Org)
		key := strings.Join(wire.Command, "/")
		if key == "" {
			key = strings.Trim(strings.TrimPrefix(path, "/command"), "/")
		}
		fn, ok := s.onCommand[key]
		if !ok {
			fn, ok = s.onCommand["*"]
		}
		if !ok {
			sdk.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("unknown command %q", key))
			return
		}
		resp, err := fn(ec, sdk.CommandRequest{
			Org: ec.Org, Caller: wire.Caller.ToCaller(), Command: wire.Command,
			Args: wire.Args, Flags: wire.Flags, FormValues: wire.FormValues,
			Continuation: wire.Continuation, Poll: wire.Poll,
		})
		answer(w, resp, err)

	case path == "/summary":
		if s.onSummary == nil {
			sdk.WriteJSON(w, http.StatusOK, sdk.Summary{Name: s.manifest.Name, Title: s.manifest.DisplayTitle()})
			return
		}
		var in sdk.RemoteOrgRequest
		_ = json.Unmarshal(body, &in)
		sum, err := s.onSummary(ec, cmp.Or(in.Org, ec.Org))
		answer(w, sum, err)

	case path == "/disconnect":
		if s.onDisconnect == nil {
			sdk.WriteJSON(w, http.StatusOK, sdk.RemoteDisconnectResponse{})
			return
		}
		var in sdk.RemoteOrgRequest
		_ = json.Unmarshal(body, &in)
		was, err := s.onDisconnect(ec, cmp.Or(in.Org, ec.Org))
		answer(w, sdk.RemoteDisconnectResponse{WasConnected: was}, err)

	case path == "/connect":
		if s.onConnect == nil {
			sdk.WriteJSON(w, http.StatusOK, sdk.RemoteConnectResponse{OK: false})
			return
		}
		var in sdk.RemoteConnectRequest
		if !decode(&in) {
			return
		}
		res, err := s.onConnect(ec, in)
		answer(w, res, err)

	case path == "/connect/finish":
		if s.onFinishConnect == nil {
			unsupported("connect finish")
			return
		}
		var in sdk.RemoteFinishConnectRequest
		if !decode(&in) {
			return
		}
		answer(w, map[string]bool{"ok": true}, s.onFinishConnect(ec, in))

	case path == "/setup":
		if s.onSetupForm == nil {
			unsupported("form setup")
			return
		}
		var in sdk.RemoteSetupFormRequest
		if !decode(&in) {
			return
		}
		answer(w, map[string]bool{"ok": true}, s.onSetupForm(ec, in))

	case strings.HasPrefix(path, "/webhook/"):
		var in sdk.RemoteWebhookRequest
		if !decode(&in) {
			return
		}
		whPath := "/" + strings.Trim(in.Path, "/")
		fn, ok := s.onWebhook[whPath]
		if !ok {
			fn, ok = s.onWebhook["/*"]
		}
		if !ok {
			sdk.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("unknown webhook %q", whPath))
			return
		}
		res, err := fn(ec, in)
		res.Status = cmp.Or(res.Status, http.StatusOK)
		answer(w, res, err)

	case path == "/icon":
		if s.onIcon == nil {
			unsupported("icon change")
			return
		}
		in, img, ok := decodeIcon()
		if !ok {
			return
		}
		answer(w, map[string]bool{"ok": true}, s.onIcon(ec, in.Org, in.App, img))

	case path == "/agent-icon":
		if s.onAgentIcon == nil {
			unsupported("agent icon change")
			return
		}
		in, img, ok := decodeIcon()
		if !ok {
			return
		}
		answer(w, map[string]bool{"ok": true}, s.onAgentIcon(ec, in.Org, in.Agent, in.App, img))

	default:
		sdk.WriteError(w, http.StatusNotFound, "not_found", "unknown endpoint")
	}
}

// answer writes what a handler returned: out, or its error.
func answer(w http.ResponseWriter, out any, err error) {
	var perr *sdk.Error
	switch {
	case err == nil:
		sdk.WriteJSON(w, http.StatusOK, out)
	case errors.As(err, &perr):
		sdk.Fail(w, perr)
	case errors.Is(err, sdk.ErrTaken):
		sdk.WriteError(w, http.StatusConflict, "taken", err.Error())
	default:
		sdk.WriteError(w, http.StatusUnprocessableEntity, "failed", err.Error())
	}
}
