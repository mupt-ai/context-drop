package orgserver

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/db"
)

// A personal agent is an assistant that works for one person rather than in one terminal, such as
// Muse, Claude, or Instinct. It is given that person's view of an org: it can say what the org's
// agents are doing and, when the person allows it, message them. It gets in one of two ways.
//
// An app that takes connectors is given the server's /mcp address (see mcp.go) and signs the person in
// with OAuth: the app registers itself, the person approves it in the console, and the app trades the
// code it gets back for a token. An assistant with no connectors, which works a browser the way a
// person does, is given a link to a page that shows the same things; the link carries its token.
//
// Either way the server keeps one row: who it speaks for, in which org, and how much it may do there
// (its access: see the Access levels in tools.go). It speaks for a person while they are in the org. On a server without accounts it speaks for
// the machine whose console session made it, while that machine is in the org.

const personalSchema = `
CREATE TABLE IF NOT EXISTS oauth_clients (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	redirects TEXT NOT NULL,
	created BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS oauth_codes (
	hash TEXT PRIMARY KEY,
	client_id TEXT NOT NULL,
	redirect TEXT NOT NULL,
	challenge TEXT NOT NULL,
	org TEXT NOT NULL,
	user_id TEXT NOT NULL,
	machine TEXT NOT NULL,
	access TEXT NOT NULL,
	expires BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS personal_agents (
	id TEXT PRIMARY KEY,
	org TEXT NOT NULL,
	user_id TEXT NOT NULL,
	machine TEXT NOT NULL,
	cred_hash TEXT NOT NULL,
	name TEXT NOT NULL,
	client_id TEXT NOT NULL,
	access TEXT NOT NULL,
	access_hash TEXT NOT NULL,
	access_expires BIGINT NOT NULL,
	refresh_hash TEXT NOT NULL,
	old_refresh_hash TEXT NOT NULL,
	old_refresh_until BIGINT NOT NULL,
	created BIGINT NOT NULL,
	used BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS personal_agents_access ON personal_agents(access_hash);
CREATE INDEX IF NOT EXISTS personal_agents_refresh ON personal_agents(refresh_hash);
CREATE INDEX IF NOT EXISTS personal_agents_org ON personal_agents(org)`

const (
	// An app's access token lasts an hour, and it gets the next with its refresh token. A link's token
	// is the link, so it lasts until someone removes it.
	personalAccessTTL = time.Hour
	authCodeTTL       = 5 * time.Minute
	// refreshGrace is how long a refresh token still works after it was traded in: an app that never
	// got the answer, or two copies of it refreshing at once, would otherwise be signed out.
	refreshGrace = time.Minute
	// clientKept is how long an app that registered but connected nobody is remembered.
	clientKept = 30 * 24 * time.Hour
	// clientsPerHour caps how many apps one address registers. Hosted assistants register from few
	// addresses, some of them once for each person.
	clientsPerHour = 300
)

// defaultAccess is the level the approval page starts on for the scopes an app asked for. An app
// that asks to message agents starts on its person's own: many apps ask for every scope a server
// names, so messaging anyone is only ever a choice the person makes.
func defaultAccess(scope string) string {
	asked := map[string]bool{}
	for _, s := range strings.Fields(scope) {
		asked[s] = true
	}
	switch {
	case asked[AccessSend] || asked[AccessSendMine]:
		return AccessSendMine
	case asked[AccessReadMine] && !asked[AccessRead]:
		return AccessReadMine
	}
	return AccessRead
}

// PersonalAgent is one assistant's way into an org.
type PersonalAgent struct {
	ID string `json:"id"`
	// Name is what the app calls itself, or what the person called a link.
	Name string `json:"name"`
	// By is who it speaks for: a person, or on a server without accounts, a machine.
	By string `json:"by"`
	// Link is set for one made as a link in the console, not by an app signing in.
	Link bool `json:"link"`
	// Access is how much it may do: read:mine, read, send:mine, or send.
	Access  string `json:"access"`
	Created int64  `json:"created"`        // Unix milliseconds
	Used    int64  `json:"used,omitempty"` // when it last asked for anything
	// Mine is set for the ones the session looking at the list made.
	Mine bool `json:"mine"`

	org, userID, machine string
}

