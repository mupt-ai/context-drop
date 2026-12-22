package orgserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/mcpremote"
	"contextdrop.dev/context-drop/internal/mods"
	"contextdrop.dev/context-drop/internal/pool"
)

// An org adds a remote MCP server by its URL, as it adds an extension, and it is one from then on: the
// server's tools are tools hires are granted, methods mods call and commands people run. Every call goes
// out from here, so nothing that calls a tool ever holds the server's credential.

const (
	// mcpFresh is how long a server's list of tools is used before it is asked again.
	mcpFresh = time.Hour
	mcpRetry = 10 * time.Minute
	// mcpSignInSoon is how long before a token ends it is refreshed.
	mcpSignInSoon = 2 * time.Minute
	// mcpText is what a tool's result may take of an agent's context.
	mcpText = 24_000
	// mcpShared begins the console's name for a server that has the name of another extension.
	mcpShared = "mcp:"
)

func (s *Server) mcp() *mcpremote.Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.MCP == nil {
		s.MCP = mcpremote.NewClient(false)
	}
	return s.MCP
}

// mcpBinding is one org's MCP server in the registry, as it was when it was last read.
type mcpBinding struct {
	s        *Server
	row      mcpRow
	raw      []mcpremote.Tool
	tools    []mcpTool
	manifest extensionapi.Manifest
}

var _ extensionapi.Binding = (*mcpBinding)(nil)

func (s *Server) newMCPBinding(row mcpRow, raw []mcpremote.Tool) *mcpBinding {
	tools := mcpTools(row.Name, raw, s.toolsTaken(row.Org))
	return &mcpBinding{s: s, row: row, raw: raw, tools: tools,
		manifest: mcpManifest(row.Name, row.Title, tools, row.Machines, row.AuthKind == mcpOAuth)}
}

// toolsTaken are the names of the tools the org's other extensions have, which an MCP server's never take.
func (s *Server) toolsTaken(org string) map[string]bool {
	out := map[string]bool{}
	for _, b := range s.registry().All(org) {
		if _, ok := b.(*mcpBinding); ok {
			continue
		}
		for _, t := range b.Manifest().Tools {
			out[t.Name] = true
		}
	}
	return out
}

func (b *mcpBinding) Manifest() extensionapi.Manifest   { return b.manifest }
func (b *mcpBinding) Remote() bool                      { return true }
func (b *mcpBinding) URL() string                       { return b.row.URL }
func (b *mcpBinding) InProcess() extensionapi.Extension { return nil }
func (b *mcpBinding) Owns(string) bool                  { return false }
func (b *mcpBinding) unsupported(what string) *pool.Error {
	return pool.Errorf("unsupported", "%s is an MCP server, which has no %s", b.row.Title, what)
}

func (b *mcpBinding) Send(context.Context, extensionapi.Caller, string, string, string, string) (extensionapi.SendResult, *extensionapi.Error) {
	return extensionapi.SendResult{}, b.unsupported("messages")
}

func (b *mcpBinding) SetupForm(context.Context, string, string, map[string]string) error {
	return b.unsupported("setup form")
}
func (b *mcpBinding) SetIcon(context.Context, string, string, []byte) error {
	return b.unsupported("icon")
}
func (b *mcpBinding) SetAgentIcon(context.Context, string, string, string, []byte) error {
	return b.unsupported("icon")
}
func (b *mcpBinding) ForwardWebhook(http.ResponseWriter, *http.Request, string, string) bool {
	return false
}

func (b *mcpBinding) Summary(context.Context, string) (extensionapi.Summary, bool) {
	sum := extensionapi.Summary{Name: b.id(), Title: b.row.Title, Connected: b.row.Connected, Detail: b.row.Problem,
		Connect: b.row.AuthKind == mcpOAuth, Server: &extensionapi.ServerSummary{URL: b.row.URL, Tools: len(b.tools), Machines: b.row.Machines}}
	if b.shared() && !strings.Contains(strings.ToLower(sum.Title), "mcp") {
		sum.Title += " MCP"
	}
	if b.row.Connected {
		sum.Detail, sum.Since = "", time.UnixMilli(b.row.ConnectedAt)
		if b.row.ConnectedBy != "" {
			sum.By = b.row.ConnectedBy
			sum.Facts = []extensionapi.Fact{{Label: "As", Value: b.row.ConnectedBy}}
		}
	}
	return sum, true
}

