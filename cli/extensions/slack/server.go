package slack

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/pool"
)

// Name is the extension's name and the capability a mod needs to use it.
const Name = "slack"

func init() {
	extensionapi.Register(Name, Build)
}

// Build constructs the in-process Slack extension from environment configuration.
func Build(_ context.Context, cfg extensionapi.BuildContext) (extensionapi.Extension, error) {
	clientID := strings.TrimSpace(cfg.Env("CONTEXT_DROP_SLACK_CLIENT_ID"))
	clientSecret := strings.TrimSpace(cfg.Env("CONTEXT_DROP_SLACK_CLIENT_SECRET"))
	signingSecret := strings.TrimSpace(cfg.Env("CONTEXT_DROP_SLACK_SIGNING_SECRET"))
	if !cfg.HasTokenKey {
		if clientID != "" {
			return nil, errors.New("slack needs CONTEXT_DROP_TOKEN_KEY to store tokens")
		}
		return nil, nil
	}
	if clientID != "" && (clientSecret == "" || signingSecret == "") {
		return nil, errors.New("slack needs CONTEXT_DROP_SLACK_CLIENT_SECRET and CONTEXT_DROP_SLACK_SIGNING_SECRET with CONTEXT_DROP_SLACK_CLIENT_ID")
	}
	return &Ext{
		ClientID:       clientID,
		ClientSecret:   clientSecret,
		SigningSecret:  signingSecret,
		API:            strings.TrimRight(strings.TrimSpace(cfg.Env("CONTEXT_DROP_SLACK_API_URL")), "/"),
		Classify:       NewClassifier(cfg.Model),
		Relevant:       NewRelevance(cfg.Model),
		ManagedInstall: cfg.Env("CONTEXT_DROP_SLACK_MANAGED_INSTALL") == "1",
	}, nil
}

// Ext is the server's Slack extension. Each org has a Slack app of its own, which `slack setup` makes
// from a configuration token: it is the org's, with the name it chose, and each agent's bot is made with
// the same token. A server may still hold a shared app (ClientID, ClientSecret, SigningSecret) for orgs
// that installed it before every org had its own: they keep it until they run setup, and no org installs
// it new.
type Ext struct {
	ClientID      string
	ClientSecret  string
	SigningSecret string
	// API is the Slack Web API base; empty means slack.com.
	API string
	// Classify reports whether a person's message is only a question, for orgs in auto mode. Nil
	// means auto mode queues every message.
	Classify func(ctx context.Context, text string) (bool, error)
	// Relevant reports whether a message nobody tagged is for an agent that may hear it, and if not, a
	// reason why not, counted with the others (see hear.go). Nil means agents hear a channel only when
	// someone addresses them.
	Relevant func(ctx context.Context, l extensionapi.Listener, text string) (hear bool, why string, err error)
	// ManagedInstall has new bots tried with apps.managedInstall (no OAuth click) before the install
	// link. Only apps Slack's partner program enrolled may; see bots.go.
	ManagedInstall bool
	// HeardEvery is how often each org's count of the channel messages agents heard and did not, by
	// reason, is logged; zero means once a minute.
	HeardEvery time.Duration

	host  extensionapi.Host
	shost SlackHost
	heard tally
	// ready is set once Register has loaded the extension's state.
	ready bool

	cacheMu sync.Mutex
	names   map[string]string // org|kind|key → value: channel names → IDs, user IDs → names

	iconMu sync.Mutex
	icons  map[string]shownIcon // org|app ID → the picture a bot shows, as Slack said it lately
	// iconsSet counts the icons given each bot (org|app ID): what Slack said before one is not kept after.
	iconsSet map[string]int
}

// Name implements extensionapi.Extension.
func (e *Ext) Name() string { return Name }

// Capabilities implements extensionapi.Capable.
func (e *Ext) Capabilities() []string { return []string{Name} }

// HandleMethod implements extensionapi.MethodHandler.
func (e *Ext) HandleMethod(w http.ResponseWriter, r *http.Request, c extensionapi.Caller, method string) bool {
	switch method {
	case "read":
		e.handleRead(w, r, c)
		return true
	case "api":
		e.handleAPI(w, r, c)
		return true
	case "status":
		e.handleStatus(w, r, c)
		return true
	case "connect":
		e.handleConnect(w, r, c)
		return true
	case "setup":
		e.handleSetup(w, r, c)
		return true
	case "install":
		e.handleInstall(w, r, c)
		return true
	case "uninstall":
		e.handleUninstall(w, r, c)
		return true
	case "members":
		e.handleMembers(w, r, c)
		return true
	case "restrict":
		e.handleRestrict(w, r, c)
		return true
	case "mode":
		e.handleMode(w, r, c)
		return true
	case "bots":
		e.handleBots(w, r, c)
		return true
	case "message_slack", "read_slack":
		e.handleHireToolMethod(w, r, c, method)
		return true
	}
	return false
}

// Owns reports whether a target is a Slack one: "#channel", "@person", or "slack:CHANNEL/TS".
func (e *Ext) Owns(target string) bool { return IsTarget(target) }

// IsTarget reports whether a send target names people on Slack.
func IsTarget(t string) bool {
	return strings.HasPrefix(t, "#") || strings.HasPrefix(t, "@") || strings.HasPrefix(t, "slack:")
}

func (e *Ext) publicURL() string {
	if e.shost != nil {
		return strings.TrimRight(e.shost.PublicURL(), "/")
	}
	return ""
}

func (e *Ext) log() *slog.Logger {
	if e.shost != nil {
		if l := e.shost.Log(); l != nil {
			return l
		}
	}
	return slog.Default()
}

func (e *Ext) seal(plain string) (string, error) {
	if e.host == nil {
		return "", errors.New("no token key is configured")
	}
	return e.host.Seal(plain)
}

func (e *Ext) unseal(sealed string) (string, error) {
	if e.host == nil {
		return "", errors.New("no token key is configured")
	}
	return e.host.Unseal(sealed)
}

func (e *Ext) redirect() string {
	return e.publicURL() + "/v1/slack/oauth"
}

// Register implements extensionapi.Extension for bundled in-process operation.
func (e *Ext) Register(mux *http.ServeMux, h extensionapi.Host) error {
	e.host = h
	e.shost = newInProcessHost(h)
	if err := e.index(); err != nil {
		return err
	}
	e.ready = true
	e.Public(mux)
	// A person's browser opens these, and that person can reach the server: on a tailnet, they are on it.
	mux.HandleFunc("GET /v1/slack/oauth", e.handleOAuth)
	mux.HandleFunc("GET /v1/slack/link", e.handleLink)
	mux.HandleFunc("POST /v1/{org}/slack/connect", h.Authed(e.handleConnect))
	mux.HandleFunc("POST /v1/{org}/slack/setup", h.Authed(e.handleSetup))
	mux.HandleFunc("POST /v1/{org}/slack/install", h.Authed(e.handleInstall))
	mux.HandleFunc("POST /v1/{org}/slack/uninstall", h.Authed(e.handleUninstall))
	mux.HandleFunc("POST /v1/{org}/slack/status", h.Authed(e.handleStatus))
	mux.HandleFunc("POST /v1/{org}/slack/members", h.Authed(e.handleMembers))
	mux.HandleFunc("POST /v1/{org}/slack/restrict", h.Authed(e.handleRestrict))
	mux.HandleFunc("POST /v1/{org}/slack/mode", h.Authed(e.handleMode))
	mux.HandleFunc("POST /v1/{org}/slack/read", h.Authed(e.handleRead))
	mux.HandleFunc("POST /v1/{org}/slack/api", h.Authed(e.handleAPI))
	mux.HandleFunc("POST /v1/{org}/slack/bots", h.Authed(e.handleBots))
	return nil
}

// Public implements extensionapi.Publisher: Slack's servers deliver events, and fetch the pictures
// agents post under.
func (e *Ext) Public(mux *http.ServeMux) {
	if !e.ready {
		return
	}
	mux.HandleFunc("POST /v1/slack/events", e.handleEvents)
	mux.HandleFunc("POST /v1/slack/events/{org}", e.handleOrgEvents)
	mux.HandleFunc("POST /v1/slack/bots/events/{app}", e.handleBotEvents)
	mux.HandleFunc("GET /v1/slack/bots/approve", e.handleBotApprove)
	mux.HandleFunc("GET /v1/slack/icons/{name}", handleIcon)
}

func (e *Ext) cached(org, kind, key string) (string, bool) {
	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()
	v, ok := e.names[org+"|"+kind+"|"+key]
	return v, ok
}

func (e *Ext) remember(org, kind, key, value string) {
	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()
	if e.names == nil {
		e.names = map[string]string{}
	}
	e.names[org+"|"+kind+"|"+key] = value
}