// oauthClient is an app that registered itself to sign people in.
type oauthClient struct {
	ID        string
	Name      string
	Redirects []string
}

// registerClient remembers an app and where it may send people back to.
func (s *Store) registerClient(name string, redirects []string) (oauthClient, error) {
	c := oauthClient{ID: "cdk_" + newID() + newID(), Name: name, Redirects: redirects}
	raw, _ := json.Marshal(redirects)
	_, err := s.db.Exec(`INSERT INTO oauth_clients (id, name, redirects, created) VALUES (?, ?, ?, ?)`, c.ID, name, string(raw), time.Now().UnixMilli())
	return c, err
}

func (s *Store) oauthClient(id string) (oauthClient, bool) {
	c := oauthClient{ID: id}
	var raw string
	if err := s.db.QueryRow(`SELECT name, redirects FROM oauth_clients WHERE id = ?`, id).Scan(&c.Name, &raw); err != nil {
		return c, false
	}
	return c, json.Unmarshal([]byte(raw), &c.Redirects) == nil
}

// authCode is what a person approved: this app, sent back here, into this org.
type authCode struct {
	ClientID, Redirect, Challenge string
	Org, UserID, Machine          string
	Access                        string
}

func (s *Store) newAuthCode(c authCode) (string, error) {
	code := "cdc_" + secret()
	_, err := s.db.Exec(`INSERT INTO oauth_codes (hash, client_id, redirect, challenge, org, user_id, machine, access, expires) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		hash(code), c.ClientID, c.Redirect, c.Challenge, c.Org, c.UserID, c.Machine, c.Access, time.Now().Add(authCodeTTL).UnixMilli())
	return code, err
}

// takeAuthCode spends a code: it works once.
func (s *Store) takeAuthCode(code string) (c authCode, ok bool) {
	var expires int64
	err := s.db.QueryRow(`DELETE FROM oauth_codes WHERE hash = ? RETURNING client_id, redirect, challenge, org, user_id, machine, access, expires`, hash(code)).
		Scan(&c.ClientID, &c.Redirect, &c.Challenge, &c.Org, &c.UserID, &c.Machine, &c.Access, &expires)
	return c, err == nil && expires > time.Now().UnixMilli()
}

// personalTokens are what an app holds: the token it calls with, and the one it gets the next with.
type personalTokens struct {
	Token, Refresh string
	// Access is the level they carry, which the app is told as their scope.
	Access string
}

// addPersonal lets an assistant into org for a person or a machine. An app (clientID) gets a token
// that expires and one to refresh it with, and takes the place of the same app connected before; a
// link gets a token that lasts.
func (s *Store) addPersonal(org, userID, machine, name, clientID, access string) (PersonalAgent, personalTokens, error) {
	p := PersonalAgent{ID: "pa_" + newID(), Name: name, Link: clientID == "", Access: access, Created: time.Now().UnixMilli(), org: org, userID: userID, machine: machine}
	tok := personalTokens{Token: "cdp_" + secret(), Access: access}
	var expires int64
	refreshHash := ""
	if clientID != "" {
		tok.Refresh = "cdr_" + secret()
		refreshHash = hash(tok.Refresh)
		expires = time.Now().Add(personalAccessTTL).UnixMilli()
	}
	err := s.db.InTx(context.Background(), func(tx *db.Tx) error {
		credHash := ""
		if userID == "" {
			if err := tx.QueryRow(`SELECT cred_hash FROM machines WHERE org = ? AND name = ?`, org, machine).Scan(&credHash); err != nil {
				return fmt.Errorf("machine %s %w in org %s", machine, ErrNotFound, org)
			}
		}
		if clientID != "" {
			if _, err := tx.Exec(`DELETE FROM personal_agents WHERE org = ? AND user_id = ? AND machine = ? AND client_id = ?`, org, userID, machine, clientID); err != nil {
				return err
			}
		}
		_, err := tx.Exec(`INSERT INTO personal_agents (id, org, user_id, machine, cred_hash, name, client_id, access, access_hash, access_expires,
			refresh_hash, old_refresh_hash, old_refresh_until, created, used) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', 0, ?, 0)`,
			p.ID, org, userID, machine, credHash, name, clientID, access, hash(tok.Token), expires, refreshHash, p.Created)
		return err
	})
	if err == nil {
		s.changed.Store(true)
	}
	return p, tok, err
}