// shared reports whether another extension has the server's name.
func (b *mcpBinding) shared() bool {
	_, ok := b.s.registry().Get("", b.row.Name)
	return ok
}

// id is what the console calls the server by, where every connection has a name of its own.
func (b *mcpBinding) id() string {
	if b.shared() {
		return mcpShared + b.row.Name
	}
	return b.row.Name
}

// connection finds the org's extension or MCP server the console calls id, and what the console calls it.
func (s *Server) connection(org, id string) (extensionapi.Binding, string, bool) {
	var b extensionapi.Binding
	var ok bool
	if name, is := strings.CutPrefix(id, mcpShared); is {
		b, ok = s.registry().Server(org, name)
	} else {
		b, ok = s.registry().Get(org, id)
	}
	if !ok {
		return nil, "", false
	}
	return b, connectionID(b), true
}

func connectionID(b extensionapi.Binding) string {
	if m, ok := b.(*mcpBinding); ok {
		return m.id()
	}
	return b.Manifest().Name
}

// ── calls ────────────────────────────────────────────────────────────────────

// call runs one of the server's tools for c, and puts it in the org's activity log.
func (b *mcpBinding) call(ctx context.Context, c extensionapi.Caller, t mcpTool, args json.RawMessage) (mcpremote.Result, error) {
	if !b.row.Connected {
		return mcpremote.Result{}, pool.Errorf("unavailable", "%s is not connected; an owner of the org connects it in the console", b.row.Title)
	}
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	actor := c.Machine
	if c.Mod != "" {
		actor = "mod " + c.Mod
	}
	detail := t.Name
	if c.Requester != "" {
		detail += " for " + b.s.store.nameOf(c.Requester)
	}
	if err := b.s.store.Record(b.row.Org, Event{Event: evToolCalled, Actor: actor, Target: b.row.Title, Detail: detail}); err != nil {
		b.s.log.Warn("activity log", "org", b.row.Org, "event", evToolCalled, "err", err)
	}
	var res mcpremote.Result
	err := b.s.asMCP(ctx, b.row, func(auth mcpremote.Auth) (err error) {
		res, err = b.s.mcp().Call(ctx, b.row.URL, auth, t.Name, args)
		return err
	})
	if err != nil {
		return res, fmt.Errorf("%s: %w", b.row.Title, err)
	}
	return res, nil
}

func (b *mcpBinding) tool(is func(mcpTool) bool) (mcpTool, bool) {
	if i := slices.IndexFunc(b.tools, is); i >= 0 {
		return b.tools[i], true
	}
	return mcpTool{}, false
}

// CallTool runs a tool for an agent, which is given as much of the result as fits.
func (b *mcpBinding) CallTool(ctx context.Context, c extensionapi.Caller, name string, args json.RawMessage) (string, error) {
	t, ok := b.tool(func(t mcpTool) bool { return t.as == name })
	if !ok {
		return "", pool.Errorf("not_found", "%s has no tool %s", b.row.Title, name)
	}
	res, err := b.call(ctx, c, t, args)
	if err != nil {
		return "", err
	}
	text := res.Text
	if len(text) > mcpText {
		cut := mcpText
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + fmt.Sprintf("\n… (%d more bytes cut; ask for less at once)", len(res.Text)-cut)
	}
	if res.IsError {
		return "", errors.New(text)
	}
	return text, nil
}

// CallMethod runs a tool for a mod, by the server's own name for it, and gives it the whole result.
func (b *mcpBinding) CallMethod(w http.ResponseWriter, r *http.Request, c extensionapi.Caller, method string) bool {
	t, ok := b.tool(func(t mcpTool) bool { return t.Name == method })
	if !ok {
		return false
	}
	if !extensionapi.Allowed(w, c, t.capability(b.row.Name)) {
		return true
	}
	args, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "could not read the request")
		return true
	}
	res, err := b.call(r.Context(), c, t, args)
	var perr *pool.Error
	switch {
	case errors.As(err, &perr):
		writeError(w, extensionapi.StatusFor(perr), perr.Code, perr.Message)
	case err != nil:
		writeError(w, http.StatusBadGateway, "failed", err.Error())
	case res.IsError:
		writeError(w, http.StatusUnprocessableEntity, "tool", res.Text)
	default:
		writeJSON(w, http.StatusOK, resultJSON(res))
	}
	return true
}

