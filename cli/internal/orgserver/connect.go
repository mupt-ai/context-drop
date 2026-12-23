package orgserver

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
	"contextdrop.dev/context-drop/internal/tailnet"
)

// An owner connects Slack or Linear from the dashboard in one click, the way any app connects
// another: the Connect button sends them to the provider's consent screen, and the provider sends them
// back to the extension's OAuth callback. That callback is at the server's public URL, which the
// provider has on file, so it hands the browser on to the dashboard's host (HandOff), and the
// dashboard finishes the connection and shows it.
//
// The state sent to the provider is sealed: it names the extension, the org, the owner, the browser
// that started it, and when it expires. Off a tailnet, the browser is a nonce in a cookie set when the
// owner clicked Connect, so a link someone else opens, or one opened again, finishes nothing. On a
// tailnet, where the console keeps no cookies, it is the owner's device.

const (
	// connectCookie holds the nonce while the owner is at the provider. It is Lax, not Strict, so the
	// browser sends it when the provider redirects back, and goes only to the path that finishes.
	connectCookie = "cd_connect"
	connectPath   = "/connect/done"
	connectTTL    = 10 * time.Minute
	// connectState starts every state the dashboard sends a provider. What follows is the sealed
	// grant in URL-safe base64, which survives a provider that hands it back unescaped ("+" would turn
	// into a space). Extensions' own states are standard base64 or hex, which never start with "cdc_".
	connectState = "cdc_"
	connectKind  = "connect"
)

// What the dashboard is told of a connection that came back: connectDone's #connections/NAME=OUTCOME.
const (
	connectOK        = "connected"
	connectCancelled = "cancelled" // the person said no at the provider
	connectExpired   = "expired"   // too late, or not the browser that started it
	connectNotOwner  = "owner"     // they are no longer an owner of the org
	connectTaken     = "taken"     // another org has the workspace
	connectFailed    = "failed"
)

func (s *Server) registerConnect(mux *http.ServeMux) {
	s.registerMCPWeb(mux)
	mux.HandleFunc("POST /api/connections/{name}/connect", s.webAPI(person, s.handleWebConnect))
	mux.HandleFunc("POST /api/connections/{name}/setup", s.webAPI(person, s.handleWebSetup))
	mux.HandleFunc("POST /api/connections/{name}/items/{item}/connect", s.webAPI(person, s.handleWebConnectItem))
	mux.HandleFunc("PUT /api/connections/{name}/apps/{app}/icon", s.webAPI(person, s.handleWebAppIcon))
	mux.HandleFunc("GET "+connectPath, s.console(s.handleConnectDone))
}

// itemConnecter is the extension named name, if one of the things it keeps can be connected from the dashboard.
func (s *Server) itemConnecter(name string) (extensionapi.Extension, extensionapi.ItemConnecter) {
	for _, e := range s.Extensions {
		if x, ok := e.(extensionapi.ItemConnecter); ok && e.Name() == name {
			return e, x
		}
	}
	return nil, nil
}

// connecter is the extension named name, if an owner can connect it from the dashboard.
func (s *Server) connecter(name string) (extensionapi.Extension, extensionapi.Connecter) {
	for _, e := range s.Extensions {
		if x, ok := e.(extensionapi.Connecter); ok && e.Name() == name {
			return e, x
		}
	}
	return nil, nil
}

