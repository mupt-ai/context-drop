// Package mcptest is a remote MCP server to test against: open, behind a key, or behind OAuth with an
// authorization server of its own.
package mcptest

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Call is a tool call the server took.
type Call struct {
	Tool string
	Args map[string]any
	Auth string // its Authorization header
}

// Tool is one of the server's tools, and what it answers.
type Tool struct {
	Name     string
	About    string
	Input    string // a JSON Schema; an object of anything when empty
	Output   string
	ReadOnly bool
	Answer   func(args map[string]any) (text string, structured any, isError bool)
}

// Server is a remote MCP server at URL.
type Server struct {
	*httptest.Server

	mu    sync.Mutex
	tools []Tool
	calls []Call
	key   string // the Authorization header it wants, when it takes a key
	// The authorization server's state, when it signs people in.
	oauth    bool
	n        int
	clients  map[string]string // client ID -> redirect URI
	codes    map[string]code
	access   map[string]time.Time // live access tokens and their ends
	refresh  map[string]bool      // refresh tokens not yet spent
	spent    int                  // refreshes that worked
	reused   int                  // spent refresh tokens that came back
	revoked  []string
	lifetime time.Duration
	issuer   string // the iss it answers with, when not its own
}

type code struct{ client, challenge, resource string }

// New starts an open server with tools.
func New(tools ...Tool) *Server {
	s := &Server{tools: tools, clients: map[string]string{}, codes: map[string]code{}, access: map[string]time.Time{}, refresh: map[string]bool{}, lifetime: time.Hour}
	h := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server { return s.build(r.Header.Get("Authorization")) }, &mcp.StreamableHTTPOptions{Stateless: true})
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if !s.lets(r) {
			if s.signsIn() {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource/mcp", scope="tools"`, s.Server.URL))
			}
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	})
	s.authServer(mux)
	s.Server = httptest.NewServer(mux)
	return s
}

// Endpoint is the URL an owner adds.
func (s *Server) Endpoint() string { return s.Server.URL + "/mcp" }

// NeedKey makes the server take only requests with this Authorization header.
func (s *Server) NeedKey(header string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.key = header
}

// NeedSignIn puts the server behind its own OAuth.
func (s *Server) NeedSignIn() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.oauth = true
}

// Tools replaces the server's tools.
func (s *Server) Tools(tools ...Tool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tools = tools
}

// Calls are the tool calls it has taken.
func (s *Server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

// Expire ends every access token, as time would.
func (s *Server) Expire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.access)
}

// SignOut ends every token, refresh tokens too.
func (s *Server) SignOut() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.access)
	clear(s.refresh)
}

// Lifetime sets how long the access tokens it gives from now on say they last.
func (s *Server) Lifetime(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lifetime = d
}

// AnswerAs makes the authorization server name another issuer when it sends people back.
func (s *Server) AnswerAs(issuer string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.issuer = issuer
}

// Refreshes are how many refreshes worked, and how many spent a refresh token twice.
func (s *Server) Refreshes() (worked, reused int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.spent, s.reused
}

// Revoked are the tokens it was told to end.
func (s *Server) Revoked() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.revoked)
}

func (s *Server) signsIn() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.oauth
}

func (s *Server) lets(r *http.Request) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	got := r.Header.Get("Authorization")
	if s.oauth {
		until, ok := s.access[strings.TrimPrefix(got, "Bearer ")]
		return ok && time.Now().Before(until)
	}
	return s.key == "" || got == s.key
}

func (s *Server) build(auth string) *mcp.Server {
	s.mu.Lock()
	defer s.mu.Unlock()
	srv := mcp.NewServer(&mcp.Implementation{Name: "tracker", Title: "Tracker", Version: "1"}, nil)
	for _, t := range s.tools {
		in := t.Input
		if in == "" {
			in = `{"type":"object"}`
		}
		tool := &mcp.Tool{Name: t.Name, Description: t.About, InputSchema: json.RawMessage(in), Annotations: &mcp.ToolAnnotations{ReadOnlyHint: t.ReadOnly}}
		if t.Output != "" {
			tool.OutputSchema = json.RawMessage(t.Output)
		}
		srv.AddTool(tool, func(_ context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var args map[string]any
			_ = json.Unmarshal(r.Params.Arguments, &args)
			s.mu.Lock()
			s.calls = append(s.calls, Call{Tool: t.Name, Args: args, Auth: auth})
			s.mu.Unlock()
			text, structured, failed := "ok", any(nil), false
			if t.Answer != nil {
				text, structured, failed = t.Answer(args)
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}, StructuredContent: structured, IsError: failed}, nil
		})
	}
	return srv
}