func (b *mcpBinding) RunCommand(ctx context.Context, req extensionapi.CommandRequest) (extensionapi.CommandResponse, error) {
	t, ok := b.tool(func(t mcpTool) bool { return slices.Equal(t.command, req.Command) })
	if !ok {
		return extensionapi.CommandResponse{}, pool.Errorf("not_found", "%s has no command %q", b.row.Name, strings.Join(req.Command, " "))
	}
	args, err := t.mcpInput(req.Args, req.Flags)
	if err != nil {
		return extensionapi.CommandResponse{}, err
	}
	res, err := b.call(ctx, req.Caller, t, args)
	if err != nil {
		return extensionapi.CommandResponse{}, err
	}
	if res.IsError {
		return extensionapi.CommandResponse{}, errors.New(res.Text)
	}
	step := extensionapi.CommandStep{Kind: extensionapi.StepText, Text: res.Text}
	if as, _ := req.Flags["json"].(bool); as {
		step = extensionapi.CommandStep{Kind: extensionapi.StepJSON, JSON: resultJSON(res)}
	}
	return extensionapi.CommandResponse{Steps: []extensionapi.CommandStep{step}, Done: true}, nil
}

// resultJSON is a result as JSON: its structured content, or its text, as the JSON it is or a string.
func resultJSON(res mcpremote.Result) json.RawMessage {
	if len(res.Structured) > 0 {
		return res.Structured
	}
	if json.Valid([]byte(res.Text)) {
		return json.RawMessage(res.Text)
	}
	b, _ := json.Marshal(res.Text)
	return b
}

// mayCall reports whether c may call b directly, and answers the request when not. A mod is held to its
// capabilities instead. A hire's credential never may: its calls go through the server, which checks them
// against what the hire was given.
func mayCall(w http.ResponseWriter, b extensionapi.Binding, c caller) bool {
	m, ok := b.(*mcpBinding)
	if !ok || c.mod != nil {
		return true
	}
	if c.host != "" || pool.IsAgentMachine(c.machine) {
		writeError(w, http.StatusForbidden, "forbidden", "a hire calls "+m.row.Title+" with the tools it was given")
		return false
	}
	if !m.row.Machines {
		writeError(w, http.StatusForbidden, "forbidden", m.row.Title+" is not open to the org's machines; an owner opens it with `cdrop extension edit "+m.row.Name+" --machines`")
		return false
	}
	return true
}

// ── signing in ───────────────────────────────────────────────────────────────

// asMCP runs fn with the server's credential. Refused, it runs fn once more with a refreshed token, since
// a refused call did nothing; refused again, the server is no longer connected.
func (s *Server) asMCP(ctx context.Context, row mcpRow, fn func(mcpremote.Auth) error) error {
	auth, token, err := s.mcpAuthFor(ctx, row, "")
	if err != nil {
		return err
	}
	err = fn(auth)
	se, refused := mcpremote.Unauthorized(err)
	if !refused {
		return err
	}
	if se.Code == http.StatusForbidden {
		return s.moreScope(ctx, row, se)
	}
	if row.AuthKind == mcpOAuth {
		if auth, token, err = s.mcpAuthFor(ctx, row, token); err != nil {
			return err
		}
		if err = fn(auth); err == nil {
			return nil
		}
		if se, refused = mcpremote.Unauthorized(err); !refused {
			return err
		}
		if se.Code == http.StatusForbidden {
			return s.moreScope(ctx, row, se)
		}
	}
	lost := "The server no longer takes its key"
	if row.AuthKind == mcpOAuth {
		lost = "Signed out"
	}
	s.log.Info("mcp server disconnected", "org", row.Org, "server", row.Name, "why", se)
	if err := s.changeMCP(ctx, row.Org, row.Name, func(m *mcpRow, a *mcpAuth) (*[]mcpremote.Tool, error) {
		if a.Token.Access == token { // nobody signed in again meanwhile
			m.Connected, m.Problem = false, lost
		}
		return nil, nil
	}); err != nil {
		s.log.Warn("mcp server not marked", "org", row.Org, "server", row.Name, "err", err)
	}
	return pool.Errorf("unavailable", "the server refused its credential; an owner of the org connects it again")
}