// rower is the database, or a transaction on it.
type rower interface {
	QueryRow(q string, args ...any) *sql.Row
}

// speaks reports whether whoever a personal agent speaks for is still in its org.
func speaks(q rower, org, userID, machine, credHash string) bool {
	var n int
	var err error
	if userID != "" {
		err = q.QueryRow(`SELECT count(*) FROM org_members WHERE org = ? AND user_id = ?`, org, userID).Scan(&n)
	} else {
		err = q.QueryRow(`SELECT count(*) FROM machines WHERE org = ? AND name = ? AND cred_hash = ?`, org, machine, credHash).Scan(&n)
	}
	return err == nil && n > 0
}

// personalFor returns the assistant a token belongs to, while the token is live and whoever it speaks
// for is still in the org.
func (s *Store) personalFor(tok string) (PersonalAgent, bool) {
	var p PersonalAgent
	if !strings.HasPrefix(tok, "cdp_") {
		return p, false
	}
	now := time.Now().UnixMilli()
	var credHash, clientID string
	err := s.db.QueryRow(`SELECT id, org, user_id, machine, cred_hash, name, client_id, access, created, used FROM personal_agents
		WHERE access_hash = ? AND (access_expires = 0 OR access_expires > ?)`, hash(tok), now).
		Scan(&p.ID, &p.org, &p.userID, &p.machine, &credHash, &p.Name, &clientID, &p.Access, &p.Created, &p.Used)
	if err != nil || !speaks(s.db, p.org, p.userID, p.machine, credHash) {
		return p, false
	}
	p.Link = clientID == ""
	// When it was last used is for the console, so once a minute is often enough to write it.
	if now-p.Used > time.Minute.Milliseconds() {
		_, _ = s.db.Exec(`UPDATE personal_agents SET used = ? WHERE id = ?`, now, p.ID)
	}
	return p, true
}

// refreshPersonal trades an app's refresh token for its next tokens. A token traded in works a moment
// longer (refreshGrace) for an app that never got the answer, and then never again. That moment is set once,
// when the token is first traded in. Trading it in again, inside the moment, hands out fresh tokens in place of
// the ones the first trade made, and changes nothing else: the moment is not renewed, and the token that
// replaces is not itself kept, so no chain of replays can keep a session alive or push the newer token
// into a grace of its own. Two copies of an app that trade the same token at once leave the later one's tokens
// good, and the other copy signs in again.
func (s *Store) refreshPersonal(refresh, clientID string) (tok personalTokens, ok bool) {
	if !strings.HasPrefix(refresh, "cdr_") {
		return tok, false
	}
	now := time.Now()
	err := s.db.InTx(context.Background(), func(tx *db.Tx) error {
		var id, org, userID, machine, credHash, current string
		h := hash(refresh)
		err := tx.QueryRow(`SELECT id, org, user_id, machine, cred_hash, access, refresh_hash FROM personal_agents
			WHERE client_id = ? AND (refresh_hash = ? OR (old_refresh_hash = ? AND old_refresh_until > ?))`+tx.ForUpdate(), clientID, h, h, now.UnixMilli()).
			Scan(&id, &org, &userID, &machine, &credHash, &tok.Access, &current)
		if err != nil {
			return err
		}
		if !speaks(tx, org, userID, machine, credHash) {
			return ErrNotFound
		}
		tok.Token, tok.Refresh = "cdp_"+secret(), "cdr_"+secret()
		if h != current {
			// The token was traded in before: only the tokens change, and the grace it has stays as it was.
			_, err = tx.Exec(`UPDATE personal_agents SET access_hash = ?, access_expires = ?, refresh_hash = ? WHERE id = ?`,
				hash(tok.Token), now.Add(personalAccessTTL).UnixMilli(), hash(tok.Refresh), id)
			return err
		}
		_, err = tx.Exec(`UPDATE personal_agents SET access_hash = ?, access_expires = ?, refresh_hash = ?, old_refresh_hash = ?, old_refresh_until = ? WHERE id = ?`,
			hash(tok.Token), now.Add(personalAccessTTL).UnixMilli(), hash(tok.Refresh), current, now.Add(refreshGrace).UnixMilli(), id)
		return err
	})
	if err == nil {
		s.changed.Store(true) // a refresh token traded in must not come back from a backup
	}
	return tok, err == nil
}

