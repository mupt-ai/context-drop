package orgserver

import (
	"bytes"
	"compress/gzip"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	contextdrop "contextdrop.dev/context-drop"
	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/mods"
	"contextdrop.dev/context-drop/internal/pool"
)

// The dashboard is a page over an org. On a server with sign-in (see login.go), people sign in and see
// the orgs they belong to. On one without, there are no accounts: `cdrop web` on a joined machine
// mints a one-time sign-in token from the machine's credential, and the browser trades it for a session
// cookie that speaks for that machine until it expires or the machine leaves.

//go:embed web/*
var webFiles embed.FS

const (
	webLoginTTL   = 2 * time.Minute
	webSessionTTL = 12 * time.Hour
	// webJoinTTL is how long the link `cdrop web` opens works on a server with sign-in.
	webJoinTTL = 10 * time.Minute
	webCookie  = "cd_web"
	// webHeader must be on every dashboard API call. A page on another site cannot set it without a CORS
	// preflight this server never answers, so a session cookie alone never acts for the person.
	webHeader = "X-Context-Drop"
)

const webSchema = `
CREATE TABLE IF NOT EXISTS web_tokens (
	hash TEXT PRIMARY KEY,
	kind TEXT NOT NULL,
	org TEXT NOT NULL,
	machine TEXT NOT NULL,
	cred_hash TEXT NOT NULL,
	expires BIGINT NOT NULL
)`

// webToken mints a token of kind ("login" or "session") that speaks for a machine until ttl passes. It
// is tied to the machine's credential, so it dies when the machine leaves, even if another machine
// later joins under the same name.
func (s *Store) webToken(kind, prefix, org, machine string, ttl time.Duration) (string, error) {
	tok := prefix + secret()
	res, err := s.db.Exec(`INSERT INTO web_tokens SELECT ?, ?, org, name, cred_hash, ? FROM machines WHERE org = ? AND name = ?`,
		hash(tok), kind, time.Now().Add(ttl).UnixMilli(), org, machine)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", fmt.Errorf("machine %s %w in org %s", machine, ErrNotFound, org)
	}
	return tok, nil
}

// takeLogin spends a one-time sign-in token.
func (s *Store) takeLogin(tok string) (org, machine string, ok bool) {
	var expires int64
	err := s.db.QueryRow(`DELETE FROM web_tokens WHERE hash = ? AND kind = 'login' RETURNING org, machine, expires`, hash(tok)).Scan(&org, &machine, &expires)
	return org, machine, err == nil && expires > time.Now().UnixMilli()
}

// webSession returns the machine a session speaks for, while that machine is still in its org.
func (s *Store) webSession(tok string) (org, machine string, ok bool) {
	if !strings.HasPrefix(tok, "cds_") {
		return "", "", false
	}
	err := s.db.QueryRow(`SELECT w.org, w.machine FROM web_tokens w JOIN machines m ON m.cred_hash = w.cred_hash
		WHERE w.hash = ? AND w.kind = 'session' AND w.expires > ?`, hash(tok), time.Now().UnixMilli()).Scan(&org, &machine)
	return org, machine, err == nil
}