// seenEvent reports whether an event was handled already, by any server, and marks it handled.
func (e *Ext) seenEvent(id string) bool { return !e.host.Once(Name, id) }

// client is the org's Web API client.
func (e *Ext) client(org string) (Client, Workspace, *pool.Error) {
	in, tok, err := e.workspace(org)
	if errors.Is(err, ErrNotInstalled) {
		return Client{}, in, pool.Errorf("not_found", "%v", err)
	}
	if err != nil {
		return Client{}, in, pool.Errorf("internal", "%v", err)
	}
	return Client{Token: tok, Base: e.API}, in, nil
}

func asPoolError(err error) *pool.Error {
	var se *Error
	if errors.As(err, &se) {
		code := "bad_request"
		switch se.Code {
		case "channel_not_found", "users_not_found", "user_not_found", "thread_not_found", "message_not_found":
			code = "not_found"
		case "not_in_channel", "missing_scope", "not_allowed_token_type", "restricted_action":
			code = "forbidden"
		}
		return pool.Errorf(code, "%v", err)
	}
	var pe *pool.Error
	if errors.As(err, &pe) {
		return pe
	}
	return pool.Errorf("internal", "%v", err)
}

// ── install ─────────────────────────────────────────────────────────────────

// state seals what an OAuth round trip is for ("install" a workspace, "connect" a person, or "bot"),
// the org and machine (or appID) that asked, and when the request expires, so Slack hands it back
// unchanged and unread.
func (e *Ext) state(kind, org, machine string, exp time.Time) (string, error) {
	return extensionapi.SealState(e.host, exp, kind, org, machine)
}

func (e *Ext) checkState(state string) (kind, org, machine string, ok bool) {
	f, ok := extensionapi.OpenState(e.host, state, 3)
	if !ok {
		return "", "", "", false
	}
	return f[0], f[1], f[2], true
}

// installURL is where a person approves installing the org's app into its workspace.
func (e *Ext) installURL(org, machine string) (string, *pool.Error) {
	app, err := e.appFor(org)
	if err == nil && !app.Own && !e.onShared(org) {
		err = ErrNoApp
	}
	if errors.Is(err, ErrNoApp) {
		return "", pool.Errorf("not_found", "%v", err)
	}
	if err != nil {
		return "", pool.Errorf("internal", "%v", err)
	}
	state, err := e.state("install", org, machine, time.Now().Add(30*time.Minute))
	if err != nil {
		return "", pool.Errorf("internal", "%v", err)
	}
	return AuthorizeURL(app.ClientID, e.redirect(), state), nil
}

func (e *Ext) handleInstall(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	link, perr := e.installURL(c.Org, c.Machine)
	if perr != nil {
		extensionapi.Fail(w, perr)
		return
	}
	// The link is what connects a workspace, so an owner approves before the machine gets it.
	if !e.shost.Approved(w, r, c, Name+".connect", "install") {
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, map[string]string{"url": link})
}

func (e *Ext) handleOAuth(w http.ResponseWriter, r *http.Request) {
	if e.shost.HandOff(w, r) {
		return
	}
	page := func(status int, title, body string) {
		extensionapi.Page(w, status, title, "<p>"+html.EscapeString(body)+"</p>")
	}
	if msg := r.URL.Query().Get("error"); msg != "" {
		page(http.StatusBadRequest, "Not connected", "Slack said: "+msg)
		return
	}
	kind, org, machine, ok := e.checkState(r.URL.Query().Get("state"))
	if !ok {
		page(http.StatusBadRequest, "Link expired", "Run the command again for a fresh link.")
		return
	}
	if kind == "connect" {
		e.finishConnect(w, r, org, machine)
		return
	}
	if kind == "bot" {
		e.finishBotInstall(w, r, org, machine) // a bot's state carries its app ID where the machine goes
		return
	}
	team, linked, err := e.installFrom(r, org, machine, r.URL.Query().Get("code"))
	if err != nil {
		page(http.StatusConflict, "Not connected", err.Error())
		return
	}
	if linked != "" {
		linked = " You (" + linked + ") are linked, so agents can reach you."
	}
	page(http.StatusOK, "Slack connected", fmt.Sprintf("Workspace %s is connected to org %s.%s Anyone in the workspace can now answer agents. You can close this tab.", team, org, linked))
}

// installFrom trades an install's code for the bot token in the workspace it was approved in, and
// connects the org to it, as by: a machine, or a person in the dashboard. Whoever approved it in Slack
// is linked too, so they can answer agents right away; it returns their name, and the workspace's.
func (e *Ext) installFrom(r *http.Request, org, by, code string) (team, linked string, err error) {
	app, err := e.appFor(org)
	if err != nil {
		return "", "", err
	}
	got, err := Exchange(r.Context(), e.API, app.ClientID, app.ClientSecret, code, e.redirect())
	if err != nil {
		return "", "", err
	}
	in := Workspace{Org: org, TeamID: got.TeamID, TeamName: got.TeamName, BotUserID: got.BotUserID, InstalledBy: by}
	if app.Own {
		in.AppID = app.AppID
		if in.SigningSealed, err = e.seal(app.SigningSecret); err != nil {
			return "", "", err
		}
	}
	if err := e.install(r.Context(), in, got.Token); err != nil {
		return "", "", err
	}
	e.log().Info("slack connected", "org", org, "team", got.TeamID, "by", by)
	e.shost.Connection(r.Context(), r, org, by, "Slack", got.TeamName, true)
	if got.InstallerID != "" {
		name := e.userName(r.Context(), Client{Token: got.Token, Base: e.API}, org, got.InstallerID)
		if err := e.addMember(Member{Org: org, UserID: got.InstallerID, Name: name, AddedBy: by}); err == nil {
			linked = name
		}
	}
	return got.TeamName, linked, nil
}

// ConnectURL implements extensionapi.Connecter. An owner installs the org's own app from the dashboard
// when setup made it and the workspace doesn't have it yet.
func (e *Ext) ConnectURL(org, state string) (string, bool) {
	if !e.canInstall(org) {
		return "", false
	}
	app, err := e.appFor(org)
	if err != nil {
		return "", false
	}
	return AuthorizeURL(app.ClientID, e.redirect(), state), true
}

// FinishConnect implements extensionapi.Connecter.
func (e *Ext) FinishConnect(r *http.Request, org, by, code string) error {
	_, _, err := e.installFrom(r, org, by, code)
	return err
}

// canInstall reports whether the org has its own app that its workspace has not installed.
func (e *Ext) canInstall(org string) bool {
	st, err := e.get(org)
	if err != nil || st.App == nil {
		return false
	}
	return len(st.Installs) == 0 || st.Installs[0].AppID != st.App.AppID
}

// onShared reports whether the org's workspace has the server's shared app, from before every org had its
// own: it may install that again, until it runs `slack setup`.
func (e *Ext) onShared(org string) bool {
	st, err := e.get(org)
	return err == nil && e.ClientID != "" && st.App == nil && len(st.Installs) > 0 && st.Installs[0].AppID == ""
}