// PersonalAgents lists the assistants let into an org, newest first.
func (s *Store) PersonalAgents(org string) ([]PersonalAgent, error) {
	rows, err := s.db.Query(`SELECT p.id, p.user_id, p.machine, p.name, p.client_id, p.access, p.created, p.used, COALESCE(u.name, '')
		FROM personal_agents p LEFT JOIN users u ON u.id = p.user_id WHERE p.org = ? ORDER BY p.created DESC, p.id`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PersonalAgent{}
	for rows.Next() {
		p := PersonalAgent{org: org}
		var clientID, person string
		if err := rows.Scan(&p.ID, &p.userID, &p.machine, &p.Name, &clientID, &p.Access, &p.Created, &p.Used, &person); err != nil {
			return nil, err
		}
		p.Link, p.By = clientID == "", person
		if p.userID == "" {
			p.By = p.machine
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// The snapshots of the org's state are written only when something marks it changed, so every write to what
// a backup holds does: a restore must not bring back an assistant that was removed, or a higher access than
// it was left with.
func (s *Store) setPersonalAccess(org, id, access string) error {
	_, err := s.db.Exec(`UPDATE personal_agents SET access = ? WHERE org = ? AND id = ?`, access, org, id)
	if err == nil {
		s.changed.Store(true)
	}
	return err
}

func (s *Store) removePersonal(org, id string) error {
	_, err := s.db.Exec(`DELETE FROM personal_agents WHERE org = ? AND id = ?`, org, id)
	if err == nil {
		s.changed.Store(true)
	}
	return err
}

// Owns reports whether a person added a machine.
func (s *Store) Owns(org, userID, machine string) bool {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM machine_owners WHERE org = ? AND machine = ? AND user_id = ?`, org, machine, userID).Scan(&n)
	return err == nil && n > 0
}

// sweepPersonal drops codes nobody traded in, apps that registered and connected nobody, and the
// assistants of people and machines that left their org.
func (s *Store) sweepPersonal() error {
	now := time.Now()
	dropped := false
	drop := func(query string, args ...any) error {
		res, err := s.db.Exec(query, args...)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n > 0 {
			dropped = true
		}
		return nil
	}
	defer func() {
		if dropped {
			s.changed.Store(true)
		}
	}()
	if err := drop(`DELETE FROM oauth_codes WHERE expires < ?`, now.UnixMilli()); err != nil {
		return err
	}
	if err := drop(`DELETE FROM oauth_clients WHERE created < ? AND id NOT IN (SELECT client_id FROM personal_agents)`, now.Add(-clientKept).UnixMilli()); err != nil {
		return err
	}
	if err := drop(`DELETE FROM personal_agents WHERE user_id <> '' AND NOT EXISTS
		(SELECT 1 FROM org_members m WHERE m.org = personal_agents.org AND m.user_id = personal_agents.user_id)`); err != nil {
		return err
	}
	return drop(`DELETE FROM personal_agents WHERE user_id = '' AND NOT EXISTS
		(SELECT 1 FROM machines m WHERE m.org = personal_agents.org AND m.name = personal_agents.machine AND m.cred_hash = personal_agents.cred_hash)`)
}

func (s *Server) registerPersonal(mux *http.ServeMux) {
	page := s.console(s.webFile("web/index.html", "text/html; charset=utf-8"))
	mux.HandleFunc("GET /oauth/authorize", page)
	mux.HandleFunc("GET /agent", s.console(s.webFile("web/agent.html", "text/html; charset=utf-8")))
	mux.HandleFunc("GET /agent.js", s.webFile("web/agent.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /api/oauth", s.webAPI(signedIn, s.handleWebAuthorize))
	mux.HandleFunc("POST /api/oauth", s.webAPI(signedIn, s.handleWebAuthorizeDecide))
	mux.HandleFunc("POST /api/personal", s.webAPI(signedIn, s.handleWebPersonalLink))
	mux.HandleFunc("POST /api/personal/{id}", s.webAPI(signedIn, s.handleWebPersonalChange))
	mux.HandleFunc("DELETE /api/personal/{id}", s.webAPI(signedIn, s.handleWebPersonalChange))

	// What an app reads to find out how to sign a person in. Some look under the path of the address
	// they were given, so both places answer.
	for _, at := range []string{"", "/mcp"} {
		mux.HandleFunc("GET /.well-known/oauth-protected-resource"+at, open(s.handleResourceMetadata))
		mux.HandleFunc("GET /.well-known/oauth-authorization-server"+at, open(s.handleAuthMetadata))
	}
	mux.HandleFunc("POST /oauth/register", open(s.handleOAuthRegister))
	mux.HandleFunc("POST /oauth/token", open(s.handleOAuthToken))
	mux.HandleFunc("OPTIONS /oauth/{endpoint}", open(nil))
	mux.HandleFunc("OPTIONS /.well-known/{document...}", open(nil))
	mux.HandleFunc("POST /mcp", open(s.handleMCP))
	mux.HandleFunc("OPTIONS /mcp", open(nil))
	// There is no stream to open and no session to end: every answer comes back on the request.
	mux.HandleFunc("GET /mcp", open(notAllowed))
	mux.HandleFunc("DELETE /mcp", open(notAllowed))
}

func notAllowed(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Allow", "POST")
	writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "post JSON-RPC messages to this address")
}

// open lets a page on any site call an endpoint, as assistants that run in a browser do. These
// endpoints take a token in a header and never a cookie, so another site gets nothing a person's
// session would give it. A nil handler only answers the browser's preflight.
func open(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Access-Control-Allow-Origin", "*")
		hd.Set("Access-Control-Expose-Headers", "WWW-Authenticate, Mcp-Session-Id")
		if r.Method == http.MethodOptions || h == nil {
			hd.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			hd.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, Mcp-Protocol-Version, Mcp-Session-Id")
			hd.Set("Access-Control-Max-Age", "86400")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		h(w, r)
	}
}

// mcpURL is the address an app is given to connect to this server.
func (s *Server) mcpURL(r *http.Request) string { return s.origin(r) + "/mcp" }

func (s *Server) handleResourceMetadata(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 s.mcpURL(r),
		"resource_name":            "Context Drop",
		"authorization_servers":    []string{s.origin(r)},
		"scopes_supported":         accessLevels,
		"bearer_methods_supported": []string{"header"},
	})
}

func (s *Server) handleAuthMetadata(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                s.origin(r),
		"authorization_endpoint":                s.consoleOrigin(r) + "/oauth/authorize",
		"token_endpoint":                        s.origin(r) + "/oauth/token",
		"registration_endpoint":                 s.origin(r) + "/oauth/register",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"scopes_supported":                      accessLevels,
	})
}

// oauthError answers an app the way OAuth says to.
func oauthError(w http.ResponseWriter, status int, code, description string) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, map[string]string{"error": code, "error_description": description})
}

// loopback reports whether a host is this computer, where an app on it listens for the person coming back.
func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// redirectOK reports whether an app may send people back to uri: an https page, a port on the
// person's own computer, or an app's own scheme. Never a scheme a browser runs or reads files with.
func redirectOK(uri string) bool {
	u, err := url.Parse(uri)
	if err != nil || len(uri) > 2000 || u.Fragment != "" || u.Scheme == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return u.Host != ""
	case "http":
		return loopback(u.Hostname())
	case "javascript", "data", "file", "blob", "about", "vbscript", "ws", "wss", "ftp":
		return false
	}
	return true
}

// redirectAllowed reports whether uri is one the app registered. An app listening on the person's
// own computer may come back on any port: it takes whichever is free.
func redirectAllowed(registered []string, uri string) bool {
	u, err := url.Parse(uri)
	if err != nil || !redirectOK(uri) {
		return false
	}
	for _, reg := range registered {
		if reg == uri {
			return true
		}
		if r, err := url.Parse(reg); err == nil && u.Scheme == "http" && r.Scheme == "http" && loopback(u.Hostname()) &&
			u.Hostname() == r.Hostname() && u.Path == r.Path && u.RawQuery == r.RawQuery {
			return true
		}
	}
	return false
}

// handleOAuthRegister lets an app register itself, so a person only has to give it this server's
// address. Registering lets nobody in: a person still approves the app in the console.
func (s *Server) handleOAuthRegister(w http.ResponseWriter, r *http.Request) {
	if !s.clients.allow(s.client(r), clientsPerHour) {
		oauthError(w, http.StatusTooManyRequests, "too_many_requests", "too many apps registered from here; try again in an hour")
		return
	}
	var in struct {
		Name      string   `json:"client_name"`
		Redirects []string `json:"redirect_uris"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "the registration is not JSON")
		return
	}
	if len(in.Redirects) == 0 || len(in.Redirects) > 10 {
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "give between one and ten redirect_uris")
		return
	}
	for _, uri := range in.Redirects {
		if !redirectOK(uri) {
			oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", fmt.Sprintf("%q must be https, a port on this computer, or an app's own scheme", uri))
			return
		}
	}
	name := label(in.Name)
	if name == "" {
		name = "An App"
	}
	c, err := s.store.registerClient(name, in.Redirects)
	if err != nil {
		oauthError(w, http.StatusInternalServerError, "server_error", "could not register the app")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id": c.ID, "client_name": c.Name, "redirect_uris": c.Redirects, "client_id_issued_at": time.Now().Unix(),
		"token_endpoint_auth_method": "none", "grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
	})
}