// endWebSession ends a machine's session or a person's.
func (s *Store) endWebSession(tok string) error {
	for _, table := range []string{"web_tokens", "user_sessions"} {
		if _, err := s.db.Exec(`DELETE FROM `+table+` WHERE hash = ?`, hash(tok)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) registerWeb(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/{org}/web/login", s.authed(s.handleWebLogin))
	// The front page is the dashboard, except on the base host of a server whose dashboard has a host
	// of its own, where it is the home page.
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		if s.onConsole(r) {
			s.webFile("web/index.html", "text/html; charset=utf-8")(w, r)
			return
		}
		s.handleHome(w, r)
	})
	// One page serves every view; its script reads the address.
	for _, path := range []string{"/new", "/device", "/join/{code}"} {
		mux.HandleFunc("GET "+path, s.console(s.webFile("web/index.html", "text/html; charset=utf-8")))
	}
	// The files the pages use, on every host: the home page shares the dashboard's look.
	mux.HandleFunc("GET /app.js", s.webFile("web/app.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /mod-highlight.js", s.webFile("web/mod-highlight.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /app.css", s.webFile("web/app.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /chat.js", s.webFile("web/chat.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /chat.css", s.webFile("web/chat.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /select.js", s.webFile("web/select.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /select.css", s.webFile("web/select.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /avatar.js", s.webFile("web/avatar.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /avatar.css", s.webFile("web/avatar.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /hires.js", s.webFile("web/hires.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /hires.css", s.webFile("web/hires.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /billing.js", s.webFile("web/billing.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /keys.js", s.webFile("web/keys.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /billing.css", s.webFile("web/billing.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /home.js", s.webFile("web/home.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /home.css", s.webFile("web/home.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /mark.svg", handleWebAsset("web/mark.svg", "image/svg+xml"))
	mux.HandleFunc("GET /logos/{name}", handleWebLogo)
	mux.HandleFunc("GET /fonts/{name}", handleWebFont)
	mux.HandleFunc("GET /install.sh", handleInstallScript)
	mux.HandleFunc("GET /agents.md", s.handleAgentGuide)
	mux.HandleFunc("GET /api/me", s.webAPI(anyone, s.handleWebMe))
	mux.HandleFunc("POST /api/telemetry", s.webAPI(anyone, s.handleWebTelemetry))
	mux.HandleFunc("POST /api/session", s.webAPI(anyone, s.handleWebSession))
	mux.HandleFunc("DELETE /api/session", s.webAPI(signedIn, s.handleWebSignOut))
	mux.HandleFunc("GET /api/state", s.webAPI(signedIn, s.handleWebState))
	mux.HandleFunc("POST /api/read", s.webAPI(signedIn, s.handleWebRead))
	mux.HandleFunc("POST /api/invite", s.webAPI(signedIn, s.handleWebInvite))
	mux.HandleFunc("POST /api/orgs", s.webAPI(person, s.handleWebCreateOrg))
	mux.HandleFunc("POST /api/people/invite", s.webAPI(person, s.handleWebInvitePeople))
	mux.HandleFunc("DELETE /api/people/{id}", s.webAPI(person, s.handleWebRemovePerson))
	mux.HandleFunc("POST /api/people/{id}/role", s.webAPI(person, s.handleWebSetRole))
	mux.HandleFunc("POST /api/people/{id}/prefer", s.webAPI(person, s.handleWebPrefer))
	mux.HandleFunc("POST /api/leave", s.webAPI(person, s.handleWebLeave))
	mux.HandleFunc("DELETE /api/org", s.webAPI(person, s.handleWebDeleteOrg))
	mux.HandleFunc("DELETE /api/connections/{name}", s.webAPI(person, s.handleWebDisconnect))
	mux.HandleFunc("GET /api/join/{code}", s.webAPI(person, s.handleWebJoin))
	mux.HandleFunc("POST /api/join/{code}", s.webAPI(person, s.handleWebJoin))
	mux.HandleFunc("DELETE /api/invites/{id}", s.webAPI(person, s.handleWebRevokeInvite))
	mux.HandleFunc("DELETE /api/machines/{name}", s.webAPI(signedIn, s.handleWebRemoveMachine))
	mux.HandleFunc("GET /api/activity", s.webAPI(signedIn, s.handleWebActivity))
	mux.HandleFunc("GET /api/mods", s.webAPI(person, s.handleWebMods))
	mux.HandleFunc("GET /api/mods/{name}", s.webAPI(person, s.handleWebMod))
	mux.HandleFunc("PUT /api/mods/{name}", s.webAPI(person, s.handleWebEditMod))
	mux.HandleFunc("DELETE /api/mods/{name}", s.webAPI(person, s.handleWebRemoveMod))
	mux.HandleFunc("GET /api/chat", s.webAPI(signedIn, s.handleWebChat))
	mux.HandleFunc("GET /api/chat/messages", s.webAPI(signedIn, s.handleWebChatMessages))
	mux.HandleFunc("GET /api/chat/message", s.webAPI(signedIn, s.handleWebChatMessage))
	mux.HandleFunc("GET /api/chat/batch", s.webAPI(signedIn, s.handleWebChatBatch))
	mux.HandleFunc("GET /api/chat/search", s.webAPI(signedIn, s.handleWebChatSearch))
	s.registerPhotos(mux)
}

// onConsole reports whether a request is for a host the dashboard is on: its own host when it has
// one (and the one it had before, on a server that moved it), else any host.
func (s *Server) onConsole(r *http.Request) bool {
	return s.ConsoleURL == "" || sameHost(r, s.ConsoleURL) || s.onOldConsole(r)
}

// onOldConsole reports whether a request is for the host the dashboard was on before it moved.
func (s *Server) onOldConsole(r *http.Request) bool {
	return s.ConsoleURL != "" && s.OldConsoleURL != "" && sameHost(r, s.OldConsoleURL)
}

// sameHost reports whether a request came to origin's host.
func sameHost(r *http.Request, origin string) bool {
	u, err := url.Parse(origin)
	return err == nil && strings.EqualFold(r.Host, u.Host)
}

// console serves h only on the dashboard's host.
func (s *Server) console(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.onConsole(r) {
			http.NotFound(w, r)
			return
		}
		h(w, r)
	}
}

// consoleOrigin is where people open the dashboard, for the links the server hands out.
func (s *Server) consoleOrigin(r *http.Request) string {
	if s.ConsoleURL != "" {
		return s.ConsoleURL
	}
	return s.origin(r)
}

// handleHome serves the home page, with its links to this server's dashboard, its install command,
// which goes on to setup, and the prompt for a coding agent.
func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	page, err := webFiles.ReadFile("web/home.html")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	webHeaders(w)
	// The home page alone reaches past this server: it reads the repository's star count from GitHub.
	w.Header().Set("Content-Security-Policy", contentPolicy("https://api.github.com"))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = strings.NewReplacer("{{console}}", html.EscapeString(s.ConsoleURL),
		"{{install}}", html.EscapeString(installCommand(s.origin(r))+" -s setup"+serverFlag(s.origin(r))),
		"{{prompt}}", html.EscapeString(agentPrompt(s.origin(r)))).
		WriteString(w, string(page))
}

// agentPrompt is what a person says to their coding agent to have it set cdrop up: the steps are at the link.
func agentPrompt(origin string) string {
	return "Set up cdrop for me. Read " + origin + "/agents.md and follow it."
}

// serverFlag is the flag that names a server to setup, or nothing for the one it uses anyway.
func serverFlag(origin string) string {
	if origin == pool.DefaultServer {
		return ""
	}
	return " --server " + origin
}

// handleAgentGuide serves the steps a coding agent follows to set cdrop up, with this server's commands.
func (s *Server) handleAgentGuide(w http.ResponseWriter, r *http.Request) {
	guide, err := webFiles.ReadFile("web/agents.md")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/markdown; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	_, _ = strings.NewReplacer("{{install}}", installCommand(s.origin(r)), "{{server}}", serverFlag(s.origin(r))).
		WriteString(w, string(guide))
}

// installCommand installs the CLI from a server's own copy of the installer.
func installCommand(origin string) string {
	return "curl -fsSL " + origin + "/install.sh | bash"
}

// handleInstallScript serves the installer itself, not a redirect to it, so curl without -L works. It
// is cached briefly: a fix to it should reach people soon after a deploy.
func handleInstallScript(w http.ResponseWriter, _ *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "public, max-age=300")
	h.Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(contextdrop.InstallScript)
}

// webHeaders keep the dashboard to its own files and out of frames and caches: it shows transcripts.
func webHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", contentPolicy())
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
}

// contentPolicy keeps a page to this server's own files, and its requests to this server and the
// origins named.
func contentPolicy(connect ...string) string {
	return "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; connect-src " +
		strings.Join(append([]string{"'self'"}, connect...), " ") +
		"; img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
}

func (s *Server) webFile(name, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := webFiles.ReadFile(name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		webHeaders(w)
		if o := s.billingOrigin(); o != "" && name == "web/index.html" {
			// The console's billing page reads and changes the org's billing at the billing service.
			w.Header().Set("Content-Security-Policy", contentPolicy(o))
		}
		if name == "web/mod-highlight.js" {
			// Only the isolated TypeScript lexer needs WebAssembly, never the console page.
			w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'wasm-unsafe-eval'; frame-ancestors 'none'")
		}
		w.Header().Set("Content-Type", contentType)
		writeWebFile(w, r, name, data)
	}
}

// gzippedWebFiles holds each embedded file compressed, by name, once it has been asked for.
var gzippedWebFiles sync.Map

// writeWebFile sends an embedded dashboard file, compressed for a browser that takes gzip. The files
// hold nothing of anyone's, so compressing them gives nothing away.
func writeWebFile(w http.ResponseWriter, r *http.Request, name string, data []byte) {
	w.Header().Add("Vary", "Accept-Encoding")
	if !takesGzip(r) {
		_, _ = w.Write(data)
		return
	}
	packed, ok := gzippedWebFiles.Load(name)
	if !ok {
		var b bytes.Buffer
		z, _ := gzip.NewWriterLevel(&b, gzip.BestCompression) // fails only for a level there is not
		_, _ = z.Write(data)
		_ = z.Close()
		packed, _ = gzippedWebFiles.LoadOrStore(name, b.Bytes())
	}
	w.Header().Set("Content-Encoding", "gzip")
	_, _ = w.Write(packed.([]byte))
}

// takesGzip reports whether the request's Accept-Encoding names gzip without refusing it.
func takesGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		coding, params, _ := strings.Cut(part, ";")
		if strings.TrimSpace(coding) == "gzip" {
			q, err := strconv.ParseFloat(strings.TrimPrefix(strings.TrimSpace(params), "q="), 64)
			return err != nil || q > 0
		}
	}
	return false
}

// handleWebFont serves the dashboard's typefaces and their license.
func handleWebFont(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	contentType := "font/woff2"
	if strings.HasSuffix(name, ".txt") {
		contentType = "text/plain; charset=utf-8"
	}
	handleWebAsset("web/fonts/"+name, contentType)(w, r)
}

// handleWebLogo serves the marks of the agents, terminals, and services the home page names.
func handleWebLogo(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	contentType := "image/svg+xml"
	if strings.HasSuffix(name, ".png") {
		contentType = "image/png"
	}
	handleWebAsset("web/logos/"+name, contentType)(w, r)
}

// handleWebAsset serves a file that says nothing about an org, so unlike the page it may be cached.
func handleWebAsset(name, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := webFiles.ReadFile(name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		h := w.Header()
		h.Set("Content-Type", contentType)
		h.Set("Cache-Control", "public, max-age=86400")
		h.Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write(data)
	}
}

// webCaller is who a dashboard session speaks for: a person, or on a server without sign-in, a machine.
type webCaller struct {
	token        string
	user         *User
	org, machine string // a machine's session
}

// Who a dashboard API call must come from.
const (
	anyone   = iota // signed in or not
	signedIn        // a person or a machine
	person          // a person
)

// webAPI admits dashboard API calls: they must carry webHeader, and a live session cookie for who.
func (s *Server) webAPI(who int, h func(http.ResponseWriter, *http.Request, webCaller)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.onConsole(r) {
			http.NotFound(w, r)
			return
		}
		webHeaders(w)
		r = untracked(r)
		if r.Header.Get(webHeader) != "web" {
			writeError(w, http.StatusForbidden, "forbidden", "dashboard calls need the "+webHeader+" header")
			return
		}
		c, ok, done := s.webSessionOf(w, r)
		if done {
			return
		}
		switch {
		case who != anyone && !ok:
			writeError(w, http.StatusUnauthorized, "unauthorized", "sign in first")
		case who == person && c.user == nil:
			writeError(w, http.StatusForbidden, "forbidden", "this needs a person signed in, not a machine's session")
		default:
			h(w, r, c)
		}
	}
}

// webSessionOf is who a dashboard request speaks for, and whether anyone; done is set when it has
// answered the request already.
func (s *Server) webSessionOf(w http.ResponseWriter, r *http.Request) (c webCaller, ok, done bool) {
	if s.Tailnet {
		// On a tailnet the connection is the sign-in: there is no session to keep, or to steal.
		// A tagged device, or a request that came some other way, is nobody.
		t, err := s.fromTailnet(r)
		if err != nil && !errors.Is(err, errNotTailnet) {
			unavailable(w)
			return c, false, true
		}
		if err == nil && t.user != nil {
			c.user, ok = t.user, true
		}
	} else if ck, err := r.Cookie(webCookie); err == nil {
		c.token = ck.Value
		if u, isUser := s.store.userSession(ck.Value); isUser {
			c.user, ok = &u, true
		} else {
			c.org, c.machine, ok = s.store.webSession(ck.Value)
		}
	}
	return c, ok, false
}

// webOrg is the org a call is about, and the caller's role in it. A person names one of their orgs
// with ?org=; a machine's session is for its own org, and has no role.
func (s *Server) webOrg(w http.ResponseWriter, r *http.Request, c webCaller) (org, role string, ok bool) {
	if c.user == nil {
		return c.org, "", true
	}
	org = r.URL.Query().Get("org")
	if role = s.store.Role(org, c.user.ID); role == "" {
		writeError(w, http.StatusForbidden, "forbidden", "you are not in org "+org)
		return "", "", false
	}
	return org, role, true
}

// handleWebLogin answers `cdrop web` with a link to the machine's org. Where people sign in,
// the link is a short-lived invite for one person: whoever opens it signs in, joins the org if they
// are not in it, and lands on its dashboard. That is also how an org started from a machine gets its
// first person.
// Elsewhere it is a one-time sign-in token for the machine, opened as /#login=TOKEN so the token
// stays out of request logs.
func (s *Server) handleWebLogin(w http.ResponseWriter, r *http.Request, c caller) {
	if !machinesOnly(w, c) {
		return
	}
	if s.Tailnet {
		// Whoever opens the console is known already, and so is whose machine this is.
		writeJSON(w, http.StatusOK, map[string]string{"url": s.consoleOrigin(r) + "/"})
		return
	}
	if len(s.Logins) > 0 {
		code, _, err := s.store.PeopleInvite(personLink, c.org, c.machine, webJoinTTL)
		if err != nil {
			storeError(w, err)
			return
		}
		s.record(r, c.org, Event{Event: evInviteCreated, Actor: c.machine, Detail: "person"})
		writeJSON(w, http.StatusOK, map[string]string{"url": s.consoleOrigin(r) + "/join/" + code})
		return
	}
	tok, err := s.store.webToken("login", "cdw_", c.org, c.machine, webLoginTTL)
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"url": s.consoleOrigin(r) + "/#login=" + tok})
}

func (s *Server) handleWebSession(w http.ResponseWriter, r *http.Request, _ webCaller) {
	var in struct {
		Token string `json:"token"`
	}
	if !decode(w, r, &in) {
		return
	}
	org, machine, ok := s.store.takeLogin(in.Token)
	if !ok {
		writeError(w, http.StatusUnauthorized, "expired", "this sign-in link was used or has expired; run `cdrop web` again")
		return
	}
	tok, err := s.store.webToken("session", "cds_", org, machine, webSessionTTL)
	if err != nil {
		storeError(w, err)
		return
	}
	s.setSession(w, r, tok, webSessionTTL)
	s.log.Info("dashboard sign-in", "org", org, "machine", machine)
	s.record(r, org, Event{Event: evSignIn, Actor: machine})
	writeJSON(w, http.StatusOK, map[string]string{"org": org, "machine": machine})
}

// setSession gives the browser its session cookie; an empty token takes it away. The cookie is
// Strict: the page itself needs no session, and every call that does comes from the page.
func (s *Server) setSession(w http.ResponseWriter, r *http.Request, tok string, ttl time.Duration) {
	age := int(ttl.Seconds())
	if tok == "" {
		age = -1
	}
	http.SetCookie(w, &http.Cookie{Name: webCookie, Value: tok, Path: "/", MaxAge: age,
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: s.secureCookies(r)})
}

// secureCookies reports whether the dashboard is served over HTTPS, directly or behind a proxy.
func (s *Server) secureCookies(r *http.Request) bool {
	return r.TLS != nil || strings.HasPrefix(s.PublicURL, "https://") || r.Header.Get("X-Forwarded-Proto") == "https"
}

func (s *Server) handleWebSignOut(w http.ResponseWriter, r *http.Request, c webCaller) {
	if err := s.store.endWebSession(c.token); err != nil {
		storeError(w, err)
		return
	}
	s.setSession(w, r, "", 0)
	w.WriteHeader(http.StatusNoContent)
}

// webMe is who is looking at the dashboard, and how they could sign in.
type webMe struct {
	// Logins are the providers people sign in with; none means the server has no accounts.
	Logins []string `json:"logins"`
	// Tailnet is set on a server inside a tailnet, where reaching the console is the sign-in, and
	// GrantsOnly when its people come only from the tailnet's policy.
	Tailnet    bool  `json:"tailnet,omitempty"`
	GrantsOnly bool  `json:"grants_only,omitempty"`
	User       *User `json:"user,omitempty"`
	// Machine is the machine a session speaks for, on a server without accounts.
	Machine string `json:"machine,omitempty"`
	// Orgs are the orgs the session can open.
	Orgs []OrgRole `json:"orgs"`
	// Telemetry is what the console may send the server for product analytics and error reports;
	// absent, it sends nothing.
	Telemetry *webTelemetry `json:"telemetry,omitempty"`
}

func (s *Server) handleWebMe(w http.ResponseWriter, r *http.Request, c webCaller) {
	me := webMe{Logins: []string{}, Tailnet: s.Tailnet, GrantsOnly: s.Tailnet && s.GrantsOnly, User: c.user, Machine: c.machine, Orgs: []OrgRole{}, Telemetry: s.webTelemetry()}
	for _, l := range s.Logins {
		me.Logins = append(me.Logins, l.Name)
	}
	if s.Tailnet {
		me.Logins = []string{tailscaleLogin}
	}
	if c.user != nil {
		orgs, err := s.store.OrgsOf(c.user.ID)
		if err != nil {
			storeError(w, err)
			return
		}
		me.Orgs = orgs
		s.withOrgPhotos(me.Orgs)
		u := *c.user
		u.Photo = personPhotoURL(u.ID, s.store.userPhotoVersion(u.ID))
		me.User = &u
	} else if c.org != "" {
		me.Orgs = []OrgRole{{ID: c.org}}
		s.withOrgPhotos(me.Orgs)
	}
	writeJSON(w, http.StatusOK, me)
}

// handleWebCreateOrg makes an org owned by the person signed in.
func (s *Server) handleWebCreateOrg(w http.ResponseWriter, r *http.Request, c webCaller) {
	var in struct {
		Name string `json:"name"`
	}
	if s.grantsOnly(w) || !decode(w, r, &in) {
		return
	}
	who := "user:" + c.user.ID
	if !s.signups.allow(who, signupLimit) {
		writeError(w, http.StatusTooManyRequests, "rate_limited", "you made a few orgs just now; try again in an hour")
		return
	}
	if err := s.store.CreateOrgFor(in.Name, c.user.ID); err != nil {
		s.signups.undo(who) // a taken or misspelled name made nothing
		storeError(w, err)
		return
	}
	s.log.Info("org created", "org", in.Name, "user", c.user.ID)
	s.record(r, in.Name, Event{Event: evOrgCreated, Actor: c.user.Name, Detail: "console"})
	writeJSON(w, http.StatusCreated, map[string]string{"org": in.Name})
}

// handleWebInvitePeople makes a link that lets one person who signs in join the org.
func (s *Server) handleWebInvitePeople(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok || s.grantsOnly(w) {
		return
	}
	code, expires, err := s.store.PeopleInvite(peopleLink, org, c.user.ID, peopleInviteTTL)
	if err != nil {
		storeError(w, err)
		return
	}
	s.record(r, org, Event{Event: evInviteCreated, Actor: c.user.Name, Detail: "person"})
	writeJSON(w, http.StatusCreated, map[string]any{"url": s.consoleOrigin(r) + "/join/" + code, "expires": expires.UTC()})
}

// handleWebJoin shows the person which org an invite link is for (GET), or joins them to it (POST).
// A link brings one person in. The link `cdrop web` opens is also used up by someone already in
// the org who opens it: either way it has brought its person to the dashboard. When nobody has added
// the machine that opened it, the GET names that machine (claim) and leaves the link to the POST, in
// which the member says whether the machine is theirs ({"claim": true}).
func (s *Server) handleWebJoin(w http.ResponseWriter, r *http.Request, c webCaller) {
	code := r.PathValue("code")
	org, err := s.store.PeopleInviteFor(code)
	if err != nil {
		storeError(w, err)
		return
	}
	if s.store.Role(org, c.user.ID) != "" {
		machine := s.store.UnownedLinkMachine(code)
		if machine != "" && r.Method != http.MethodPost {
			writeJSON(w, http.StatusOK, map[string]any{"org": org, "member": true, "claim": machine})
			return
		}
		var in struct {
			Claim bool `json:"claim"`
		}
		if r.Method == http.MethodPost && !decode(w, r, &in) {
			return
		}
		// A claim for a machine that has found an owner since the GET is the store's to refuse.
		if err := s.store.SpendPersonLink(code, c.user.ID, in.Claim); err != nil && in.Claim {
			storeError(w, err)
			return
		} else if err == nil && in.Claim && machine != "" {
			s.log.Info("machine claimed", "org", org, "machine", machine, "user", c.user.ID)
			s.record(r, org, Event{Event: evMachineClaimed, Actor: c.user.Name, Target: machine})
		}
		writeJSON(w, http.StatusOK, map[string]any{"org": org, "member": true})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusOK, map[string]any{"org": org, "member": false})
		return
	}
	if s.grantsOnly(w) {
		return
	}
	org, by, err := s.store.JoinWithLink(code, c.user.ID)
	if err != nil {
		storeError(w, err)
		return
	}
	s.log.Info("person joined", "org", org, "user", c.user.ID)
	s.record(r, org, Event{Event: evPersonJoined, Actor: c.user.Name, Target: s.store.nameOf(by), Detail: joinedByInvite})
	writeJSON(w, http.StatusOK, map[string]any{"org": org, "member": true})
}

// handleWebRemovePerson takes a member out of the org; only an owner may.
func (s *Server) handleWebRemovePerson(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, ok := s.owner(w, r, c, "removes people")
	if !ok {
		return
	}
	id := r.PathValue("id")
	if err := s.store.RemovePerson(org, id); err != nil {
		storeError(w, err)
		return
	}
	s.record(r, org, Event{Event: evPersonRemoved, Actor: c.user.Name, Target: s.store.nameOf(id)})
	w.WriteHeader(http.StatusNoContent)
}

// owner admits a call only an owner of the org it is about may make, and returns the org.
func (s *Server) owner(w http.ResponseWriter, r *http.Request, c webCaller, does string) (org string, ok bool) {
	org, role, ok := s.webOrg(w, r, c)
	if ok && role != roleOwner {
		writeError(w, http.StatusForbidden, "forbidden", "only an owner of "+org+" "+does)
		return "", false
	}
	return org, ok
}

// handleWebMods lists the org's mods with their source, for anyone in the org. Only an owner can change them.
func (s *Server) handleWebMods(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, role, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	if s.Mods == nil {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "can_edit": false, "mods": []mods.Detail{}})
		return
	}
	list, err := s.Mods.Details(r.Context(), org)
	if err != nil {
		modError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": true, "can_edit": role == roleOwner, "mods": list})
}

// handleWebMod shows one mod with every source it has run, for anyone in the org.
func (s *Server) handleWebMod(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, role, ok := s.webOrg(w, r, c)
	if !ok || !s.modsOn(w) {
		return
	}
	h, err := s.Mods.History(r.Context(), org, r.PathValue("name"))
	if err != nil {
		modError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"can_edit": role == roleOwner, "mod": h, "store_limit": mods.StoreLimit})
}

// handleWebEditMod replaces a mod's source with what an owner wrote: the owner's say is the approval.
func (s *Server) handleWebEditMod(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, ok := s.owner(w, r, c, "changes its mods")
	if !ok {
		return
	}
	if !s.modsOn(w) {
		return
	}
	var in struct {
		Source string `json:"source"`
	}
	if !decode(w, r, &in) {
		return
	}
	name := r.PathValue("name")
	meta, err := s.describeModForOrg(r.Context(), org, in.Source)
	if err != nil {
		modError(w, err)
		return
	}
	if err := s.checkModRequires(r.Context(), org, meta.Requires); err != nil {
		modError(w, err)
		return
	}
	if meta.Name != name {
		writeError(w, http.StatusBadRequest, "bad_request", "this is the mod "+name+": its source names the mod "+meta.Name+". Deploy it from the CLI to add a mod")
		return
	}
	if _, _, err := s.Mods.Get(r.Context(), org, name); err != nil {
		modError(w, err)
		return
	}
	res, err := s.Mods.Put(r.Context(), org, c.user.Name, in.Source, meta)
	if err != nil {
		modError(w, err)
		return
	}
	s.invalidateModsCache(org)
	s.record(r, org, Event{Event: evModDeployed, Actor: c.user.Name, Target: name})
	writeJSON(w, http.StatusOK, res)
}

// handleWebRemoveMod deletes a mod and what it stored; only an owner may.
func (s *Server) handleWebRemoveMod(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, ok := s.owner(w, r, c, "removes its mods")
	if !ok || !s.modsOn(w) {
		return
	}
	name := r.PathValue("name")
	if err := s.Mods.Delete(r.Context(), org, name); err != nil {
		modError(w, err)
		return
	}
	s.invalidateModsCache(org)
	s.record(r, org, Event{Event: evModRemoved, Actor: c.user.Name, Target: name})
	w.WriteHeader(http.StatusNoContent)
}

// handleWebSetRole makes someone in the org an owner or a member; only an owner may. Owners hand an
// org over by making someone else one, then themselves a member.
func (s *Server) handleWebSetRole(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, ok := s.owner(w, r, c, "changes roles")
	if !ok {
		return
	}
	var in struct {
		Role string `json:"role"`
	}
	if !decode(w, r, &in) {
		return
	}
	id := r.PathValue("id")
	changed, err := s.store.SetRole(org, id, in.Role)
	if err != nil {
		storeError(w, err)
		return
	}
	if changed {
		s.record(r, org, Event{Event: evRoleChanged, Actor: c.user.Name, Target: s.store.nameOf(id), Detail: in.Role})
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleWebPrefer chooses the extension a message to someone goes through first: their own, for anyone in the
// org, and anyone's, for an owner.
func (s *Server) handleWebPrefer(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	var in struct {
		Via string `json:"via"`
	}
	if !decode(w, r, &in) {
		return
	}
	p, perr := s.prefer(r.Context(), org, c.user.ID, r.PathValue("id"), in.Via)
	if perr != nil {
		writeError(w, statusFor(perr), perr.Code, perr.Message)
		return
	}
	p.You = p.ID == c.user.ID
	writeJSON(w, http.StatusOK, p)
}

// handleWebLeave takes the person signed in out of the org.
func (s *Server) handleWebLeave(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	if err := s.store.LeaveOrg(org, c.user.ID); err != nil {
		storeError(w, err)
		return
	}
	s.record(r, org, Event{Event: evPersonLeft, Actor: c.user.Name})
	w.WriteHeader(http.StatusNoContent)
}

// handleWebDeleteOrg deletes the org, for an owner who typed its name: its machines stop working and
// their daemons are told why, Slack and Linear are disconnected, and its people, invites, mods, and
// activity go with it. The server's own log keeps who deleted it.
func (s *Server) handleWebDeleteOrg(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, ok := s.owner(w, r, c, "deletes it")
	if !ok {
		return
	}
	var in struct {
		Name string `json:"name"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Name != org {
		writeError(w, http.StatusBadRequest, "bad_request", "type the org's name, "+org+", to delete it")
		return
	}
	if s.deleteOrg(w, r, org, c.user.Name, "user", c.user.ID) {
		w.WriteHeader(http.StatusNoContent)
	}
}

// deleteOrg deletes an org for actor, and reports whether it did; when not, it has answered the
// request. Slack and Linear are disconnected first, then the org and everything kept under its name
// go in one transaction, and its machines' daemons are disconnected and told who deleted it. The
// activity log goes with the org, so the server's own log keeps who deleted it: actor, and who's more
// key-value pairs saying who that is.
func (s *Server) deleteOrg(w http.ResponseWriter, r *http.Request, org, actor string, who ...any) bool {
	// The extensions go first: they need their saved tokens to take back what they set up elsewhere.
	s.syncOrgExtensions(org)
	for _, b := range s.registry().All(org) {
		if _, err := b.Disconnect(r.Context(), org); err != nil {
			s.log.Warn("org deletion: not disconnected", "org", org, "extension", b.Manifest().Name, "err", err)
		}
		if _, server := b.(*mcpBinding); b.Remote() && !server {
			s.registry().Unregister(org, b.Manifest().Name)
		}
	}
	if err := s.store.DeleteOrgExtensions(org); err != nil {
		s.log.Warn("org deletion: delete remote extensions", "org", org, "err", err)
	}
	// Delete mods before removing the org row: Mods.DeleteOrg is idempotent, so if it fails
	// the org still exists and the owner can retry cleanly without leaving orphaned mods behind.
	if s.Mods != nil {
		var err error
		for attempt := range 3 {
			if err = s.Mods.DeleteOrg(r.Context(), org); err == nil {
				break
			}
			var me *mods.Error
			if errors.As(err, &me) && me.Code != "unavailable" {
				break
			}
			if attempt < 2 {
				select {
				case <-r.Context().Done():
					err = r.Context().Err()
				case <-time.After(time.Duration(attempt+1) * 150 * time.Millisecond):
				}
			}
		}
		if err != nil {
			modError(w, err)
			return false
		}
		s.invalidateModsCache(org)
	}
	created, _, err := s.store.OrgCreated(org)
	if err != nil {
		storeError(w, err)
		return false
	}
	var also []func(tx *db.Tx, org string) error
	if s.OrgDeleting != nil && !created.IsZero() {
		also = append(also, func(tx *db.Tx, org string) error { return s.OrgDeleting(tx, org, created) })
	}
	machines, err := s.store.DeleteOrg(org, also...)
	if err != nil {
		storeError(w, err)
		return false
	}
	if s.OrgDeleted != nil {
		s.OrgDeleted(org)
	}
	for _, name := range machines {
		s.disconnect(org, name, actor+" deleted the org")
	}
	s.log.Info("org deleted", append([]any{"org", org, "name", actor, "ip", s.client(r), "machines", len(machines)}, who...)...)
	return true
}

// handleWebDisconnect disconnects the org from a registered extension; only an owner may.
func (s *Server) handleWebDisconnect(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, ok := s.owner(w, r, c, "disconnects it")
	if !ok {
		return
	}
	name := r.PathValue("name")
	s.syncOrgExtensions(org)
	b, _, found := s.connection(org, name)
	if !found || !b.Manifest().HasFeature(extensionapi.FeatureDisconnect) {
		writeError(w, http.StatusNotFound, "not_found", "this server has no connection named "+name)
		return
	}
	sum, shown := b.Summary(r.Context(), org)
	if !shown {
		writeError(w, http.StatusNotFound, "not_found", "this server has no connection named "+name)
		return
	}
	was, err := b.Disconnect(r.Context(), org)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	if !was {
		writeError(w, http.StatusNotFound, "not_found", sum.Title+" is not connected to "+org)
		return
	}
	s.record(r, org, Event{Event: evDisconnected, Actor: c.user.Name, Target: sum.Title})
	w.WriteHeader(http.StatusNoContent)
}

// handleWebRevokeInvite stops an invite nobody has used; only an owner may.
func (s *Server) handleWebRevokeInvite(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, ok := s.owner(w, r, c, "revokes invites")
	if !ok {
		return
	}
	inv, err := s.store.RevokeInvite(org, r.PathValue("id"))
	if err != nil {
		storeError(w, err)
		return
	}
	s.record(r, org, Event{Event: evInviteRevoked, Actor: c.user.Name, Target: inv.By, Detail: inv.Kind})
	w.WriteHeader(http.StatusNoContent)
}

type webState struct {
	Org string `json:"org"`
	// Machine is the machine the session speaks for; empty for a person.
	Machine string `json:"machine,omitempty"`
	// Role is the person's role in the org, and People who else is in it.
	Role   string   `json:"role,omitempty"`
	People []Person `json:"people"`
	// InstallCommand installs the CLI on a new machine, and JoinCommand is what it then runs to ask for
	// approval in the browser.
	InstallCommand string `json:"install_command"`
	// AgentPrompt has a coding agent do it instead.
	AgentPrompt string `json:"agent_prompt"`
	JoinCommand string `json:"join_command"`
	// Invites are the invites nobody has used yet, for an owner.
	Invites      []PendingInvite        `json:"invites,omitempty"`
	Machines     []pool.MachineInfo     `json:"machines"`
	Agents       []pool.Agent           `json:"agents"`
	Integrations []extensionapi.Summary `json:"integrations"`
	// ExtensionsOff is whether the server has extensions built in that it left off for want of a token key.
	ExtensionsOff bool `json:"extensions_off,omitempty"`
	ModsOn        bool `json:"mods_on"`
	// OrgPhoto is where the page finds the org's photo; empty when it has none.
	OrgPhoto string `json:"org_photo,omitempty"`
	// OrgName is what the org is called: the name its owners gave it, else its ID.
	OrgName string `json:"org_name"`
	// Style is how the org's owners said agents write to people, and StyleDefault what agents are told
	// where they haven't.
	Style        string `json:"style"`
	DropPolicy   string `json:"drop_policy,omitempty"`
	StyleDefault string `json:"style_default"`
	// ChatDays is how many days messages between agents are kept; 0 when the server keeps none.
	ChatDays int `json:"chat_days"`
	// Trend is the org's counts over the last day, oldest first, for the graphs beside them.
	Trend []TrendPoint `json:"trend"`
	// StartedBy maps each agent started from another machine to who started it (starters.go).
	StartedBy map[string]Started `json:"started_by,omitempty"`
	// Reach is how the org's extensions reach each person, by user ID (people.go).
	Reach map[string][]pool.Reach `json:"reach,omitempty"`
	// Billing is whether the server bills orgs for its agents' computers, for an owner, who manages it.
	Billing bool `json:"billing,omitempty"`
	// KeepsAgents is whether the server keeps agents of its own, hires, which have a page in
	// the console: the page's place in the sidebar is drawn from this, with everything else there.
	KeepsAgents bool `json:"keeps_agents,omitempty"`
}

// keepsAgents reports whether one of the server's extensions that keeps agents of its own is on.
func (s *Server) keepsAgents() bool {
	for _, e := range s.Extensions {
		if _, ok := e.(extensionapi.Keeper); !ok {
			continue
		}
		if _, on := s.registry().Get("", e.Name()); on {
			return true
		}
	}
	return false
}

func (s *Server) handleWebState(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, role, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	agents := s.agents(org)
	if agents == nil {
		agents = []pool.Agent{}
	}
	machines, err := s.machinesFor(org, remover{user: c.user, role: role, machine: c.machine}, agents)
	if err != nil {
		storeError(w, err)
		return
	}
	people, err := s.store.People(org)
	if err != nil {
		storeError(w, err)
		return
	}
	if err := s.machinePhotosFor(org, c, role, machines); err != nil {
		storeError(w, err)
		return
	}
	out := webState{Org: org, Machine: c.machine, Role: role, People: people,
		InstallCommand: installCommand(s.origin(r)), AgentPrompt: agentPrompt(s.origin(r)), JoinCommand: joinCommand(s.origin(r), ""), Machines: machines, Agents: agents, Integrations: []extensionapi.Summary{}, ExtensionsOff: s.ExtensionsOff, ModsOn: s.Mods != nil,
		ChatDays: max(0, int(s.ChatKept/(24*time.Hour))), OrgPhoto: orgPhotoURL(org, s.store.orgPhotoVersions([]string{org})[org]), OrgName: s.store.orgName(org),
		Style: s.store.Style(org), StyleDefault: pool.DefaultStyle, Billing: role == roleOwner && s.billingOrigin() != "", KeepsAgents: s.keepsAgents()}
	if role == roleOwner {
		if out.DropPolicy, _, err = s.DropPolicy(org); err != nil {
			storeError(w, err)
			return
		}
	}
	if out.Trend, err = s.store.Trend(org, time.Now().Add(-trendShown)); err != nil {
		storeError(w, err)
		return
	}
	s.claimStarts(org, agents)
	if out.StartedBy, err = s.store.Starters(org); err != nil {
		storeError(w, err)
		return
	}
	if role == roleOwner {
		if out.Invites, err = s.store.PendingInvites(org); err != nil {
			storeError(w, err)
			return
		}
	}
	if owned, err := s.store.MachineOwners(org); err == nil && len(people) > 0 {
		out.Reach = s.reach(r.Context(), org, infos(people, owned))
	}
	s.syncOrgExtensions(org)
	for _, b := range s.registry().All(org) {
		if sum, ok := b.Summary(r.Context(), org); ok {
			sum.Name = connectionID(b)
			out.Integrations = append(out.Integrations, sum)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// origin is the server's public origin, for the links and commands it hands out.
func (s *Server) origin(r *http.Request) string {
	if s.PublicURL != "" {
		return strings.TrimRight(s.PublicURL, "/")
	}
	scheme := "http"
	if s.secureCookies(r) {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// handleWebRead reads an agent's latest entries, as `read` does for a machine in the org.
func (s *Server) handleWebRead(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	var in struct {
		ID   string `json:"id"`
		Last int    `json:"last"`
	}
	if !decode(w, r, &in) {
		return
	}
	_, machine, session, err := s.resolveAgent(org, in.ID)
	if err != nil {
		writeAgentError(w, err)
		return
	}
	if in.Last <= 0 || in.Last > 100 {
		in.Last = 30
	}
	// A busy agent makes hundreds of tool calls between two messages; the console shows the last few of
	// each run, like `read`, and so does the machine that answers.
	opts := pool.ReadOptions{Last: in.Last, Tools: pool.ToolsShown}
	origin := &pool.Origin{Machine: c.machine}
	if c.user != nil {
		origin = &pool.Origin{Person: c.user.Name, Owner: c.user.ID, ConsoleRead: true}
	}
	out, perr := s.call(r.Context(), org, machine, "read", pool.LocalRead{ID: session, ReadOptions: opts, Origin: origin})
	if perr != nil {
		writeError(w, statusFor(perr), perr.Code, perr.Message)
		return
	}
	var res pool.ReadResult
	if err := json.Unmarshal(out, &res); err != nil {
		writeError(w, http.StatusBadGateway, "bad_reply", "the machine's answer could not be read")
		return
	}
	// A machine that predates ReadOptions.Tools sends every call. The console shows a compaction as a
	// marker, so its summary, often tens of kilobytes, stays on the machine, and a tool call as a line cut
	// at the edge, so a file an agent wrote whole is not sent with it.
	res.Entries = pool.CollapseTools(res.Entries, pool.ToolsShown)
	for i := range res.Entries {
		e := &res.Entries[i]
		e.Summary = ""
		e.Input, e.Result = toolLine(e.Input), toolLine(e.Result)
	}
	writeJSON(w, http.StatusOK, res)
}

// toolShown is how much of a tool call's input or result the console is sent: more than a line shows, for
// the tooltip that has the rest.
const toolShown = 400

// toolLine is a tool call's input or result as the console is sent it.
func toolLine(s string) string {
	if c := clip(s, toolShown); c != s {
		return c + "…"
	}
	return s
}

// handleWebInvite makes an invite for machines, as `cdrop invite` does.
func (s *Server) handleWebInvite(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	by := c.machine
	if c.user != nil {
		by = c.user.ID
	}
	s.writeInvite(w, r, org, by)
}