func (e *Ext) handleUninstall(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	var in struct {
		App bool `json:"app"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&in); err != nil && !errors.Is(err, io.EOF) {
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	// Forgetting the org's own app is a different change from disconnecting: an approval for one is not
	// one for the other.
	binding := ""
	if in.App {
		binding = "app"
	}
	if !e.shost.Approved(w, r, c, Name+".disconnect", binding) {
		return
	}
	if err := e.uninstall(c.Org, in.App); err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	e.shost.Connection(r.Context(), r, c.Org, c.Machine, "Slack", "", false)
	extensionapi.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// Disconnect takes the org's workspace away, as `slack uninstall` does.
func (e *Ext) Disconnect(_ context.Context, org string) (bool, error) {
	_, _, err := e.workspace(org)
	if errors.Is(err, ErrNotInstalled) {
		return false, nil
	}
	return true, e.uninstall(org, false)
}

// Status is what `slack status` returns.
type Status struct {
	Configured bool `json:"configured"`
	// AppID and AppName are set when the org has its own app (`slack setup`); otherwise it uses the
	// server's shared app, if the server has one. InstalledAppID is the own app the workspace has
	// installed, empty for the shared app; it differs from AppID until a new app is installed.
	AppID          string    `json:"app_id,omitempty"`
	AppName        string    `json:"app_name,omitempty"`
	InstalledAppID string    `json:"installed_app_id,omitempty"`
	InstalledAt    time.Time `json:"installed_at,omitzero"`
	Installed      bool      `json:"installed"`
	Team           string    `json:"team,omitempty"`
	TeamID         string    `json:"team_id,omitempty"`
	BotUserID      string    `json:"bot_user_id,omitempty"`
	Restricted     bool      `json:"restricted"`
	Mode           string    `json:"mode"`
	// Classifier says whether the server can tell questions from tasks, which auto mode needs.
	Classifier bool `json:"classifier"`
	// BotsReady says the server has the org's configuration token, so it can make agents' bots.
	BotsReady bool     `json:"bots_ready"`
	Members   []Member `json:"members"`
}

func (e *Ext) handleStatus(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	st, err := e.get(c.Org)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	if e.forgetGoneApp(r.Context(), c.Org, false) != "" {
		st, _ = e.get(c.Org)
	}
	out := Status{Configured: st.App != nil || e.onShared(c.Org), BotsReady: st.BotConfig != nil, Members: e.members(c.Org)}
	if st.App != nil {
		out.AppID, out.AppName = st.App.AppID, st.App.Name
	}
	if in, _, err := e.workspace(c.Org); err == nil {
		out.Installed, out.Team, out.TeamID, out.BotUserID = true, in.TeamName, in.TeamID, in.BotUserID
		out.InstalledAt, out.InstalledAppID = in.InstalledAt, in.AppID
		out.Restricted = in.Restricted
		out.Mode = modeOf(in)
	} else if st.Policy != nil {
		// The app the install was of is gone; who reaches agents holds until the org installs again.
		out.Restricted, out.Mode = st.Policy.Restricted, modeOf(Workspace{Mode: st.Policy.Mode})
	}
	out.Classifier = e.Classify != nil
	extensionapi.WriteJSON(w, http.StatusOK, out)
}

// handleRestrict turns the linked-members-only rule on or off. Only machines may change who reaches agents.
func (e *Ext) handleRestrict(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	var in struct {
		Restricted bool `json:"restricted"`
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	if err := e.setRestricted(c.Org, in.Restricted); err != nil {
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, map[string]bool{"restricted": in.Restricted})
}

// handleMode sets what people's messages to agents become. Only machines may change it.
func (e *Ext) handleMode(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	var in struct {
		Mode string `json:"mode"`
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	if !ValidMode(in.Mode) {
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("mode %q is not send or auto", in.Mode))
		return
	}
	if err := e.setMode(c.Org, in.Mode); err != nil {
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, map[string]any{"mode": in.Mode, "classifier": e.Classify != nil})
}

func modeOf(in Workspace) string {
	if in.Mode == "" {
		return ModeSend
	}
	return in.Mode
}

// handleMembers links and unlinks the Slack users whose DMs and thread replies reach agents. Only
// machines may change it: who can prompt the org's agents is not a mod's call.
func (e *Ext) handleMembers(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	var in struct {
		Op   string `json:"op"` // add, remove, list
		User string `json:"user"`
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	if in.Op == "" || in.Op == "list" {
		extensionapi.WriteJSON(w, http.StatusOK, e.members(c.Org))
		return
	}
	cl, _, perr := e.client(c.Org)
	if perr != nil {
		extensionapi.Fail(w, perr)
		return
	}
	id, name, err := e.findUser(r.Context(), cl, c.Org, in.User)
	if err != nil {
		extensionapi.Fail(w, asPoolError(err))
		return
	}
	switch in.Op {
	case "add":
		m := Member{Org: c.Org, UserID: id, Name: name, AddedBy: c.Machine}
		if err := e.addMember(m); err != nil {
			extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
			return
		}
		extensionapi.WriteJSON(w, http.StatusOK, m)
	case "remove":
		ok, err := e.removeMember(c.Org, id)
		if err != nil {
			extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
			return
		}
		if !ok {
			extensionapi.WriteError(w, http.StatusNotFound, "not_found", name+" is not linked to this org")
			return
		}
		extensionapi.WriteJSON(w, http.StatusOK, map[string]string{"user_id": id, "name": name})
	default:
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "op is add, remove, or list")
	}
}

// ── finding people and channels ─────────────────────────────────────────────

var (
	userID    = regexp.MustCompile(`^[UW][A-Z0-9]{6,}$`)
	channelID = regexp.MustCompile(`^[CGD][A-Z0-9]{6,}$`)
)

// findUser resolves "@handle", "@email", or a user ID to a user ID and display name.
func (e *Ext) findUser(ctx context.Context, cl Client, org, who string) (id, name string, err error) {
	who = strings.TrimPrefix(strings.TrimSpace(who), "@")
	if who == "" {
		return "", "", pool.Errorf("bad_request", "name a Slack user: @handle, @email, or a user ID")
	}
	if userID.MatchString(who) {
		return who, e.userName(ctx, cl, org, who), nil
	}
	if strings.Contains(who, "@") {
		raw, err := cl.Get(ctx, "users.lookupByEmail", url.Values{"email": {who}})
		if err != nil {
			return "", "", err
		}
		var out struct{ User user }
		if err := json.Unmarshal(raw, &out); err != nil {
			return "", "", err
		}
		return out.User.ID, out.User.display(), nil
	}
	if id, ok := e.cached(org, "handle", strings.ToLower(who)); ok {
		return id, e.userName(ctx, cl, org, id), nil
	}
	cursor := ""
	for {
		q := url.Values{"limit": {"200"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		raw, err := cl.Get(ctx, "users.list", q)
		if err != nil {
			return "", "", err
		}
		var page struct {
			Members  []user `json:"members"`
			Metadata struct {
				NextCursor string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return "", "", err
		}
		for _, u := range page.Members {
			if u.Deleted {
				continue
			}
			for _, n := range []string{u.Name, u.Profile.DisplayName, u.Profile.RealName} {
				if n != "" && strings.EqualFold(n, who) {
					e.remember(org, "handle", strings.ToLower(who), u.ID)
					e.remember(org, "user", u.ID, u.display())
					return u.ID, u.display(), nil
				}
			}
		}
		if cursor = page.Metadata.NextCursor; cursor == "" {
			return "", "", pool.Errorf("not_found", "no Slack user named %s", who)
		}
	}
}

type user struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Deleted bool   `json:"deleted"`
	Profile struct {
		DisplayName string `json:"display_name"`
		RealName    string `json:"real_name"`
	} `json:"profile"`
}

func (u user) display() string {
	for _, n := range []string{u.Profile.DisplayName, u.Profile.RealName, u.Name} {
		if n != "" {
			return n
		}
	}
	return u.ID
}

// userName is a user's display name, or their ID when it cannot be looked up.
func (e *Ext) userName(ctx context.Context, cl Client, org, id string) string {
	if n, ok := e.cached(org, "user", id); ok {
		return n
	}
	raw, err := cl.Get(ctx, "users.info", url.Values{"user": {id}})
	if err != nil {
		return id
	}
	var out struct{ User user }
	if json.Unmarshal(raw, &out) != nil {
		return id
	}
	e.remember(org, "user", id, out.User.display())
	return out.User.display()
}

// findChannel resolves "#name" or a channel ID to a channel ID.
func (e *Ext) findChannel(ctx context.Context, cl Client, org, name string) (string, error) {
	name = strings.TrimPrefix(strings.TrimSpace(name), "#")
	if channelID.MatchString(name) {
		return name, nil
	}
	if id, ok := e.cached(org, "channel", name); ok {
		return id, nil
	}
	cursor := ""
	for {
		q := url.Values{"limit": {"1000"}, "exclude_archived": {"true"}, "types": {"public_channel,private_channel"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		raw, err := cl.Get(ctx, "conversations.list", q)
		if err != nil {
			return "", err
		}
		var page struct {
			Channels []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"channels"`
			Metadata struct {
				NextCursor string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return "", err
		}
		for _, ch := range page.Channels {
			e.remember(org, "channel", ch.Name, ch.ID)
			if ch.Name == name {
				return ch.ID, nil
			}
		}
		if cursor = page.Metadata.NextCursor; cursor == "" {
			return "", pool.Errorf("not_found", "no Slack channel #%s the app can see (invite it, or check the name)", name)
		}
	}
}

// reachOf is a conversation as an extension that limits where machines reach is told of it.
func (e *Ext) reachOf(org string, conv conversation, read bool) extensionapi.Reach {
	tool := "message_slack"
	if read {
		tool = "read_slack"
	}
	r := extensionapi.Reach{Kind: Name, Tool: tool, Channel: conv.channel, User: conv.user, Read: read}
	if m, ok := e.Member(org, conv.user); ok && conv.user != "" {
		r.UserMachine = m.AddedBy
	}
	return r
}

// conversation is a resolved Slack target.
type conversation struct {
	channel string
	thread  string // the thread's root ts, if the target is a thread
	dm      bool
	user    string // the person, for a DM opened by naming them
}