// authRequest is what an app sends a person to the console with.
type authRequest struct {
	ClientID     string `json:"client_id"`
	Redirect     string `json:"redirect_uri"`
	ResponseType string `json:"response_type"`
	Challenge    string `json:"code_challenge"`
	Method       string `json:"code_challenge_method"`
	State        string `json:"state"`
	Scope        string `json:"scope"`
}

// checkAuthRequest finds the app a request is from, and refuses one that could not be answered safely: the
// person is only ever sent back to an address the app registered.
func (s *Server) checkAuthRequest(w http.ResponseWriter, q authRequest) (oauthClient, bool) {
	c, ok := s.store.oauthClient(q.ClientID)
	switch {
	case !ok:
		writeError(w, http.StatusBadRequest, "unknown_app", "this app is not registered here; connect from the app again")
	case !redirectAllowed(c.Redirects, q.Redirect):
		writeError(w, http.StatusBadRequest, "bad_redirect", "this app did not register the address it wants you sent back to")
	case q.ResponseType != "code" || q.Method != "S256" || len(q.Challenge) < 43 || len(q.Challenge) > 128:
		writeError(w, http.StatusBadRequest, "bad_request", "this app's request is not one context-drop takes (it needs response_type=code and an S256 code_challenge)")
	default:
		return c, true
	}
	return c, false
}

