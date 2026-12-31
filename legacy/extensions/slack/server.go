package slack

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

// Name is the extension's name and the capability a mod needs to use it.
const Name = "slack"

func init() {
	sdk.Register(Name, Build)
}

// Build constructs the in-process Slack extension from environment configuration.
func Build(_ context.Context, cfg sdk.BuildContext) (sdk.Extension, error) {
	if !cfg.HasTokenKey {
		return nil, nil
	}
	return &Ext{
		API:            strings.TrimRight(strings.TrimSpace(cfg.Env("CONTEXT_DROP_SLACK_API_URL")), "/"),
		Classify:       NewClassifier(cfg.Model),
		Relevant:       NewRelevance(cfg.Model),
		ManagedInstall: cfg.Env("CONTEXT_DROP_SLACK_MANAGED_INSTALL") == "1",
	}, nil
}

// Ext is the server's Slack extension. Each org has a Slack app of its own, which `slack setup` makes
// from a configuration token: it is the org's, with the name it chose, and each agent's bot is made with
// the same token.
type Ext struct {
	// API is the Slack Web API base; empty means slack.com.
	API string
	// Classify reports whether a person's message is only a question, for orgs in auto mode. Nil
	// means auto mode queues every message.
	Classify func(ctx context.Context, text string) (bool, error)
	// Relevant reports whether a message nobody tagged is for an agent that may hear it, and if not, a
	// reason why not, counted with the others (see hear.go). Nil means agents hear a channel only when
	// someone addresses them.
	Relevant func(ctx context.Context, l sdk.Listener, text string) (hear bool, why string, err error)
	// ManagedInstall has new bots tried with apps.managedInstall (no OAuth click) before the install
	// link. Only apps Slack's partner program enrolled may; see bots.go.
	ManagedInstall bool
	// HeardEvery is how often each org's count of the channel messages agents heard and did not, by
	// reason, is logged; zero means once a minute.
	HeardEvery time.Duration
	// TypingTTL bounds how long a native thread status stays set before automatic cleanup; zero is defaultTypingTTL.
	TypingTTL time.Duration

	host  sdk.Host
	heard tally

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

// Name implements sdk.Extension.
func (e *Ext) Name() string { return Name }

// Capabilities implements sdk.Capable.
func (e *Ext) Capabilities() []string { return []string{Name} }

// HandleMethod implements sdk.MethodHandler.
func (e *Ext) HandleMethod(w http.ResponseWriter, r *http.Request, c sdk.Caller, method string) bool {
	switch method {
	case "read":
		e.handleRead(w, r, c)
	case "api":
		e.handleAPI(w, r, c)
	case "read_slack", reactSlack:
		e.handleHireToolMethod(w, r, c, method)
	default:
		return false
	}
	return true
}

// Owns reports whether a target is a Slack one: "#channel", "@person", or "slack:CHANNEL/TS".
func (e *Ext) Owns(target string) bool { return IsTarget(target) }

// IsTarget reports whether a send target names people on Slack.
func IsTarget(t string) bool {
	return strings.HasPrefix(t, "#") || strings.HasPrefix(t, "@") || strings.HasPrefix(t, "slack:")
}

func (e *Ext) publicURL() string { return strings.TrimRight(e.host.PublicURL(), "/") }

func (e *Ext) redirect() string { return e.publicURL() + "/v1/slack/oauth" }

// Register implements sdk.Extension for bundled in-process operation.
func (e *Ext) Register(mux *http.ServeMux, h sdk.Host) error {
	e.host = h
	e.Public(mux)
	// A person's browser opens these, and that person can reach the server: on a tailnet, they are on it.
	mux.HandleFunc("GET /v1/slack/oauth", e.handleOAuth)
	mux.HandleFunc("POST /v1/{org}/slack/setup", h.Authed(e.handleSetup))
	mux.HandleFunc("POST /v1/{org}/slack/status", h.Authed(e.handleStatus))
	mux.HandleFunc("POST /v1/{org}/slack/bots", h.Authed(e.handleBots))
	return nil
}

// Public implements sdk.Publisher: Slack's servers deliver events, and fetch the pictures
// agents post under.
func (e *Ext) Public(mux *http.ServeMux) {
	if e.host == nil {
		return
	}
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
func (e *Ext) client(org string) (Client, Workspace, *agentapi.Error) {
	in, tok, err := e.workspace(org)
	if errors.Is(err, ErrNotInstalled) {
		return Client{}, in, agentapi.Errorf("not_found", "%v", err)
	}
	if err != nil {
		return Client{}, in, agentapi.Errorf("internal", "%v", err)
	}
	return Client{Token: tok, Base: e.API}, in, nil
}

func asPoolError(err error) *agentapi.Error {
	var se *Error
	if errors.As(err, &se) {
		code := "bad_request"
		switch se.Code {
		case "channel_not_found", "users_not_found", "user_not_found", "thread_not_found", "message_not_found":
			code = "not_found"
		case "not_in_channel", "missing_scope", "not_allowed_token_type", "restricted_action":
			code = "forbidden"
		}
		return agentapi.Errorf(code, "%v", err)
	}
	var pe *agentapi.Error
	if errors.As(err, &pe) {
		return pe
	}
	return agentapi.Errorf("internal", "%v", err)
}