// resolve turns a send or read target into a conversation: "#channel", "@person" (their DM with the
// app), a channel ID, or "slack:CHANNEL[/TS]".
func (e *Ext) resolve(ctx context.Context, cl Client, org, target string) (conversation, error) {
	target = strings.TrimSpace(target)
	switch {
	case strings.HasPrefix(target, "slack:"):
		ch, ts, _ := strings.Cut(strings.TrimPrefix(target, "slack:"), "/")
		if !channelID.MatchString(ch) {
			return conversation{}, pool.Errorf("bad_request", "%q is not a Slack thread like slack:C0123ABCD/1700000000.000100", target)
		}
		return conversation{channel: ch, thread: ts, dm: strings.HasPrefix(ch, "D")}, nil
	case strings.HasPrefix(target, "@"):
		id, _, err := e.findUser(ctx, cl, org, target)
		if err != nil {
			return conversation{}, err
		}
		if ch, ok := e.cached(org, "dm", id); ok {
			return conversation{channel: ch, dm: true, user: id}, nil
		}
		raw, err := cl.Call(ctx, "conversations.open", map[string]any{"users": id})
		if err != nil {
			return conversation{}, err
		}
		var out struct {
			Channel struct {
				ID string `json:"id"`
			} `json:"channel"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return conversation{}, err
		}
		e.remember(org, "dm", id, out.Channel.ID)
		return conversation{channel: out.Channel.ID, dm: true, user: id}, nil
	default:
		ch, err := e.findChannel(ctx, cl, org, target)
		return conversation{channel: ch, dm: strings.HasPrefix(ch, "D")}, err
	}
}

// icons are the pictures agents post under, one per harness, named <kind>.png.
//
//go:embed icons/*.png
var icons embed.FS

// iconVersion changes when the icons do, since Slack caches a picture by its URL.
const iconVersion = "1"

// agentIcon is the picture an agent posts under: its harness's, so people see at a glance which kind of
// agent wrote, or its machine's photo for a harness with no picture here. It is "" for no agent.
func (e *Ext) agentIcon(ctx context.Context, org, agent string) string {
	machine, session, ok := pool.SplitID(agent)
	if !ok {
		return ""
	}
	if icon := e.iconURL(agents.KindOf(session)); icon != "" {
		return icon
	}
	return e.shost.MachinePhoto(ctx, org, machine)
}

// iconURL is where Slack fetches the picture for an agent kind, or "" when there is none or Slack
// could not reach this server.
func (e *Ext) iconURL(kind string) string {
	base := e.publicURL()
	if kind == "" || !strings.HasPrefix(base, "https://") {
		return ""
	}
	if _, err := icons.Open("icons/" + kind + ".png"); err != nil {
		return ""
	}
	return base + "/v1/slack/icons/" + kind + ".png?v=" + iconVersion
}

// maxUsername is the longest name Slack shows a message under.
const maxUsername = 80

// agentUsername is the name an agent posts under through the org's app: its name and the machine it runs
// on, "fix login (laptop)", so two agents of the same name on different machines can be told apart. An
// agent with no name goes by its harness and session. A hire's address already names it, so
// it gets no machine.
func agentUsername(name, agent string) string {
	machine, session, ok := pool.SplitID(agent)
	name = strings.Join(strings.Fields(name), " ")
	if name == "" {
		name = strings.TrimSpace(agents.KindOf(session) + " " + session)
	}
	if ok && !pool.IsAgentMachine(machine) && !strings.HasSuffix(name, "("+machine+")") {
		suffix := " (" + machine + ")"
		if r := []rune(name); len(r)+len([]rune(suffix)) > maxUsername {
			name = strings.TrimSpace(string(r[:max(0, maxUsername-len([]rune(suffix)))]))
		}
		name += suffix
	}
	if r := []rune(name); len(r) > maxUsername {
		name = string(r[:maxUsername])
	}
	return name
}

// customized says whether a post sets the name or picture it shows, which needs chat:write.customize.
func customized(args map[string]any) bool {
	_, named := args["username"]
	_, pictured := args["icon_url"]
	return named || pictured
}

// postMessage posts args. An install from before the app asked for chat:write.customize may be refused a
// name or picture of the post's own: then the post goes under the app's, rather than not at all.
func postMessage(ctx context.Context, cl Client, args map[string]any) (json.RawMessage, error) {
	raw, err := cl.Call(ctx, "chat.postMessage", args)
	var se *Error
	if errors.As(err, &se) && se.Code == "missing_scope" && customized(args) {
		delete(args, "username")
		delete(args, "icon_url")
		raw, err = cl.Call(ctx, "chat.postMessage", args)
	}
	return raw, err
}

func handleIcon(w http.ResponseWriter, r *http.Request) {
	b, err := icons.ReadFile("icons/" + r.PathValue("name"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(b)
}

// replyLine tells an agent how to answer a person's message at to. A message at the top of a DM is
// answered at the top, as a person would; a thread under it is there for the agent to choose.
func replyLine(to string, topOfDM bool, ev event) string {
	line := "Reply to them with: cdrop reply " + to + ` "..."`
	if topOfDM {
		line += " (or cdrop reply " + ref(ev.Channel, ev.TS) + ` "..." to answer in a thread under their message)`
	}
	return line
}

func ref(channel, ts string) string {
	if ts == "" {
		return "slack:" + channel
	}
	return "slack:" + channel + "/" + ts
}

// ── send and read ───────────────────────────────────────────────────────────

// Send posts a message for people. When an agent sends, replies in the thread it starts (or
// continues), and in a DM it opens, are routed back to that agent.
func (e *Ext) Send(ctx context.Context, c extensionapi.Caller, target, text, from, replyTo string) (pool.SendResult, *pool.Error) {
	if b, tok, ok := e.botFor(c.Org, replyTo); ok {
		return e.sendAsBot(ctx, c.Org, b, tok, target, text, replyTo)
	}
	cl, _, perr := e.client(c.Org)
	if perr != nil {
		return pool.SendResult{}, perr
	}
	conv, err := e.resolve(ctx, cl, c.Org, target)
	if err != nil {
		return pool.SendResult{}, asPoolError(err)
	}
	if err := e.shost.MayReach(ctx, c.Org, c.Machine, e.reachOf(c.Org, conv, false)); err != nil {
		return pool.SendResult{}, pool.Errorf("forbidden", "%v", err)
	}
	said := text
	args := map[string]any{"channel": conv.channel, "text": text, "unfurl_links": false, "unfurl_media": false}
	if e.shost.AsApp(ctx, c.Org, replyTo) {
		// The org's front agent is who people talk to when they message the app, so it posts as the app
		// itself: under the app's name and picture, with nothing added.
	} else {
		if replyTo != "" {
			text += "\n\n_— agent `" + replyTo + "`; reply in this thread to answer_"
		} else {
			text += "\n\n_— " + from + "_"
		}
		// Each sender posts under its own name, so several agents in one DM or thread can be told apart.
		// An agent's name is the one it has as it posts, so it follows what the agent is doing, with the
		// machine it is on. Without the chat:write.customize scope the footer still names the sender.
		args["text"], args["username"] = text, from
		if replyTo != "" {
			args["username"] = agentUsername(from, replyTo)
		}
		if icon := e.agentIcon(ctx, c.Org, replyTo); icon != "" {
			args["icon_url"] = icon
		}
	}
	if conv.thread != "" {
		args["thread_ts"] = conv.thread
	}
	raw, err := postMessage(ctx, cl, args)
	var se *Error
	if errors.As(err, &se) && se.Code == "not_in_channel" && strings.HasPrefix(conv.channel, "C") {
		// A public channel the app is not in yet: join it and try once more.
		if _, jerr := cl.Call(ctx, "conversations.join", map[string]any{"channel": conv.channel}); jerr == nil {
			raw, err = postMessage(ctx, cl, args)
		}
	}
	if err != nil {
		return pool.SendResult{}, asPoolError(err)
	}
	var posted struct {
		Channel string `json:"channel"`
		TS      string `json:"ts"`
	}
	if err := json.Unmarshal(raw, &posted); err != nil {
		return pool.SendResult{}, pool.Errorf("internal", "%v", err)
	}
	root := conv.thread
	if root == "" {
		root = posted.TS
	}
	if replyTo != "" {
		if err := e.route(c.Org, posted.Channel, root, replyTo); err != nil {
			e.log().Warn("slack route", "err", err)
		}
		if conv.dm {
			if err := e.route(c.Org, posted.Channel, "", replyTo); err != nil {
				e.log().Warn("slack route", "err", err)
			}
		}
		e.echo(ctx, c.Org, posted.Channel, conv.thread, posted.TS, replyTo, said, "")
	}
	return pool.SendResult{ID: ref(posted.Channel, root), Delivered: true, Via: Name, TS: posted.TS}, nil
}

type message struct {
	TS         string `json:"ts"`
	User       string `json:"user"`
	BotID      string `json:"bot_id"`
	Text       string `json:"text"`
	ThreadTS   string `json:"thread_ts"`
	ReplyCount int    `json:"reply_count"`
}

// ReadRequest pulls messages from a Slack conversation.
type ReadRequest struct {
	// Target is "#channel", "@person" (their DM with the app), a channel ID, or "slack:CHANNEL/TS" for a thread.
	Target string `json:"target"`
	Limit  int    `json:"limit,omitempty"`
	// Oldest keeps messages after this Slack timestamp.
	Oldest string `json:"oldest,omitempty"`
}

// ReadMessage is one message read from Slack.
type ReadMessage struct {
	TS       string `json:"ts"`
	User     string `json:"user,omitempty"`
	Name     string `json:"name,omitempty"`
	Bot      bool   `json:"bot,omitempty"`
	Text     string `json:"text"`
	ThreadTS string `json:"thread_ts,omitempty"`
	Replies  int    `json:"replies,omitempty"`
	// Ref is the message's thread as a send target, "slack:CHANNEL/TS".
	Ref string `json:"ref"`
}

// ReadResult is what a Slack read returns, oldest message first.
type ReadResult struct {
	Channel  string        `json:"channel"`
	Messages []ReadMessage `json:"messages"`
}

func (e *Ext) handleRead(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.Allowed(w, c, Name) {
		return
	}
	var in ReadRequest
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	cl, inst, perr := e.client(c.Org)
	// An agent with a bot of its own also reads where the bot was invited, and through the bot alone when
	// the org has no app installed.
	var bot *Client
	if b, tok, ok := e.botOfMachine(c.Org, c.Machine); ok {
		bot = &Client{Token: tok, Base: e.API}
		if perr != nil {
			cl, inst, perr = *bot, Workspace{BotUserID: b.BotUserID}, nil
		}
	}
	if perr != nil {
		extensionapi.Fail(w, perr)
		return
	}
	out, err := e.read(r.Context(), cl, inst, c, in, bot)
	if err != nil {
		extensionapi.Fail(w, asPoolError(err))
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, out)
}

// read reads a conversation with cl, or, for a channel the caller's agent's own bot is in, with bot: the
// bot finds the private channels it was invited to, reads where the org's app is not, and its being there
// lets the agent read the channel.
func (e *Ext) read(ctx context.Context, cl Client, inst Workspace, c extensionapi.Caller, in ReadRequest, bot *Client) (ReadResult, error) {
	org := c.Org
	conv, err := e.resolve(ctx, cl, org, in.Target)
	member := false
	// Only a channel: a person's DM is the org's app's, and resolving one with the bot would open the bot's.
	if bot != nil && (err != nil || !conv.dm) && !strings.HasPrefix(strings.TrimSpace(in.Target), "@") {
		if bc, berr := e.resolve(ctx, *bot, org, in.Target); berr == nil && !bc.dm && memberOf(ctx, *bot, bc.channel) {
			conv, err, cl, member = bc, nil, *bot, true
		}
	}
	if err != nil {
		return ReadResult{}, err
	}
	reach := e.reachOf(org, conv, true)
	reach.Member = member
	if err := e.shost.MayReach(ctx, org, c.Machine, reach); err != nil {
		return ReadResult{}, pool.Errorf("forbidden", "%v", err)
	}
	limit := in.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := url.Values{"channel": {conv.channel}, "limit": {strconv.Itoa(limit)}}
	if in.Oldest != "" {
		q.Set("oldest", in.Oldest)
	}
	method := "conversations.history"
	if conv.thread != "" {
		method = "conversations.replies"
		q.Set("ts", conv.thread)
	}
	raw, err := cl.Get(ctx, method, q)
	if err != nil {
		return ReadResult{}, err
	}
	var page struct {
		Messages []message `json:"messages"`
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		return ReadResult{}, err
	}
	msgs := make([]ReadMessage, 0, len(page.Messages))
	for _, m := range page.Messages {
		root := m.ThreadTS
		if root == "" {
			root = m.TS
		}
		sm := ReadMessage{TS: m.TS, User: m.User, Text: m.Text, ThreadTS: m.ThreadTS, Replies: m.ReplyCount, Ref: ref(conv.channel, root),
			Bot: m.BotID != "" || (m.User != "" && m.User == inst.BotUserID)}
		if m.User != "" {
			sm.Name = e.userName(ctx, cl, org, m.User)
		}
		msgs = append(msgs, sm)
	}
	sort.Slice(msgs, func(i, j int) bool { return tsValue(msgs[i].TS) < tsValue(msgs[j].TS) })
	return ReadResult{Channel: conv.channel, Messages: msgs}, nil
}

func tsValue(ts string) float64 {
	f, _ := strconv.ParseFloat(ts, 64)
	return f
}

// methods are the Web API method families a mod may call. Anything that administers the workspace or
// the app's own install is left out.
var methods = []string{"chat.", "conversations.", "reactions.", "pins.", "bookmarks.", "users.info", "users.list", "users.lookupByEmail", "users.profile.get", "team.info", "files.info", "files.list"}

// MethodAllowed reports whether a mod may call a Web API method.
func MethodAllowed(m string) bool {
	if m == "chat.delete" || strings.HasPrefix(m, "conversations.kick") || m == "conversations.archive" || m == "conversations.rename" {
		return false
	}
	for _, p := range methods {
		if strings.HasSuffix(p, ".") && strings.HasPrefix(m, p) || m == p {
			return true
		}
	}
	return false
}

// handleAPI calls one Slack Web API method with the org's bot token, for mods and tools.
func (e *Ext) handleAPI(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.Allowed(w, c, Name) {
		return
	}
	var in struct {
		Method string         `json:"method"`
		Args   map[string]any `json:"args"`
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	if !MethodAllowed(in.Method) {
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("Slack method %q is not available (allowed: %s)", in.Method, strings.Join(methods, ", ")))
		return
	}
	cl, _, perr := e.client(c.Org)
	if perr != nil {
		extensionapi.Fail(w, perr)
		return
	}
	if in.Args == nil {
		in.Args = map[string]any{}
	}
	raw, err := cl.Call(r.Context(), in.Method, in.Args)
	if err != nil {
		extensionapi.Fail(w, asPoolError(err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

// ── events: people answering agents ─────────────────────────────────────────

type event struct {
	Type        string `json:"type"`
	Subtype     string `json:"subtype"`
	User        string `json:"user"`
	BotID       string `json:"bot_id"`
	Text        string `json:"text"`
	Channel     string `json:"channel"`
	ChannelType string `json:"channel_type"`
	TS          string `json:"ts"`
	ThreadTS    string `json:"thread_ts"`
	// Files are the files the message came with (see content).
	Files []file `json:"files"`
	// UserTeam is the workspace of the person who said it, when Slack says.
	UserTeam string `json:"user_team"`
	// Edited says a person edited the message, and when.
	Edited *edit `json:"edited"`
	// Message and PreviousMessage are a message as it is and as it was, in the event that says it changed
	// (see edits.go).
	Message         *event `json:"message"`
	PreviousMessage *event `json:"previous_message"`
	// was is what an edited message said before the edit (see revised).
	was string
	// given are the files its agent is given with it (see give).
	given []string
}

// handleEvents takes events from the server's shared app, for every org that installed it.
func (e *Ext) handleEvents(w http.ResponseWriter, r *http.Request) {
	e.events(w, r, "", e.SigningSecret)
}

// handleOrgEvents takes events from one org's own apps: the newest, which Slack checks the URL of before
// it is installed, and the one installed in the workspace.
func (e *Ext) handleOrgEvents(w http.ResponseWriter, r *http.Request) {
	org := r.PathValue("org")
	st, err := e.get(org)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	var sealed []string
	if st.App != nil {
		sealed = append(sealed, st.App.SigningSecretSealed)
	}
	if len(st.Installs) > 0 && st.Installs[0].SigningSealed != "" {
		sealed = append(sealed, st.Installs[0].SigningSealed)
	}
	if len(sealed) == 0 {
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", "no Slack app for this org")
		return
	}
	var secrets []string
	for _, s := range sealed {
		secret, err := e.unseal(s)
		if err != nil {
			extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
			return
		}
		secrets = append(secrets, secret)
	}
	e.events(w, r, org, secrets...)
}

// envelope is a request from Slack's Events API.
type envelope struct {
	Type      string `json:"type"`
	Challenge string `json:"challenge"`
	TeamID    string `json:"team_id"`
	APIAppID  string `json:"api_app_id"`
	EventID   string `json:"event_id"`
	// ExtShared is set for an event in a channel shared with another organization (Slack Connect).
	ExtShared bool  `json:"is_ext_shared_channel"`
	Event     event `json:"event"`
}

// verified checks a request from Slack's Events API against an app's signing secrets and answers it.
// It returns the event when there is one to deliver, the first time any server sees it; Slack wants an
// answer within three seconds, so the caller delivers in the background.
func (e *Ext) verified(w http.ResponseWriter, r *http.Request, secrets ...string) (envelope, bool) {
	var env envelope
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
		return env, false
	}
	err = errors.New("no signing secret is configured")
	for _, secret := range secrets {
		if err = Verify(secret, r.Header, body, time.Now()); err == nil {
			break
		}
	}
	if err != nil {
		extensionapi.WriteError(w, http.StatusUnauthorized, "unauthorized", err.Error())
		return env, false
	}
	if err := json.Unmarshal(body, &env); err != nil {
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
		return env, false
	}
	if env.Type == "url_verification" {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, env.Challenge)
		return env, false
	}
	w.WriteHeader(http.StatusOK)
	return env, env.Type == "event_callback" && !e.seenEvent(env.EventID)
}

// events handles a request from Slack's Events API signed with one of an app's signing secrets. org is
// the org whose own app sent it, or empty for the shared app; an org's app speaks only for that org.
func (e *Ext) events(w http.ResponseWriter, r *http.Request, org string, secrets ...string) {
	env, ok := e.verified(w, r, secrets...)
	if !ok {
		return
	}
	bg := context.WithoutCancel(r.Context())
	go func() {
		// An ask can take as long as a copy of the agent takes to answer.
		ctx, cancel := context.WithTimeout(bg, pool.AskWait+time.Minute)
		defer cancel()
		e.deliver(ctx, org, env.TeamID, env.ExtShared, env.Event)
	}()
}

// deliver pushes a person's message to the agents waiting on it: a reply in a thread an agent posted
// in goes to every agent in that thread, and a DM goes to the agent that last opened the DM. Anything
// else in a channel stays there, for agents to pull with a read, unless a hire overhears it
// (see hear.go).
//
// An org with a front agent (a hire) has someone to take what people say to the app itself:
// a DM outside any agent's thread, and a message that mentions the app where no agent is waiting.
//
// A message a person edited goes again, as an edit, to the agents it went to (see edits.go).
func (e *Ext) deliver(ctx context.Context, from, team string, shared bool, ev event) {
	if ev.Type == "message" && ev.Subtype == changed {
		e.deliverEdit(ctx, from, team, shared, ev)
		return
	}
	if ev.Type != "message" || ev.BotID != "" || ev.User == "" {
		return
	}
	if ev.Subtype != "" && ev.Subtype != "file_share" && ev.Subtype != "thread_broadcast" {
		return
	}
	inst, tok, err := e.byTeam(team)
	if err != nil || ev.User == inst.BotUserID || (from != "" && inst.Org != from) {
		return
	}
	org := inst.Org
	if from == "" && inst.AppID != "" {
		// The shared app may still be in a workspace that has since installed the org's own app; only
		// the installed app speaks for it, or each message would arrive twice.
		return
	}
	cl := Client{Token: tok, Base: e.API}
	threaded := ev.ThreadTS != "" && ev.ThreadTS != ev.TS
	dm := ev.ChannelType == "im"
	mentioned := inst.BotUserID != "" && strings.Contains(ev.Text, "<@"+inst.BotUserID+">")
	linked, _ := e.Member(org, ev.User)
	front, hasFront := e.shost.Front(ctx, org, extensionapi.Sender{Machine: linked.AddedBy, Channel: ev.Channel})
	var agents []string
	replyRef := ref(ev.Channel, "")
	if threaded {
		e.personSpoke(org, ev.Channel, ev.ThreadTS)
		agents = e.routed(org, ev.Channel, ev.ThreadTS)
		replyRef = ref(ev.Channel, ev.ThreadTS)
	}
	// opened is the agent that last opened this DM. With a front agent the DM is the front's, and it is
	// told which agent may be waiting on the answer.
	opened := ""
	if len(agents) == 0 && dm {
		if last := e.routed(org, ev.Channel, ""); !hasFront {
			agents = last
		} else if len(last) > 0 && last[0] != front {
			opened = last[0]
		}
	}
	if len(agents) == 0 && hasFront && (dm || mentioned) {
		agents = []string{front}
	}
	if len(agents) == 0 && !dm && !mentioned {
		// A channel message no agent is waiting on, and not said to the app: pull only, unless a hire
		// given the channel overhears it, which through the org's app is in auto mode.
		if !threaded && modeOf(inst) == ModeAuto {
			e.overhear(ctx, org, cl, ev, nil)
		}
		return
	}
	if len(agents) > 0 {
		release, _ := e.hold(ctx, org, "", ev, false)
		defer release()
	}
	notice := func(text string) {
		args := map[string]any{"channel": ev.Channel, "text": text}
		if threaded {
			args["thread_ts"] = ev.ThreadTS
		}
		_, _ = cl.Call(ctx, "chat.postMessage", args)
	}
	member, ok := e.Member(org, ev.User)
	if !ok && inst.Restricted {
		if dm {
			notice("You aren't linked to this Context Drop org, so agents won't see your messages. Ask someone in the org to run `cdrop slack access allow @you`.")
		}
		return
	}
	if !ok {
		// Open to the workspace: anyone here may reach agents, so use their Slack name.
		member = Member{Org: org, UserID: ev.User, Name: e.userName(ctx, cl, org, ev.User)}
	}
	if len(agents) == 0 {
		notice("No agent is waiting on you here. Agents reach you first; reply in the thread or DM they open.")
		return
	}
	where := "a DM"
	if !dm {
		where = "a thread in <#" + ev.Channel + ">"
	}
	// Every agent in a thread hears every reply there; one addressed to someone else says so. A DM is
	// said to the agent, whoever it names.
	note := ""
	if !dm {
		note = e.elsewhere(ctx, cl, org, ev.Text, inst.BotUserID)
	}
	said := content(ev)
	if note != "" {
		said += "\n\n" + note
	}
	text := fmt.Sprintf("Slack message from %s (a person on the org's Slack) in %s:\n\n%s\n\n%s",
		member.Name, where, said, replyLine(replyRef, dm && !threaded, ev))
	style := e.shost.Style(ctx, org)
	text = pool.WithStyle(text, style)
	// 📨 says it was handed over at once; 👀 joins it when an agent takes it in (see Receipts), which
	// may be after the agent's current tool call or turn. A message a copy answers gets neither: the
	// answer says it.
	react := func(ctx context.Context, method, name string) {
		_, _ = cl.Call(ctx, "reactions."+method, map[string]any{"channel": ev.Channel, "timestamp": ev.TS, "name": name})
	}
	var handed atomic.Bool
	var once sync.Once
	handOff := func(ctx context.Context) {
		once.Do(func() {
			handed.Store(true)
			react(ctx, "add", reactDelivered)
		})
	}
	watch := extensionapi.Watch{Message: watched(ev.Channel, ev.TS, ""), Conversation: watched(ev.Channel, ev.ThreadTS, "")}
	// A question for someone else is not one for the agents' copies to answer.
	ask := note == "" && e.asks(ctx, org, inst, ev.Text)
	if !ask {
		handOff(ctx)
	}
	question := fmt.Sprintf("%s (a person on the org's Slack) asks, in %s:\n\n%s\n\nYour answer is posted to them on Slack as written.",
		member.Name, where, content(ev))
	question = pool.WithStyle(question, style) // a copy answers in the org's style too
	who := member.Name + " on Slack"
	// Each agent is reached on its own, at once: one copy's slow answer must not use up another's time.
	type reached struct {
		queued bool
		err    *pool.Error
	}
	results := make([]reached, len(agents))
	var wg sync.WaitGroup
	for i, id := range agents {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// The org's front agent answers with its own tools, so it gets the message itself, as it was said,
			// and the images of one said to it.
			said, asked := text, ask
			var files []pool.Attachment
			if e.shost.AsApp(ctx, org, id) {
				given := ev
				if dm || mentioned {
					files = give(&given, team, "", shared)
				}
				said, asked = frontText(member, opened, note, given), false
			}
			queued, perr := e.reach(e.asPerson(ctx, org, ev), cl, ev, threaded, org, id, asked, question, said, who, watch, handOff, files)
			results[i] = reached{queued, perr}
		}()
	}
	wg.Wait()
	// The asks may have used up the event's time; what's left to say to the person gets its own.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	var failed, gone []string
	queued := 0
	for i, id := range agents {
		perr := results[i].err
		if perr == nil && results[i].queued {
			queued++
		}
		switch {
		case perr == nil:
		case perr.Code == "not_found":
			// The agent has ended. Say so once and stop routing here, rather than on every reply.
			gone = append(gone, id)
		default:
			e.log().Info("slack delivery failed", "org", org, "agent", id, "err", perr.Message)
			failed = append(failed, fmt.Sprintf("`%s` (%s)", id, perr.Message))
		}
	}
	if len(gone) > 0 {
		if _, err := e.unroute(org, ev.Channel, ev.ThreadTS, dm, gone); err != nil {
			e.log().Warn("slack unroute", "err", err)
		}
		notice(endedNotice(gone, len(gone) == len(agents)))
	}
	if len(failed) > 0 {
		notice("Not delivered to " + strings.Join(failed, ", ") + ".")
	}
	if handed.Load() && queued == 0 {
		react(ctx, "remove", reactDelivered)
	}
}

// What a person's message shows: handed to the agents, and taken in by one of them.
const (
	reactDelivered = "incoming_envelope"
	reactRead      = "eyes"
)

// watched names a Slack message, or the conversation it is in, for a Watch: its channel and timestamp
// (a conversation's thread, "" for none), and the app of the agent's own bot when it was said to one,
// which is who marks it and answers there.
func watched(channel, ts, app string) string {
	if app == "" {
		return channel + "/" + ts
	}
	return channel + "/" + ts + "/" + app
}

// unwatched reads what watched wrote.
func unwatched(s string) (channel, ts, app string) {
	channel, ts, _ = strings.Cut(s, "/")
	ts, app, _ = strings.Cut(ts, "/")
	return channel, ts, app
}

// Receipts tells people what came of their messages: 👀 on a message when an agent takes it in, and,
// once in a conversation, that an agent is slow to, or ended before it did. 📨 goes once every agent
// has done one or the other, when any took it in. What was said to an agent's own bot is marked and
// answered by that bot, under its name. A message watched with no conversation, one an agent overheard,
// gets 👀 alone, beside the 📨 it keeps.
func (e *Ext) Receipts(ctx context.Context, org string, rs []extensionapi.Receipt) {
	// The org's app, or a bot by its app: nil where it has no token to speak with.
	type speaker struct {
		cl   Client
		name string // a bot's, for what it says of its agent
	}
	speakers := map[string]*speaker{}
	as := func(app string) *speaker {
		if s, ok := speakers[app]; ok {
			return s
		}
		var s *speaker
		if app == "" {
			if cl, _, perr := e.client(org); perr == nil {
				s = &speaker{cl: cl}
			}
		} else if b, err := e.botNamed(org, app); err == nil && b.TokenSealed != "" {
			if tok, err := e.unseal(b.TokenSealed); err == nil {
				s = &speaker{cl: Client{Token: tok, Base: e.API}, name: b.Name}
			}
		}
		speakers[app] = s
		return s
	}
	post := func(conv, text string) error {
		channel, thread, app := unwatched(conv)
		s := as(app)
		if s == nil {
			return errors.New("no app to say it as")
		}
		args := map[string]any{"channel": channel, "text": text}
		if thread != "" {
			args["thread_ts"] = thread
		}
		_, err := s.cl.Call(ctx, "chat.postMessage", args)
		return err
	}
	slow := map[string][]extensionapi.Receipt{}
	var convs []string
	for _, r := range rs {
		channel, ts, app := unwatched(r.Message)
		s := as(app)
		if s == nil {
			continue
		}
		react := func(method, name string) {
			_, _ = s.cl.Call(ctx, "reactions."+method, map[string]any{"channel": channel, "timestamp": ts, "name": name})
		}
		if s.name != "" {
			// People know a bot's agent by the bot's name.
			r.Agent = s.name
		}
		switch r.State {
		case extensionapi.ReceiptRead:
			react("add", reactRead)
		case extensionapi.ReceiptSlow:
			if r.Conversation == "" {
				continue // said to nobody, as a message an agent overheard: there is no one to tell
			}
			if slow[r.Conversation] == nil {
				convs = append(convs, r.Conversation)
			}
			slow[r.Conversation] = append(slow[r.Conversation], r)
			continue
		case extensionapi.ReceiptEnded:
			if r.Conversation == "" {
				break // the same: no route to drop and no one to tell
			}
			if app != "" {
				// A bot has the one agent, so there is no route to drop: the conversation is told once, in
				// the words deliverToBot answers the next message there with.
				first := false
				err := e.withBot(org, app, func(b *Bot) error {
					if slices.Contains(b.EndedSaid, r.Conversation) {
						return errNoChange
					}
					b.EndedSaid, first = append(b.EndedSaid, r.Conversation), true
					return nil
				})
				if err == nil && first {
					said := fmt.Sprintf("%s's agent ended before it saw your message. `cdrop slack bots restart \"%s\" --agent <id>` points it at a new one.", s.name, s.name)
					if post(r.Conversation, said) != nil {
						// Not said after all: the next message that ends unseen there says it.
						_ = e.withBot(org, app, func(b *Bot) error {
							b.EndedSaid = slices.DeleteFunc(b.EndedSaid, func(c string) bool { return c == r.Conversation })
							return nil
						})
					}
				}
				break
			}
			_, thread, _ := unwatched(r.Conversation)
			// Slack's DM channels start with D; a DM is one conversation, threads and all (see unroute).
			dm := strings.HasPrefix(channel, "D")
			changed, err := e.unroute(org, channel, thread, dm, []string{r.Agent})
			if err != nil {
				e.log().Warn("slack unroute", "err", err)
			}
			if changed {
				// Who is left to hear a reply, as deliver finds them.
				left := e.routed(org, channel, thread)
				if len(left) == 0 && dm {
					left = e.routed(org, channel, "")
				}
				_ = post(r.Conversation, unseenNotice(r.Agent, len(left) == 0))
			}
		}
		// 📨 stays on an overheard message: it was added after the hand-over, so it may land after this,
		// and taken off here it could stay on for good.
		if r.Waiting == 0 && r.Read > 0 && r.Conversation != "" {
			react("remove", reactDelivered)
		}
	}
	for _, conv := range convs {
		lines := make([]string, len(slow[conv]))
		for i, r := range slow[conv] {
			lines[i] = slowNotice(r.Agent, r.Status)
		}
		_ = post(conv, strings.Join(lines, "\n"))
	}
}