// returnsTo names where a person is sent back to, as the approval page shows it.
func returnsTo(redirect string) string {
	u, err := url.Parse(redirect)
	if err != nil {
		return redirect
	}
	switch {
	case u.Scheme == "http":
		return "This Computer"
	case u.Scheme != "https":
		return u.Scheme + "://"
	}
	return u.Host
}

// handleWebAuthorize shows the signed-in person which app is asking to connect.
func (s *Server) handleWebAuthorize(w http.ResponseWriter, r *http.Request, c webCaller) {
	q := r.URL.Query()
	req := authRequest{ClientID: q.Get("client_id"), Redirect: q.Get("redirect_uri"), ResponseType: q.Get("response_type"),
		Challenge: q.Get("code_challenge"), Method: q.Get("code_challenge_method"), State: q.Get("state"), Scope: q.Get("scope")}
	app, ok := s.checkAuthRequest(w, req)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"app": app.Name, "returns_to": returnsTo(req.Redirect), "access": defaultAccess(req.Scope)})
}

// handleWebAuthorizeDecide connects the app to one of the person's orgs, or turns it down, and says
// where to send the browser: back to the app, with a code it trades for its token. How much the app
// may do is what the person chose on the page, whatever the app asked for.
func (s *Server) handleWebAuthorizeDecide(w http.ResponseWriter, r *http.Request, c webCaller) {
	var in struct {
		authRequest
		Org     string `json:"org"`
		Access  string `json:"access"`
		Approve bool   `json:"approve"`
	}
	if !decode(w, r, &in) {
		return
	}
	app, ok := s.checkAuthRequest(w, in.authRequest)
	if !ok {
		return
	}
	back, _ := url.Parse(in.Redirect)
	q := back.Query()
	if in.State != "" {
		q.Set("state", in.State)
	}
	q.Set("iss", s.origin(r))
	if !in.Approve {
		q.Set("error", "access_denied")
		back.RawQuery = q.Encode()
		writeJSON(w, http.StatusOK, map[string]string{"redirect": back.String()})
		return
	}
	if in.Access == "" {
		in.Access = defaultAccess(in.Scope)
	}
	if accessRank[in.Access] == 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "access is one of "+strings.Join(accessLevels, ", "))
		return
	}
	code := authCode{ClientID: app.ID, Redirect: in.Redirect, Challenge: in.Challenge, Org: c.org, Machine: c.machine, Access: in.Access}
	if c.user != nil {
		if s.store.Role(in.Org, c.user.ID) == "" {
			writeError(w, http.StatusForbidden, "forbidden", "you are not in org "+in.Org)
			return
		}
		code.Org, code.UserID = in.Org, c.user.ID
	}
	tok, err := s.store.newAuthCode(code)
	if err != nil {
		storeError(w, err)
		return
	}
	q.Set("code", tok)
	back.RawQuery = q.Encode()
	writeJSON(w, http.StatusOK, map[string]string{"redirect": back.String()})
}

