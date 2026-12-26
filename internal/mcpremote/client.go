// Package mcpremote is a client of remote MCP servers over Streamable HTTP: it lists a server's tools,
// calls them, and signs in to it with OAuth. It knows no vendor, and keeps nothing between calls.
package mcpremote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	callTimeout = 60 * time.Second
	// maxTools bounds what one server can put in the store.
	maxTools = 500
	// maxBody bounds one response, which a server chooses the size of.
	maxBody = 8 << 20
)

// Auth is the header a server's calls carry; the zero value sends none.
type Auth struct {
	Header string `json:"header"`
	Value  string `json:"value"`
}

// Bearer is the Auth of an OAuth access token.
func Bearer(token string) Auth { return Auth{Header: "Authorization", Value: "Bearer " + token} }

// Tool is one of a server's tools, as its tools/list says.
type Tool struct {
	Name        string          `json:"name"`
	Title       string          `json:"title,omitempty"`
	Description string          `json:"description,omitempty"`
	Input       json.RawMessage `json:"input,omitempty"`
	Output      json.RawMessage `json:"output,omitempty"`
	// ReadOnly is the server's own word (readOnlyHint) that the tool changes nothing.
	ReadOnly bool `json:"read_only,omitempty"`
}

// Listing is what a server says of itself: its title, and its tools.
type Listing struct {
	Title string
	Tools []Tool
}

// Result is what a tool call returned.
type Result struct {
	Text string
	// Structured is its structuredContent, when it has any.
	Structured json.RawMessage
	IsError    bool
}

// StatusError is a server's refusal of a request: 401 and 403 are the ones about who is asking.
type StatusError struct {
	Code      int
	Challenge []string // its WWW-Authenticate headers
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("the MCP server answered %d %s", e.Code, http.StatusText(e.Code))
}

// Unauthorized returns the 401 or 403 behind err, if that is what it is.
func Unauthorized(err error) (*StatusError, bool) {
	var se *StatusError
	ok := errors.As(err, &se)
	return se, ok
}

// Client calls MCP servers through HTTP.
type Client struct {
	HTTP *http.Client
}

// NewClient returns a client that connects only to public addresses, unless private is set: an org names
// the servers, so this server must not be a way into the network it runs in.
func NewClient(private bool) *Client {
	d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	if !private {
		// Checked on the address dialed, after DNS, so a name cannot point inside.
		d.Control = func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			if ip, err := netip.ParseAddr(host); err != nil || !public(ip) {
				return fmt.Errorf("%s is a private address (CONTEXT_DROP_MCP_PRIVATE=1 on the server allows them)", host)
			}
			return nil
		}
	}
	return &Client{HTTP: &http.Client{Timeout: callTimeout, Transport: &http.Transport{
		DialContext: d.DialContext, ForceAttemptHTTP2: true, TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConnsPerHost: 4, IdleConnTimeout: 90 * time.Second,
	}}}
}

var (
	cgnat = netip.MustParsePrefix("100.64.0.0/10") // shared address space, tailnets among it
	// Prefixes that carry an IPv4 address inside, which would get around the checks on it.
	nat64 = netip.MustParsePrefix("64:ff9b::/96")
	sixTo = netip.MustParsePrefix("2002::/16")
	zero8 = netip.MustParsePrefix("0.0.0.0/8")
)

func public(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, p := range []netip.Prefix{cgnat, nat64, sixTo, zero8} {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// publicURL reports whether at's host has only public addresses.
func publicURL(ctx context.Context, at string) bool {
	u, err := url.Parse(at)
	if err != nil {
		return false
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", u.Hostname())
	return err == nil && len(ips) > 0 && !slices.ContainsFunc(ips, func(ip netip.Addr) bool { return !public(ip) })
}

// CheckURL reports why endpoint cannot be a remote MCP server's URL. A plain http one is allowed only on
// this machine, since calls carry a credential.
func CheckURL(endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return errors.New("give the server's URL, such as https://mcp.example.com/mcp")
	}
	h := u.Hostname()
	ip, _ := netip.ParseAddr(h)
	if u.Scheme == "https" || (u.Scheme == "http" && (h == "localhost" || ip.IsLoopback())) {
		return nil
	}
	return errors.New("the server's URL must start with https://")
}

// refusal adds auth to the requests of one session, only those to its own host, and keeps the server's
// refusal, which the protocol library reports as text.
type refusal struct {
	next http.RoundTripper
	host string
	auth Auth
}

func (t *refusal) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.auth.Header != "" && r.URL.Host == t.host {
		r = r.Clone(r.Context())
		r.Header.Set(t.auth.Header, t.auth.Value)
	}
	res, err := t.next.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		se := &StatusError{Code: res.StatusCode, Challenge: res.Header.Values("WWW-Authenticate")}
		_ = res.Body.Close()
		return nil, se
	}
	res.Body = http.MaxBytesReader(nil, res.Body, maxBody)
	return res, nil
}

