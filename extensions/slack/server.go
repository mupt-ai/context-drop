package slack

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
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

	// The console uses the last known metadata while these brief provider reads run.
	refreshMu  sync.Mutex
	refreshing map[string]bool
	appChecked sync.Map // org + "/" + app ID → time of last successful verification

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
	case "message_slack", "read_slack", reactSlack:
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
	e.forgetGoneApp(r.Context(), c.Org, false)
	st, err := e.get(c.Org)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	out := Status{Configured: st.App != nil || e.onShared(c.Org), BotsReady: st.BotConfig != nil, Members: e.members(c.Org)}
	if st.App != nil {
		out.AppID, out.AppName = st.App.AppID, st.App.Name
	}
	if in, _, err := e.workspaceIn(st); err == nil {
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