// handleWebSetup sets a connection up with what an owner filled in on the dashboard (FeatureForm):
// for Slack, the org's own app, from a name and a configuration token. Connecting it is the next click.
func (s *Server) handleWebSetup(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, ok := s.owner(w, r, c, "sets it up")
	if !ok {
		return
	}
	name := r.PathValue("name")
	s.syncOrgExtensions(org)
	b, found := s.registry().Get(org, name)
	if !found || !b.Manifest().HasFeature(extensionapi.FeatureForm) {
		writeError(w, http.StatusNotFound, "not_found", "this server cannot set "+name+" up from the console")
		return
	}
	var in struct {
		Values map[string]string `json:"values"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "the form could not be read")
		return
	}
	if err := b.SetupForm(r.Context(), org, s.store.nameOf(c.user.ID), in.Values); err != nil {
		var perr *pool.Error
		if errors.As(err, &perr) {
			writeError(w, extensionapi.StatusFor(perr), perr.Code, perr.Message)
			return
		}
		writeError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

// appIconMax is the largest icon an owner uploads, in bytes.
const appIconMax = 4 << 20

// handleWebAppIcon gives one of the org's apps at a connection a new icon, from an owner on the dashboard
// (FeatureIcons): on Slack, the org's own app or an agent's bot. Nobody else gets as far as the
// provider, and the picture is sent on to it, not kept.
func (s *Server) handleWebAppIcon(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, ok := s.owner(w, r, c, "changes an app's icon")
	if !ok {
		return
	}
	name := r.PathValue("name")
	s.syncOrgExtensions(org)
	b, found := s.registry().Get(org, name)
	if !found || !b.Manifest().HasFeature(extensionapi.FeatureIcons) {
		writeError(w, http.StatusNotFound, "not_found", "this server cannot change an app's icon on "+name)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, appIconMax))
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		writeError(w, http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("an icon is at most %d MB", appIconMax>>20))
		return
	case err != nil:
		writeError(w, http.StatusBadRequest, "bad_request", "the icon did not arrive whole")
		return
	}
	if err := b.SetIcon(r.Context(), org, r.PathValue("app"), raw); err != nil {
		var perr *pool.Error
		if errors.As(err, &perr) {
			writeError(w, extensionapi.StatusFor(perr), perr.Code, perr.Message)
			return
		}
		writeError(w, http.StatusBadGateway, "failed", err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// connectGrant is what a state says.
type connectGrant struct {
	ext, org, user string
	// item is the one thing of the extension's being connected (ItemConnecter); empty for the org.
	item string
	// browser is a hash of the cookie's nonce, or on a tailnet the device's node ID.
	browser string
	expires time.Time
	// old says the owner clicked Connect on the host the dashboard used to be at (OldConsoleURL), where
	// the cookie is and where the provider's answer is handed on to.
	old bool
}

func (s *Server) sealConnect(g connectGrant) (string, error) {
	fields := []string{connectKind, g.ext, g.org, g.user, g.browser, strconv.FormatInt(g.expires.Unix(), 10), g.item}
	if g.old {
		fields = append(fields, "old")
	}
	sealed, err := s.store.Seal(strings.Join(fields, "\n"))
	if err != nil {
		return "", err
	}
	raw, err := base64.StdEncoding.DecodeString(sealed)
	return connectState + base64.RawURLEncoding.EncodeToString(raw), err
}

func (s *Server) openConnect(state string) (connectGrant, bool) {
	safe, ok := strings.CutPrefix(state, connectState)
	if !ok {
		return connectGrant{}, false
	}
	b, err := base64.RawURLEncoding.DecodeString(safe)
	if err != nil {
		return connectGrant{}, false
	}
	raw, err := s.store.Unseal(base64.StdEncoding.EncodeToString(b))
	if err != nil {
		return connectGrant{}, false
	}
	p := strings.Split(raw, "\n")
	if (len(p) != 7 && (len(p) != 8 || p[7] != "old")) || p[0] != connectKind {
		return connectGrant{}, false
	}
	exp, err := strconv.ParseInt(p[5], 10, 64)
	if err != nil {
		return connectGrant{}, false
	}
	return connectGrant{ext: p[1], org: p[2], user: p[3], browser: p[4], expires: time.Unix(exp, 0), item: p[6], old: len(p) == 8}, true
}

func (s *Server) connectCookie(r *http.Request, value string, age int) *http.Cookie {
	return &http.Cookie{Name: connectCookie, Value: value, Path: connectPath, MaxAge: age,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.secureCookies(r)}
}

// handleWebConnect answers an owner's click on Connect with where to approve it at the provider.
func (s *Server) handleWebConnect(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, ok := s.owner(w, r, c, "connects it")
	if !ok {
		return
	}
	name := r.PathValue("name")
	s.syncOrgExtensions(org)
	b, id, found := s.connection(org, name)
	if !found || !b.Manifest().HasFeature(extensionapi.FeatureConnect) {
		writeError(w, http.StatusNotFound, "not_found", "this server cannot connect "+name+" from the console")
		return
	}
	g := connectGrant{ext: id, org: org, user: c.user.ID, expires: time.Now().Add(connectTTL)}
	nonce, state, ok := s.startConnect(w, r, c, &g)
	if !ok {
		return
	}
	if m, is := b.(*mcpBinding); is {
		link, err := m.signIn(context.WithValue(r.Context(), mcpOriginKey{}, s.origin(r)), state)
		if err != nil {
			s.log.Warn("mcp sign-in not started", "org", org, "server", id, "err", err)
			writeError(w, http.StatusBadGateway, "failed", err.Error())
			return
		}
		s.sendToProvider(w, r, nonce, link)
		return
	}
	link, ok := b.ConnectURL(r.Context(), org, state)
	if !ok {
		writeError(w, http.StatusBadRequest, "unsupported", "this server cannot connect "+b.Manifest().Name+" from the console; use the command instead")
		return
	}
	s.sendToProvider(w, r, nonce, link)
}

// handleWebConnectItem answers a click on Connect for one thing an extension keeps, such as a hire,
// with where to approve it at the provider. The extension says who may.
func (s *Server) handleWebConnectItem(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, role, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	e, x := s.itemConnecter(r.PathValue("name"))
	item := r.PathValue("item")
	if x == nil || item == "" || strings.ContainsAny(item, "\n") {
		writeError(w, http.StatusNotFound, "not_found", "this server cannot connect that from the console")
		return
	}
	g := connectGrant{ext: e.Name(), org: org, user: c.user.ID, item: item, expires: time.Now().Add(connectTTL)}
	nonce, state, ok := s.startConnect(w, r, c, &g)
	if !ok {
		return
	}
	link, err := x.ConnectItem(r.Context(), extensionapi.WebCaller{Org: org, UserID: c.user.ID, Name: c.user.Name, Owner: role == roleOwner}, item, state)
	if err != nil {
		var perr *pool.Error
		if errors.As(err, &perr) {
			writeError(w, extensionapi.StatusFor(perr), perr.Code, perr.Message)
			return
		}
		writeError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	s.sendToProvider(w, r, nonce, link)
}

// startConnect binds g to the browser that asked, or on a tailnet the device, and seals it into the state
// for the provider. nonce is the cookie that binds it, empty on a tailnet; when not ok, it has answered.
func (s *Server) startConnect(w http.ResponseWriter, r *http.Request, c webCaller, g *connectGrant) (nonce, state string, ok bool) {
	if s.Tailnet {
		t, err := s.fromTailnet(r)
		if err != nil || t.user == nil || t.user.ID != c.user.ID {
			unavailable(w)
			return "", "", false
		}
		g.browser = t.id.NodeID
	} else {
		nonce = secret()
		g.browser = hash(nonce)
	}
	g.old = s.onOldConsole(r)
	state, err := s.sealConnect(*g)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed", err.Error())
		return "", "", false
	}
	return nonce, state, true
}

// sendToProvider answers a click on Connect with link, where the person approves, and the cookie that
// says this browser started it.
func (s *Server) sendToProvider(w http.ResponseWriter, r *http.Request, nonce, link string) {
	if nonce != "" {
		http.SetCookie(w, s.connectCookie(r, nonce, int(connectTTL.Seconds())))
	}
	writeJSON(w, http.StatusOK, map[string]string{"url": link})
}

// handOff sends a provider's callback for a connection started in the dashboard on to the dashboard's
// host, with its query (the code, the state, or the provider's error) as it came. A dashboard that
// moved has two hosts, and the answer goes to the one the owner clicked Connect on.
func (s *Server) handOff(w http.ResponseWriter, r *http.Request) bool {
	state := r.URL.Query().Get("state")
	if !strings.HasPrefix(state, connectState) {
		return false
	}
	to := s.consoleOrigin(r)
	if g, ok := s.openConnect(state); ok && g.old && s.OldConsoleURL != "" {
		to = s.OldConsoleURL
	}
	webHeaders(w)
	http.Redirect(w, r, to+connectPath+"?"+r.URL.RawQuery, http.StatusFound)
	return true
}

// handleConnectDone finishes a connection an owner started in the dashboard, and goes back to the
// org's Connections page with how it went.
func (s *Server) handleConnectDone(w http.ResponseWriter, r *http.Request) {
	webHeaders(w)
	http.SetCookie(w, s.connectCookie(r, "", -1))
	q := r.URL.Query()
	g, sealed := s.openConnect(q.Get("state"))
	back := func(outcome string) {
		to := "/#connections"
		if sealed {
			to = "/?org=" + url.QueryEscape(g.org) + "#connections/" + url.PathEscape(g.ext) + "=" + outcome
		}
		http.Redirect(w, r, to, http.StatusFound)
	}
	if sealed && g.item != "" {
		s.finishItem(w, r, g)
		return
	}
	if !sealed || time.Now().After(g.expires) || !s.sameBrowser(r, g) {
		back(connectExpired)
		return
	}
	if s.store.Role(g.org, g.user) != roleOwner {
		back(connectNotOwner)
		return
	}
	if q.Get("error") != "" || q.Get("code") == "" {
		back(connectCancelled)
		return
	}
	s.syncOrgExtensions(g.org)
	b, _, found := s.connection(g.org, g.ext)
	if !found || !b.Manifest().HasFeature(extensionapi.FeatureConnect) {
		back(connectFailed)
		return
	}
	if err := b.FinishConnect(r, g.org, s.store.nameOf(g.user), q.Get("code"), q.Get("state")); err != nil {
		if errors.Is(err, extensionapi.ErrTaken) {
			back(connectTaken)
			return
		}
		s.log.Warn("connection not made", "org", g.org, "extension", g.ext, "user", g.user, "err", err)
		back(connectFailed)
		return
	}
	s.log.Info("connected from the console", "org", g.org, "extension", g.ext, "user", g.user)
	back(connectOK)
}

// finishItem finishes connecting one thing an extension keeps, and goes back to its page in the dashboard
// with how it went: ITEMPAGE=OUTCOME.
func (s *Server) finishItem(w http.ResponseWriter, r *http.Request, g connectGrant) {
	q := r.URL.Query()
	e, x := s.itemConnecter(g.ext)
	back := func(outcome string) {
		to := "/?org=" + url.QueryEscape(g.org) + "#"
		if x != nil {
			to += x.ItemPage(g.item) + "=" + outcome
		}
		http.Redirect(w, r, to, http.StatusFound)
	}
	role := s.store.Role(g.org, g.user)
	switch {
	case x == nil:
		back(connectFailed)
	case time.Now().After(g.expires) || !s.sameBrowser(r, g):
		back(connectExpired)
	case role == "":
		back(extensionapi.ItemForbidden)
	case q.Get("error") != "" || q.Get("code") == "":
		back(connectCancelled)
	default:
		c := extensionapi.WebCaller{Org: g.org, UserID: g.user, Name: s.store.nameOf(g.user), Owner: role == roleOwner}
		refused := x.FinishItem(r, c, g.item, q.Get("state"), q.Get("code"))
		if refused == "" {
			s.log.Info("connected from the console", "org", g.org, "extension", e.Name(), "item", g.item, "user", g.user)
			refused = connectOK
		}
		back(refused)
	}
}

// sameBrowser reports whether the callback came to the browser, or on a tailnet the device, that
// started the connection, as the person who started it.
func (s *Server) sameBrowser(r *http.Request, g connectGrant) bool {
	if s.Tailnet {
		id, ok := tailnet.From(r.Context())
		if !ok || id.NodeID != g.browser {
			return false
		}
		t, err := s.tailnetCaller(r, id)
		return err == nil && t.user != nil && t.user.ID == g.user
	}
	ck, err := r.Cookie(connectCookie)
	return err == nil && subtle.ConstantTimeCompare([]byte(hash(ck.Value)), []byte(g.browser)) == 1
}