// handleOAuthToken trades a code a person approved, or a refresh token, for an app's tokens.
func (s *Server) handleOAuthToken(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "the request is not a form")
		return
	}
	f := r.PostForm
	var tok personalTokens
	switch f.Get("grant_type") {
	case "authorization_code":
		code, ok := s.store.takeAuthCode(f.Get("code"))
		challenge := sha256.Sum256([]byte(f.Get("code_verifier")))
		if !ok || code.ClientID != f.Get("client_id") || code.Redirect != f.Get("redirect_uri") ||
			subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(challenge[:])), []byte(code.Challenge)) != 1 {
			oauthError(w, http.StatusBadRequest, "invalid_grant", "the code was used, has expired, or was not made for this app")
			return
		}
		app, _ := s.store.oauthClient(code.ClientID)
		p, made, err := s.store.addPersonal(code.Org, code.UserID, code.Machine, app.Name, app.ID, code.Access)
		if err != nil {
			oauthError(w, http.StatusBadRequest, "invalid_grant", "whoever approved this is no longer in the org")
			return
		}
		tok = made
		s.log.Info("personal agent connected", "org", code.Org, "app", app.Name)
		s.record(r, code.Org, Event{Event: evPersonalAdded, Actor: s.speaksFor(p), Target: app.Name, Detail: code.Access})
	case "refresh_token":
		var ok bool
		if tok, ok = s.store.refreshPersonal(f.Get("refresh_token"), f.Get("client_id")); !ok {
			oauthError(w, http.StatusBadRequest, "invalid_grant", "this app was disconnected; connect it again")
			return
		}
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "use authorization_code or refresh_token")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"access_token": tok.Token, "token_type": "Bearer",
		"expires_in": int(personalAccessTTL.Seconds()), "refresh_token": tok.Refresh, "scope": tok.Access})
}