// authServer is the smallest authorization server MCP's sign-in works with: metadata, registration, PKCE,
// and refresh tokens good for one use. It approves every sign-in.
func (s *Server) authServer(mux *http.ServeMux) {
	reply := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	only := func(fn http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !s.signsIn() {
				http.NotFound(w, r)
				return
			}
			fn(w, r)
		}
	}
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", only(func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 200, map[string]any{"resource": s.Endpoint(), "authorization_servers": []string{s.Server.URL}, "scopes_supported": []string{"tools"}})
	}))
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", only(func(w http.ResponseWriter, _ *http.Request) {
		u := s.Server.URL
		reply(w, 200, map[string]any{"issuer": u, "authorization_endpoint": u + "/authorize", "token_endpoint": u + "/token", "registration_endpoint": u + "/register",
			"revocation_endpoint": u + "/revoke", "code_challenge_methods_supported": []string{"S256"}, "response_types_supported": []string{"code"},
			"token_endpoint_auth_methods_supported": []string{"none"}, "authorization_response_iss_parameter_supported": true,
			"client_id_metadata_document_supported": true})
	}))
	mux.HandleFunc("POST /register", only(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			RedirectURIs []string `json:"redirect_uris"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil || len(in.RedirectURIs) != 1 {
			reply(w, 400, map[string]string{"error": "invalid_redirect_uri"})
			return
		}
		s.mu.Lock()
		s.n++
		id := fmt.Sprintf("client-%d", s.n)
		s.clients[id] = in.RedirectURIs[0]
		s.mu.Unlock()
		reply(w, 201, map[string]any{"client_id": id, "redirect_uris": in.RedirectURIs, "token_endpoint_auth_method": "none"})
	}))
	mux.HandleFunc("GET /authorize", only(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		s.mu.Lock()
		to := s.clients[q.Get("client_id")]
		s.n++
		c, iss := fmt.Sprintf("code-%d", s.n), s.issuer
		s.codes[c] = code{q.Get("client_id"), q.Get("code_challenge"), q.Get("resource")}
		s.mu.Unlock()
		if to == "" || to != q.Get("redirect_uri") || q.Get("code_challenge_method") != "S256" || q.Get("resource") != s.Endpoint() {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if iss == "" {
			iss = s.Server.URL
		}
		http.Redirect(w, r, to+"?"+url.Values{"code": {c}, "state": {q.Get("state")}, "iss": {iss}}.Encode(), http.StatusFound)
	}))
	mux.HandleFunc("POST /token", only(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f := r.PostForm
		s.mu.Lock()
		defer s.mu.Unlock()
		switch f.Get("grant_type") {
		case "authorization_code":
			c, ok := s.codes[f.Get("code")]
			delete(s.codes, f.Get("code"))
			sum := sha256.Sum256([]byte(f.Get("code_verifier")))
			if !ok || c.client != f.Get("client_id") || c.challenge != base64.RawURLEncoding.EncodeToString(sum[:]) || f.Get("resource") != c.resource {
				reply(w, 400, map[string]string{"error": "invalid_grant"})
				return
			}
		case "refresh_token":
			if t := f.Get("refresh_token"); !s.refresh[t] {
				s.reused++
				reply(w, 400, map[string]string{"error": "invalid_grant"})
				return
			}
			delete(s.refresh, f.Get("refresh_token"))
			s.spent++
		default:
			reply(w, 400, map[string]string{"error": "unsupported_grant_type"})
			return
		}
		s.n++
		access, refresh := fmt.Sprintf("access-%d", s.n), fmt.Sprintf("refresh-%d", s.n)
		s.access[access], s.refresh[refresh] = time.Now().Add(s.lifetime), true
		reply(w, 200, map[string]any{"access_token": access, "refresh_token": refresh, "token_type": "Bearer", "expires_in": int(s.lifetime.Seconds())})
	}))
	mux.HandleFunc("POST /revoke", only(func(_ http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		s.mu.Lock()
		defer s.mu.Unlock()
		s.revoked = append(s.revoked, r.PostForm.Get("token"))
	}))
}