// moreScope keeps the scopes a refused call asked for, so connecting it again asks for them too.
func (s *Server) moreScope(ctx context.Context, row mcpRow, se *mcpremote.StatusError) error {
	scopes := se.Scopes()
	if row.AuthKind != mcpOAuth || len(scopes) == 0 {
		return pool.Errorf("forbidden", "the server does not let this connection do that")
	}
	if err := s.changeMCP(ctx, row.Org, row.Name, func(_ *mcpRow, a *mcpAuth) (*[]mcpremote.Tool, error) {
		a.OAuth.Scopes = append(a.OAuth.Scopes, scopes...)
		slices.Sort(a.OAuth.Scopes)
		a.OAuth.Scopes = slices.Compact(a.OAuth.Scopes)
		return nil, nil
	}); err != nil {
		return err
	}
	return pool.Errorf("forbidden", "the connection was not given %s; an owner of the org connects it again to give it", strings.Join(scopes, ", "))
}

// mcpAuthFor returns the server's credential, refreshing a token that is about to end or is stale, one
// the server just refused. The refresh holds the row, so two servers never spend one refresh token.
func (s *Server) mcpAuthFor(ctx context.Context, row mcpRow, stale string) (auth mcpremote.Auth, token string, err error) {
	a, err := s.store.unsealMCP(row)
	if err != nil {
		return auth, "", err
	}
	if row.AuthKind != mcpOAuth {
		return a.Header, "", nil
	}
	good := func(t mcpremote.Token) bool {
		return t.Access != stale && (t.Expiry.IsZero() || time.Until(t.Expiry) > mcpSignInSoon)
	}
	if good(a.Token) {
		return mcpremote.Bearer(a.Token.Access), a.Token.Access, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var ended bool
	err = s.changeMCP(ctx, row.Org, row.Name, func(m *mcpRow, a *mcpAuth) (*[]mcpremote.Tool, error) {
		if !good(a.Token) { // another server did not refresh it meanwhile
			next, err := s.mcp().Refresh(ctx, a.OAuth, a.Token)
			switch {
			case errors.Is(err, mcpremote.ErrSignInAgain) && stale == "" && time.Until(a.Token.Expiry) > 0:
				// It cannot be refreshed, but has not ended.
			case errors.Is(err, mcpremote.ErrSignInAgain):
				m.Connected, m.Problem, ended = false, "Signed out", true
				return nil, nil
			case err != nil:
				return nil, err
			default:
				a.Token = next
			}
		}
		token = a.Token.Access
		return nil, nil
	})
	if err != nil {
		return auth, "", err
	}
	if ended {
		return auth, "", pool.Errorf("unavailable", "the sign-in has ended; an owner of the org connects it again")
	}
	return mcpremote.Bearer(token), token, nil
}

// changeMCP changes a server's row and takes the change into this server's registry.
func (s *Server) changeMCP(ctx context.Context, org, name string, fn func(*mcpRow, *mcpAuth) (*[]mcpremote.Tool, error)) error {
	if err := s.store.ChangeMCP(ctx, org, name, fn); err != nil {
		return err
	}
	s.syncOrgExtensions(org)
	return nil
}

type mcpOriginKey struct{}

// mcpCallback is where an authorization server sends people back to, which every server's sign-in shares.
func (s *Server) mcpCallback(ctx context.Context) string {
	base := (host{s: s}).PublicURL()
	if base == "" {
		base, _ = ctx.Value(mcpOriginKey{}).(string)
	}
	return strings.TrimRight(base, "/") + "/ext/oauth/mcp"
}

const mcpClientPath = "/oauth/mcp-client.json"

// mcpClientID is the address of this server's client metadata document, which is its client ID at
// authorization servers that take one. Empty where they could not fetch it.
func (s *Server) mcpClientID() string {
	base := strings.TrimRight((host{s: s}).PublicURL(), "/")
	if s.Tailnet || !strings.HasPrefix(base, "https://") {
		return ""
	}
	return base + mcpClientPath
}

func (s *Server) handleMCPClient(w http.ResponseWriter, r *http.Request) {
	id := s.mcpClientID()
	if id == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=3600")
	writeJSON(w, http.StatusOK, map[string]any{"client_id": id, "client_name": "Context Drop", "client_uri": strings.TrimSuffix(id, mcpClientPath),
		"redirect_uris": []string{s.mcpCallback(r.Context())}, "grant_types": []string{"authorization_code", "refresh_token"},
		"response_types": []string{"code"}, "token_endpoint_auth_method": "none", "application_type": "web"})
}

// signIn starts an owner's sign-in and returns where they approve it.
func (b *mcpBinding) signIn(ctx context.Context, state string) (string, error) {
	in := mcpremote.SignIn{Endpoint: b.row.URL, Redirect: b.s.mcpCallback(ctx), Metadata: b.s.mcpClientID()}
	// Asked with no credential, the server says where to sign in and for what.
	if _, err := b.s.mcp().List(ctx, b.row.URL, mcpremote.Auth{}); err != nil {
		if se, ok := mcpremote.Unauthorized(err); ok {
			in.Challenge = se.Challenge
		}
	}
	a, err := b.s.store.unsealMCP(b.row)
	if err != nil {
		return "", err
	}
	in.Last = a.OAuth
	if a.Pending.ClientID != "" && in.Last.ClientID == "" {
		in.Last = a.Pending // one registered for a sign-in nobody finished
	}
	o, err := b.s.mcp().StartOAuth(ctx, in)
	if err != nil {
		return "", err
	}
	if err := b.s.changeMCP(ctx, b.row.Org, b.row.Name, func(_ *mcpRow, a *mcpAuth) (*[]mcpremote.Tool, error) {
		a.Pending = o
		return nil, nil
	}); err != nil {
		return "", err
	}
	return o.Link(state, b.s.store.derive("mcp-pkce", state)), nil
}

func (b *mcpBinding) ConnectURL(ctx context.Context, _, state string) (string, bool) {
	link, err := b.signIn(ctx, state)
	return link, err == nil
}

func (b *mcpBinding) FinishConnect(r *http.Request, org, by, code, state string) error {
	ctx := r.Context()
	a, err := b.s.store.unsealMCP(b.row)
	if err != nil {
		return err
	}
	if a.Pending.ClientID == "" {
		return errors.New("no sign-in was started")
	}
	tok, err := b.s.mcp().Finish(ctx, a.Pending, code, b.s.store.derive("mcp-pkce", state), r.URL.Query().Get("iss"))
	if err != nil {
		return err
	}
	if err := b.s.changeMCP(ctx, org, b.row.Name, func(m *mcpRow, now *mcpAuth) (*[]mcpremote.Tool, error) {
		now.OAuth, now.Token, now.Pending = a.Pending, tok, mcpremote.OAuth{}
		m.Connected, m.Problem, m.ConnectedBy, m.ConnectedAt = true, "", by, time.Now().UnixMilli()
		return nil, nil
	}); err != nil {
		return err
	}
	return b.s.relistMCP(ctx, org, b.row.Name)
}

// Disconnect removes the server from the org: there is nothing to it but its connection.
func (b *mcpBinding) Disconnect(ctx context.Context, org string) (bool, error) {
	if err := b.s.dropGrants(ctx, org, b.names()); err != nil {
		return false, err
	}
	if a, err := b.s.store.unsealMCP(b.row); err == nil && a.Token.Access != "" {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		if err := b.s.mcp().RevokeToken(ctx, a.OAuth, a.Token); err != nil {
			b.s.log.Warn("mcp token not revoked", "org", org, "server", b.row.Name, "err", err)
		}
		cancel()
	}
	if err := b.s.store.DeleteMCP(org, b.row.Name); err != nil {
		return false, err
	}
	b.s.registry().UnregisterServer(org, b.row.Name)
	return true, nil
}

func (b *mcpBinding) names() []string {
	out := make([]string, len(b.tools))
	for i, t := range b.tools {
		out[i] = t.as
	}
	return out
}

// ── the list of tools ────────────────────────────────────────────────────────

// relistMCP asks a server for its tools again.
func (s *Server) relistMCP(ctx context.Context, org, name string) error {
	at, ok := s.registry().Server(org, name)
	if !ok {
		return pool.Errorf("not_found", "%s has no MCP server named %q", org, name)
	}
	b := at.(*mcpBinding)
	if b.row.AuthKind == mcpOAuth && !b.row.Connected {
		return pool.Errorf("unavailable", "%s is not connected", b.row.Title)
	}
	var list mcpremote.Listing
	if err := s.asMCP(ctx, b.row, func(auth mcpremote.Auth) (err error) {
		list, err = s.mcp().List(ctx, b.row.URL, auth)
		return err
	}); err != nil {
		return err
	}
	// A hire is given a tool by its name, for what it was then. One that is gone, new under a name some
	// other tool had, or that used to change nothing and now may, is taken back before the list is used.
	now := map[string]mcpTool{}
	for _, t := range mcpTools(name, list.Tools, s.toolsTaken(org)) {
		now[t.as] = t
	}
	var lost []string
	for _, t := range b.tools {
		if n, ok := now[t.as]; !ok || n.Name != t.Name || (t.ReadOnly && !n.ReadOnly) {
			lost = append(lost, t.as)
		}
		delete(now, t.as)
	}
	lost = slices.AppendSeq(lost, maps.Keys(now))
	if err := s.dropGrants(ctx, org, lost); err != nil {
		return err
	}
	return s.changeMCP(ctx, org, name, func(m *mcpRow, _ *mcpAuth) (*[]mcpremote.Tool, error) {
		if m.URL != b.row.URL {
			return nil, errors.New("the server was replaced meanwhile")
		}
		m.ListedAt = time.Now().UnixMilli()
		if m.AuthKind != mcpOAuth && !m.Connected {
			m.Connected, m.Problem = true, ""
		}
		return &list.Tools, nil
	})
}

// toolGranter is the extension whose agents are given tools by name.
type toolGranter interface {
	DropTools(ctx context.Context, org string, tools []string) error
}

func (s *Server) dropGrants(ctx context.Context, org string, tools []string) error {
	if len(tools) == 0 {
		return nil
	}
	for _, e := range s.Extensions {
		if g, ok := e.(toolGranter); ok {
			if err := g.DropTools(ctx, org, tools); err != nil {
				return err
			}
		}
	}
	return nil
}

// syncMCP takes an org's MCP servers into the registry as the database has them, and has lists that are
// old asked for again without waiting on them.
func (s *Server) syncMCP(org string) {
	rows, err := s.store.MCPServers(org)
	if err != nil {
		s.log.Warn("load mcp servers", "org", org, "err", err)
		return
	}
	reg := s.registry()
	keep := map[string]bool{}
	for _, row := range rows {
		keep[row.Name] = true
		var was *mcpBinding
		if at, ok := reg.Server(org, row.Name); ok {
			was = at.(*mcpBinding)
		}
		if was == nil || was.row != row {
			var raw []mcpremote.Tool
			if was != nil && was.row.ToolsHash == row.ToolsHash {
				raw = was.raw
			} else if raw, row.ToolsHash, err = s.store.MCPTools(org, row.Name); err != nil {
				s.log.Warn("load mcp tools", "org", org, "server", row.Name, "err", err)
				continue
			}
			if err := reg.RegisterServer(org, s.newMCPBinding(row, raw)); err != nil {
				s.log.Warn("mcp server is off", "org", org, "server", row.Name, "err", err)
				reg.UnregisterServer(org, row.Name)
				continue
			}
		}
		if (row.Connected || row.AuthKind != mcpOAuth) && time.Since(time.UnixMilli(row.ListedAt)) > mcpFresh {
			s.relistSoon(org, row.Name)
		}
	}
	for _, b := range reg.Servers(org) {
		if name := b.Manifest().Name; !keep[name] {
			reg.UnregisterServer(org, name)
		}
	}
}

func (s *Server) relistSoon(org, name string) {
	k := key{org, name}
	s.mu.Lock()
	if time.Since(s.mcpAsked[k]) < mcpRetry {
		s.mu.Unlock()
		return
	}
	if s.mcpAsked == nil {
		s.mcpAsked = map[key]time.Time{}
	}
	maps.DeleteFunc(s.mcpAsked, func(_ key, at time.Time) bool { return time.Since(at) >= mcpRetry })
	s.mcpAsked[k] = time.Now()
	s.mu.Unlock()
	base, release, ok := s.acquireBG()
	if !ok {
		return
	}
	go func() {
		defer release()
		ctx, cancel := context.WithTimeout(base, time.Minute)
		defer cancel()
		if err := s.relistMCP(ctx, org, name); err != nil {
			s.log.Warn("mcp tools not listed again", "org", org, "server", name, "err", err)
		}
	}()
}

// ── adding and changing ──────────────────────────────────────────────────────

// mcpAdd is what an owner gives to add an MCP server.
type mcpAdd struct {
	URL          string `json:"url"`
	Name         string `json:"name,omitempty"`
	Header       string `json:"header,omitempty"`
	ClientID     string `json:"client_id,omitempty"`
	ClientSecret string `json:"client_secret,omitempty"`
	Machines     bool   `json:"machines,omitempty"`
}

// onlyMCP reports whether anything given says the URL is an MCP server's.
func (in mcpAdd) onlyMCP() bool {
	return in.Name != "" || in.Header != "" || in.ClientID != "" || in.Machines
}

type newMCP struct {
	row   mcpRow
	auth  mcpAuth
	tools []mcpremote.Tool
}

// Codes that say what to add a server again with.
const (
	needsKey  = "needs_key"
	needsName = "needs_name"
)

// errNotMCP means nothing at the URL answered as an MCP server.
var errNotMCP = errors.New("not an MCP server")

// tryMCP asks the server at in.URL for its tools and returns it ready to add. One that has people sign in
// is added first and connected after.
func (s *Server) tryMCP(ctx context.Context, org, by string, in mcpAdd) (newMCP, error) {
	bad := func(format string, args ...any) (newMCP, error) {
		return newMCP{}, pool.Errorf("bad_request", format, args...)
	}
	named := func(format string, args ...any) (newMCP, error) {
		return newMCP{}, pool.Errorf(needsName, format, args...)
	}
	in.URL = strings.TrimSpace(in.URL)
	if err := mcpremote.CheckURL(in.URL); err != nil {
		return bad("%s", err)
	}
	name := in.Name
	if name == "" {
		name = mcpName(in.URL)
	}
	if !extensionapi.ValidExtensionName(name) {
		return named("give the server a name of lowercase letters, digits and dashes, starting with a letter")
	}
	if slices.Contains(mods.Reserved, name) || extensionapi.CoreName(name) || slices.Contains(mcpNamePrefixes, name) || slices.Contains(mods.CoreCapabilities, name) {
		return named("the name %s is reserved; choose another", name)
	}
	s.syncOrgExtensions(org)
	reg := s.registry()
	for _, b := range reg.Servers(org) {
		other := b.Manifest().Name
		if other == name {
			return named("%s has an MCP server named %s already, at %s; remove it first or choose another name", org, name, b.URL())
		}
		// a_b_c would be both tool c of a-b and tool b_c of a.
		if x, y := snake(other)+"_", snake(name)+"_"; strings.HasPrefix(x, y) || strings.HasPrefix(y, x) {
			return named("the name %s is too close to %s; choose another", name, other)
		}
	}
	if _, global := reg.Get("", name); !global && len(reg.Named(org, name)) > 0 {
		return named("%s has an extension named %s already; choose another name", org, name)
	}

	now := time.Now().UnixMilli()
	n := newMCP{row: mcpRow{Org: org, Name: name, URL: in.URL, Title: mcpTitle(name), AuthKind: mcpNone, Machines: in.Machines, AddedBy: by, AddedAt: now}}
	if in.Header != "" {
		h, v, ok := strings.Cut(in.Header, ":")
		h, v = strings.TrimSpace(h), strings.TrimSpace(v)
		if !ok || h == "" || v == "" || strings.ContainsAny(h+v, "\r\n") {
			return bad("give the key as a header with its value, such as Authorization: Bearer KEY")
		}
		n.row.AuthKind, n.auth.Header = mcpHeader, mcpremote.Auth{Header: h, Value: v}
	}
	if _, err := s.store.sealMCP(n.row, mcpAuth{Header: mcpremote.Bearer("x")}); err != nil && (in.Header != "" || in.ClientID != "") {
		return newMCP{}, err
	}
	list, err := s.mcp().List(ctx, in.URL, n.auth.Header)
	se, refused := mcpremote.Unauthorized(err)
	switch {
	case err == nil:
		n.tools, n.row.ListedAt, n.row.Connected, n.row.ConnectedAt = list.Tools, now, true, now
		return n, nil
	case refused && in.Header != "":
		return newMCP{}, pool.Errorf(needsKey, "the server refused that key (it answered %d)", se.Code)
	case refused && (in.ClientID != "" || s.mcp().SignsIn(ctx, in.URL, se.Challenge)):
		if _, err := s.store.sealMCP(n.row, mcpAuth{Header: mcpremote.Bearer("x")}); err != nil {
			return newMCP{}, err // nowhere to keep the sign-in
		}
		n.row.AuthKind = mcpOAuth
		if in.ClientID != "" {
			n.auth.OAuth = mcpremote.OAuth{ClientID: in.ClientID, ClientSecret: in.ClientSecret, Given: true}
		}
		return n, nil
	case refused:
		return newMCP{}, pool.Errorf(needsKey, "the server wants a key (it answered %d and does not say how to sign in)", se.Code)
	}
	return newMCP{}, fmt.Errorf("%w: %w", errNotMCP, err)
}

func mcpTitle(name string) string {
	parts := strings.Split(name, "-")
	for i, p := range parts {
		if p != "" {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, " ")
}

// putMCP adds a server tryMCP made ready, and returns what the CLI and the console are told of it.
func (s *Server) putMCP(r *http.Request, n newMCP) (AddedServer, error) {
	var names []string
	for _, t := range mcpTools(n.row.Name, n.tools, s.toolsTaken(n.row.Org)) {
		names = append(names, t.as)
	}
	// No hire has them yet, whatever it was given by the same names before.
	if err := s.dropGrants(r.Context(), n.row.Org, names); err != nil {
		return AddedServer{}, err
	}
	ok, err := s.store.AddMCP(n.row, n.auth, n.tools)
	if err != nil {
		return AddedServer{}, err
	}
	if !ok {
		return AddedServer{}, pool.Errorf("refused", "%s has an MCP server named %s already", n.row.Org, n.row.Name)
	}
	s.syncOrgExtensions(n.row.Org)
	at, ok := s.registry().Server(n.row.Org, n.row.Name)
	if !ok {
		return AddedServer{}, errors.New("the server was added but could not be loaded")
	}
	return s.added(r, at.(*mcpBinding)), nil
}

// AddedServer is an MCP server as adding, refreshing or editing it answers.
type AddedServer struct {
	Kind      string      `json:"kind"` // "mcp"
	ID        string      `json:"id"`
	Name      string      `json:"name"`
	Title     string      `json:"title"`
	URL       string      `json:"url"`
	Connected bool        `json:"connected"`
	Machines  bool        `json:"machines"`
	Tools     []AddedTool `json:"tools"`
	// ConnectURL is where an owner signs in, when that is left to do.
	ConnectURL string `json:"connect_url,omitempty"`
}

// AddedTool is one of its tools, by the name hires are given it by.
type AddedTool struct {
	Name     string `json:"name"`
	ReadOnly bool   `json:"read_only"`
}

func (s *Server) added(r *http.Request, b *mcpBinding) AddedServer {
	out := AddedServer{Kind: "mcp", ID: b.id(), Name: b.row.Name, Title: b.row.Title, URL: b.row.URL, Connected: b.row.Connected, Machines: b.row.Machines, Tools: []AddedTool{}}
	for _, t := range b.tools {
		out.Tools = append(out.Tools, AddedTool{Name: t.as, ReadOnly: t.ReadOnly})
	}
	if b.row.AuthKind == mcpOAuth && !b.row.Connected {
		out.ConnectURL = s.consoleOrigin(r) + "/?org=" + url.QueryEscape(b.row.Org) + "#connections/" + url.PathEscape(b.id())
	}
	return out
}