// slowNotice says why an agent has not taken in a message yet, from what it is doing.
func slowNotice(agent, status string) string {
	switch status {
	case "working":
		return fmt.Sprintf("`%s` is busy with a long task and will see your message when it finishes.", agent)
	case "blocked":
		return fmt.Sprintf("`%s` is waiting on someone at its terminal (a permission prompt or a question) and will see your message after that.", agent)
	case pool.StatusOffline:
		return fmt.Sprintf("`%s` hasn't seen your message yet, and its machine is offline, so it can't say when it will.", agent)
	}
	return fmt.Sprintf("`%s` hasn't seen your message yet, though it doesn't look busy.", agent)
}

// unseenNotice tells a person that an agent ended before it saw their message; all is set when no
// agent is left in the conversation to hear them.
func unseenNotice(agent string, all bool) string {
	if all {
		return fmt.Sprintf("`%s` ended before it saw your message, so no agent will see replies here.", agent)
	}
	return fmt.Sprintf("`%s` ended before it saw your message and won't see replies here; the other agents still will.", agent)
}

// asks reports whether a person's message should be answered by a copy of the agent rather than
// queued for the agent itself, by the org's mode.
func (e *Ext) asks(ctx context.Context, org string, inst Workspace, text string) bool {
	if modeOf(inst) != ModeAuto || e.Classify == nil || strings.TrimSpace(text) == "" {
		return false
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	q, err := e.Classify(cctx, text)
	if err != nil {
		e.log().Info("slack classify failed, sending", "org", org, "err", err)
		return false
	}
	return q
}

// reach asks one agent's copy, when ask is set, and posts its answer; otherwise, or when the copy
// can't answer or the answer can't be posted, it queues the message for the agent itself, after
// handOff marks the message as handed over. It reports whether it queued it.
func (e *Ext) reach(ctx context.Context, cl Client, ev event, threaded bool, org, id string, ask bool, question, text, who string, watch extensionapi.Watch, handOff func(context.Context), files []pool.Attachment) (bool, *pool.Error) {
	if ask {
		actx, cancel := context.WithTimeout(ctx, pool.AskWait)
		answer, perr := e.shost.Ask(actx, org, id, question, who)
		cancel()
		if perr == nil {
			pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			err := e.postAnswer(pctx, cl, ev, threaded, org, e.shost.AgentName(pctx, org, id), id, answer)
			cancel()
			if err == nil {
				return false, nil
			}
			e.log().Info("slack answer not posted, sending", "org", org, "agent", id, "err", err)
		} else if perr.Code == "not_found" {
			return false, perr
		} else {
			e.log().Info("slack ask failed, sending", "org", org, "agent", id, "err", perr.Message)
		}
	}
	// A fresh deadline: a long ask must not leave the message nowhere.
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	handOff(dctx)
	// It may answer where it was asked. That is so before the message is handed over: a hire
	// can be answering before the hand-over returns, and its answer must not be refused.
	e.shost.Reached(dctx, org, id, ev.Channel)
	return true, e.handOver(dctx, org, id, "", ev, text, who, watch, files...)
}

// postAnswer posts what a copy of an agent answered, under the agent's name, where the person asked.
func (e *Ext) postAnswer(ctx context.Context, cl Client, ev event, threaded bool, org, name, agent, answer string) error {
	if strings.TrimSpace(answer) == "" {
		answer = "_(no answer)_"
	}
	args := map[string]any{"channel": ev.Channel, "username": agentUsername(name, agent), "unfurl_links": false, "unfurl_media": false,
		"text": answer + "\n\n_— a copy of agent `" + agent + "` answered; the agent itself didn't see your message_"}
	if icon := e.agentIcon(ctx, org, agent); icon != "" {
		args["icon_url"] = icon
	}
	if threaded {
		args["thread_ts"] = ev.ThreadTS
	}
	raw, err := postMessage(ctx, cl, args)
	if err != nil || !threaded {
		return err
	}
	// The other agents in the thread hear the answer, as they hear anything an agent posts there.
	var posted struct {
		TS string `json:"ts"`
	}
	if json.Unmarshal(raw, &posted) == nil {
		e.echo(ctx, org, ev.Channel, ev.ThreadTS, posted.TS, agent, answer, ev.Text)
	}
	return nil
}

// frontText is a person's message as the org's front agent gets it. The front agent answers with its
// own tools rather than a command, so it is given what those take: the channel, and the thread an
// answer belongs in. A message in a channel is answered in a thread under it, and a DM in the DM. note,
// when set, says the message is addressed to someone else.
func frontText(m Member, opened, note string, ev event) string {
	where, thread := "a DM", ev.ThreadTS
	if ev.ChannelType != "im" {
		where = "<#" + ev.Channel + ">"
		if thread != "" && thread != ev.TS {
			where = "a thread in " + where
		}
		if thread == "" {
			thread = ev.TS
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Slack message from %s (user %s) in %s.\nchannel: %s\n", m.Name, m.UserID, where, ev.Channel)
	if thread != "" {
		fmt.Fprintf(&b, "thread: %s\n", thread)
	}
	fmt.Fprintf(&b, "ts: %s\n", ev.TS)
	if opened != "" {
		fmt.Fprintf(&b, "Agent %s last messaged this person in this DM, and may be waiting on this answer.\n", opened)
	}
	if note != "" {
		b.WriteString(note + "\n")
	}
	return b.String() + "\n" + content(ev)
}

// Summary says how the org is connected to Slack, and what is left to do, for the dashboard.
func (e *Ext) Summary(ctx context.Context, org string) extensionapi.Summary {
	out := extensionapi.Summary{Title: "Slack", Icon: "slack", Docs: "slack", Order: 1, FrontPicker: true}
	gone := e.forgetGoneApp(ctx, org, false)
	st, err := e.get(org)
	if err != nil {
		out.Detail = "Could not read the org's Slack state."
		return out
	}
	in, _, werr := e.workspace(org)
	if st.App != nil && st.App.AppID != "" {
		out.Link, out.LinkText, out.IconApp = SettingsURL(st.App.AppID), "Edit App", st.App.AppID
	}
	app := "" // the app the workspace has, as the dashboard names it
	// An owner installs the org's app from the dashboard, as `slack install` does.
	out.Connect = e.canInstall(org)
	if out.Connect && (werr == nil || st.App != nil) {
		out.ConnectLabel = "Install App"
	}
	switch {
	case werr != nil && !errors.Is(werr, ErrNotInstalled):
		// Installed, but the token can't be read: agents can't reach Slack, and installing again won't
		// help until the server has its key back.
		out.Detail = in.TeamName + " · the server can't read its Slack token (was CONTEXT_DROP_TOKEN_KEY changed?)"
		out.Connect = false
		return out
	case werr == nil && in.AppID == "":
		out.Connected = true
		out.Detail = in.TeamName + " · shared app"
		app = "Shared App"
		out.Setup = "cdrop slack setup"
		out.SetupNote = "The shared app is being retired. Give the org its own Slack app, which also gives each agent a bot of its own."
		e.setupForm(&out, org)
		if st.App != nil {
			out.Form = nil
			out.Setup = "cdrop slack setup"
			out.SetupNote = notInstalled(st.App.Name, in.TeamName)
		}
	case werr == nil && st.App != nil && in.AppID != st.App.AppID:
		out.Connected = true
		out.Detail = fmt.Sprintf("%s · “%s” not installed yet", in.TeamName, st.App.Name)
		out.Setup = "cdrop slack setup"
		out.SetupNote = notInstalled(st.App.Name, in.TeamName)
	case werr == nil:
		out.Connected = true
		out.Detail = in.TeamName
		if st.App != nil {
			out.Detail += fmt.Sprintf(" · “%s”", st.App.Name)
			app = st.App.Name
		}
	case st.App != nil:
		out.Detail = fmt.Sprintf("“%s” not installed yet", st.App.Name)
		out.Setup = "cdrop slack setup"
		out.SetupNote = notInstalled(st.App.Name, "")
	default:
		out.Setup = "cdrop slack setup"
		if gone != "" {
			out.SetupNote = fmt.Sprintf("“%s” is gone from Slack, so it was dropped here. Make the org a new app.", gone)
		}
		e.setupForm(&out, org)
	}
	if out.Connected {
		reach := "Anyone in the Workspace"
		if in.Restricted {
			out.Detail += " · linked people only"
			reach = "Linked People Only"
		} else {
			out.Detail += " · open to the workspace"
		}
		out.Facts = []extensionapi.Fact{{Label: "Workspace", Value: in.TeamName}}
		if app != "" {
			out.Facts = append(out.Facts, extensionapi.Fact{Label: "App", Value: app})
		}
		out.Facts = append(out.Facts, extensionapi.Fact{Label: "Who Reaches Agents", Value: reach})
		mode := modeLabel[modeOf(in)]
		if modeOf(in) == ModeAuto && e.Classify == nil {
			mode = "Queued (Auto Needs OPENAI_API_KEY)"
		}
		out.Facts = append(out.Facts, extensionapi.Fact{Label: "Messages to Agents", Value: mode})
		// This is the org's app: hires with installed bots of their own hear where their bots were
		// invited, whatever the mode. Other agents' bots overhear nothing.
		heard := "Heard by Hires When Relevant"
		hearingBot := func(b Bot) bool {
			return b.TokenSealed != "" && !b.Archived && b.Agent != "" && e.shost.AsApp(ctx, org, b.Agent)
		}
		if on, _, off := e.overhearing(in, true, false); !on && e.Relevant != nil && slices.ContainsFunc(st.Bots, hearingBot) {
			heard = "Heard Where Agents' Bots Are Invited; Not Through the Org's App (" + off + ")"
		} else if !on {
			heard = "Not Heard (" + off + ")"
		}
		out.Facts = append(out.Facts, extensionapi.Fact{Label: "Channel Messages Nobody Tagged", Value: heard})
		out.Since, out.By = in.InstalledAt, in.InstalledBy
	}
	return out
}

// setupForm puts on a summary the form an owner fills in to give the org its own app from the dashboard:
// what `slack setup` asks at a terminal.
func (e *Ext) setupForm(out *extensionapi.Summary, org string) {
	out.Form = []extensionapi.Field{
		{Name: "name", Label: "App Name", Value: DefaultAppName},
		{Name: "refresh_token", Label: "Refresh Token", Hint: "xoxe-…", Secret: true},
	}
	out.FormNote = "Slack makes an app only with a token from your workspace. On Slack's apps page, under Your App Configuration Tokens, choose Generate Token, pick your workspace, and copy the Refresh Token. The server keeps it sealed, and makes the org's app and each agent's bot with it."
	out.FormLink = configTokensPage
}

// notInstalled says the org's own app is made but not in the workspace, or in none yet.
func notInstalled(app, team string) string {
	if team == "" {
		return fmt.Sprintf("“%s” isn't installed in a workspace yet.", app)
	}
	return fmt.Sprintf("“%s” isn't installed in %s yet.", app, team)
}

// endedNotice tells a person, once, that agents in their conversation have ended; all is set when
// no agent is left there to hear them.
func endedNotice(gone []string, all bool) string {
	names := make([]string, len(gone))
	for i, id := range gone {
		names[i] = "`" + id + "`"
	}
	who, verb := strings.Join(names, ", "), "has"
	if len(gone) > 1 {
		verb = "have"
	}
	if all {
		return fmt.Sprintf("%s %s ended, so no agent will see replies here.", who, verb)
	}
	return fmt.Sprintf("%s %s ended and won't see replies here; the other agents still will.", who, verb)
}

var modeLabel = map[string]string{ModeSend: "Queued", ModeAuto: "Questions Answered, Tasks Queued"}