// speaksFor names who a personal agent acts for: the person, or the machine.
func (s *Server) speaksFor(p PersonalAgent) string {
	if p.userID != "" {
		return s.store.nameOf(p.userID)
	}
	return p.machine
}

// personalAgents lists the assistants a console session may see: a person their own, an owner
// everyone's, and a machine's session the ones made from that machine.
func (s *Server) personalAgents(org, role string, c webCaller) ([]PersonalAgent, error) {
	all, err := s.store.PersonalAgents(org)
	if err != nil {
		return nil, err
	}
	out := []PersonalAgent{}
	for _, p := range all {
		p.Mine = (c.user != nil && p.userID == c.user.ID) || (c.user == nil && p.userID == "" && p.machine == c.machine)
		if p.Mine || role == roleOwner {
			out = append(out, p)
		}
	}
	return out, nil
}

// handleWebPersonalLink makes a link that lets an assistant with a browser see the org as the person
// does. The link is shown once: only its hash is kept.
func (s *Server) handleWebPersonalLink(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	var in struct {
		Name   string `json:"name"`
		Access string `json:"access"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Access == "" {
		in.Access = AccessRead
	}
	if accessRank[in.Access] == 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "access is one of "+strings.Join(accessLevels, ", "))
		return
	}
	name := label(in.Name)
	if name == "" {
		name = "Personal Agent"
	}
	userID := ""
	if c.user != nil {
		userID = c.user.ID
	}
	p, tok, err := s.store.addPersonal(org, userID, c.machine, name, "", in.Access)
	if err != nil {
		storeError(w, err)
		return
	}
	s.record(r, org, Event{Event: evPersonalAdded, Actor: s.speaksFor(p), Target: name, Detail: in.Access})
	// The token rides in the fragment, which browsers never send, so it stays out of request logs.
	writeJSON(w, http.StatusCreated, map[string]string{"id": p.ID, "url": s.consoleOrigin(r) + "/agent#" + tok.Token})
}

// handleWebPersonalChange removes an assistant, or changes how much it may do. A person changes
// their own; an owner removes anyone's, and may lower someone else's access but not raise it.
func (s *Server) handleWebPersonalChange(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, role, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	list, err := s.personalAgents(org, role, c)
	if err != nil {
		storeError(w, err)
		return
	}
	var p *PersonalAgent
	for i := range list {
		if list[i].ID == r.PathValue("id") {
			p = &list[i]
		}
	}
	if p == nil {
		writeError(w, http.StatusNotFound, "not_found", "no such personal agent in "+org)
		return
	}
	actor := c.machine
	if c.user != nil {
		actor = c.user.Name
	}
	if r.Method == http.MethodDelete {
		if err := s.store.removePersonal(org, p.ID); err != nil {
			storeError(w, err)
			return
		}
		s.record(r, org, Event{Event: evPersonalRemoved, Actor: actor, Target: p.Name, Detail: p.By})
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var in struct {
		Access string `json:"access"`
	}
	if !decode(w, r, &in) {
		return
	}
	if accessRank[in.Access] == 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "access is one of "+strings.Join(accessLevels, ", "))
		return
	}
	if !p.Mine && accessRank[in.Access] > accessRank[p.Access] {
		writeError(w, http.StatusForbidden, "forbidden", "only "+p.By+" can let it do more")
		return
	}
	if err := s.store.setPersonalAccess(org, p.ID, in.Access); err != nil {
		storeError(w, err)
		return
	}
	s.record(r, org, Event{Event: evPersonalChanged, Actor: actor, Target: p.Name, Detail: in.Access})
	w.WriteHeader(http.StatusNoContent)
}