// session opens a session with the server at endpoint and runs fn in it.
func (c *Client) session(ctx context.Context, endpoint string, auth Auth, fn func(context.Context, *mcp.ClientSession) error) error {
	if err := CheckURL(endpoint); err != nil {
		return err
	}
	u, _ := url.Parse(endpoint)
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	hc := *c.HTTP
	next := hc.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	hc.Transport = &refusal{next: next, host: u.Host, auth: auth}
	// No capabilities: a server that asks this client for input, or to run a model, is told it cannot.
	cl := mcp.NewClient(&mcp.Implementation{Name: "context-drop", Version: "1.0.0"}, &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}})
	cs, err := cl.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: &hc, MaxRetries: -1, DisableStandaloneSSE: true}, nil)
	if err != nil {
		return err
	}
	defer cs.Close()
	return fn(ctx, cs)
}

// List returns the tools of the server at endpoint, every page of them.
func (c *Client) List(ctx context.Context, endpoint string, auth Auth) (Listing, error) {
	var out Listing
	err := c.session(ctx, endpoint, auth, func(ctx context.Context, cs *mcp.ClientSession) error {
		if in := cs.InitializeResult(); in != nil && in.ServerInfo != nil {
			out.Title = in.ServerInfo.Title
		}
		for t, err := range cs.Tools(ctx, nil) {
			if err != nil {
				return err
			}
			if len(out.Tools) == maxTools {
				return fmt.Errorf("the MCP server has more than %d tools", maxTools)
			}
			tool := Tool{Name: t.Name, Title: t.Title, Description: strings.TrimSpace(t.Description), Input: raw(t.InputSchema), Output: raw(t.OutputSchema)}
			if a := t.Annotations; a != nil {
				tool.ReadOnly = a.ReadOnlyHint
				if tool.Title == "" {
					tool.Title = a.Title
				}
			}
			out.Tools = append(out.Tools, tool)
		}
		return nil
	})
	return out, err
}

// Call runs one tool. A tool that failed is a Result with IsError, not an error.
func (c *Client) Call(ctx context.Context, endpoint string, auth Auth, tool string, args json.RawMessage) (Result, error) {
	var out Result
	err := c.session(ctx, endpoint, auth, func(ctx context.Context, cs *mcp.ClientSession) error {
		if len(args) == 0 {
			args = json.RawMessage("{}")
		}
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			return err
		}
		if res.NeedsInput() {
			return errors.New("the tool asks for more input from a person, which Context Drop cannot give it")
		}
		out = Result{Text: text(res.Content), Structured: raw(res.StructuredContent), IsError: res.IsError}
		if out.Text == "" && len(out.Structured) > 0 {
			out.Text = indent(out.Structured)
		}
		return nil
	})
	return out, err
}

func text(blocks []mcp.Content) string {
	var parts []string
	for _, b := range blocks {
		switch b := b.(type) {
		case *mcp.TextContent:
			parts = append(parts, b.Text)
		case *mcp.ImageContent:
			parts = append(parts, fmt.Sprintf("[image: %s, %d bytes]", b.MIMEType, len(b.Data)))
		case *mcp.AudioContent:
			parts = append(parts, fmt.Sprintf("[audio: %s, %d bytes]", b.MIMEType, len(b.Data)))
		case *mcp.ResourceLink:
			parts = append(parts, b.URI)
		case *mcp.EmbeddedResource:
			if b.Resource == nil {
				continue
			}
			if b.Resource.Text != "" {
				parts = append(parts, b.Resource.Text)
			} else {
				parts = append(parts, b.Resource.URI)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func raw(v any) json.RawMessage {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil || string(b) == "null" {
		return nil
	}
	return b
}

func indent(b json.RawMessage) string {
	var v any
	if json.Unmarshal(b, &v) != nil {
		return string(b)
	}
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return string(b)
	}
	return string(out)
}
