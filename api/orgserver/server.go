package orgserver

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/llm"
	"contextdrop.dev/context-drop/internal/mcpremote"
	"contextdrop.dev/context-drop/internal/mods"
	"contextdrop.dev/context-drop/internal/pool"
)

// Server serves the org endpoints.
type Server struct {
	store      *Store
	adminToken string
	log        *slog.Logger
	// CallTimeout bounds one relayed call to a machine (default 60s).
	CallTimeout time.Duration
	// Mods runs the org's mods; nil turns mods off.
	Mods mods.ModsClient
	// ModsSecret verifies stateless HMAC-signed cdx_ tokens minted by the mods service.
	ModsSecret string
	// ModCacheTTL is how long the org server caches each org's mod list (default 15s).
	// On a mods service outage, a stale cached list is served instead of failing.
	ModCacheTTL time.Duration
	// ModInstanceTTL is how long a mods-service instance stays considered live after its last
	// heartbeat (default 30s). Tokens from instances that stop or miss heartbeats are rejected.
	ModInstanceTTL time.Duration
	modsCacheMu    sync.Mutex
	modsCache      map[string]cachedModList
	// Extensions connect orgs to where their people talk, such as Slack and Linear.
	Extensions []extensionapi.Extension
	// ExtensionsOff is set where the server was built with extensions and runs none of them, for want of the
	// key their tokens are sealed with (CONTEXT_DROP_TOKEN_KEY): the console says so where it would list them.
	ExtensionsOff bool
	// Registry holds all registered extensions (bundled in-process and remote) fed by manifests.
	Registry *extensionapi.MemoryRegistry
	// ExtSecret signs stateless `cde_` Host API tokens for remote extensions (derived from ModsSecret if unset).
	ExtSecret string
	// ExtHTTP is the HTTP client used to call remote extensions (defaults to a 30s timeout client).
	ExtHTTP *http.Client
	// MCP calls the orgs' MCP servers (defaults to a client that reaches only public addresses).
	MCP *mcpremote.Client
	// Model is the server's small language model, which names agents for their machines; nil leaves
	// each machine to name its own.
	Model *llm.Client
	// PublicURL is the server's public origin, which extensions give out for OAuth and webhooks.
	PublicURL string
	// CallbackURL, when set, is the origin extensions give out for OAuth and webhooks in place of
	// PublicURL: the one integrations were set up with, on a server whose public origin has changed since.
	CallbackURL string
	// ConsoleURL is the origin of the dashboard when it has a host of its own; PublicURL's host then
	// serves the home page. Empty serves the dashboard at the root of every host.
	ConsoleURL string
	// OldConsoleURL is an origin the dashboard was at before ConsoleURL. Its host serves the dashboard
	// too, so the sessions people have there go on, and sends anyone signing in to ConsoleURL.
	OldConsoleURL string

	// ID names this server among the servers sharing the database.
	ID string
	// Build names the code this server runs, where a deploy starts servers on new code beside the ones
	// it is replacing: a server takes the machines it hosts from a live server of a build deployed
	// before its own (see hostMachine). Empty, a server takes nothing from a live one.
	Build string
	// OpenSignup lets anyone make an org (a few an hour from each address); otherwise it takes the
	// admin token.
	OpenSignup bool
	// ClientIP names the address a request came from, for rate limits; nil uses RemoteAddr.
	ClientIP func(*http.Request) string
	// Logins are the ways people sign in to the dashboard. With none, the server has no accounts: a
	// machine opens the dashboard with `cdrop web` and joins with an invite.
	Logins []*Login
	// Tailnet is set when the server runs inside a Tailscale network: requests that arrive over it
	// carry who they come from (see tailnet.go), which stands in for sign-in and for invites.
	Tailnet bool
	// GrantsOnly takes people and their roles only from the tailnet's policy file: nobody starts an
	// org or invites a person from the console.
	GrantsOnly bool
	// BoundCheck is how often a machine's standing connection is checked against the tailnet
	// (default a minute).
	BoundCheck   time.Duration
	tailnetUsers sync.Map // the people the tailnet has named, by what it said of them
	// Loopback is the address this server answers itself at, for the processes extensions run.
	Loopback string
	// BillingToken is the secret this server and the billing service share, for a server that bills orgs
	// for what it pays for; empty, billing has no way in. BillingURL is the billing service, where the
	// console sends an org's owners. OrgDeleting, set, runs in the transaction that deletes an org, with
	// when the org was made, and OrgDeleted after it.
	BillingToken string
	BillingURL   string
	OrgDeleting  func(tx *db.Tx, org string, created time.Time) error
	OrgDeleted   func(org string)
	// Tasks run beside the extensions while Run does, and Run waits for them to return once it is told
	// to stop.
	Tasks []func(ctx context.Context)
	// HostedScan is how often a hosted machine's agents are read (default 2s).
	HostedScan time.Duration
	// ChatKept is how long messages between agents are kept for the console's Messages page (default
	// DefaultChatKept); zero or less keeps none.
	ChatKept time.Duration
	// Telemetry takes product events and the console's errors; nil sends none.
	Telemetry Telemetry
	// HostedSignupAlerts marks production signups for an anonymous PostHog alert.
	HostedSignupAlerts bool
	signups            limiter
	devices            limiter
	clients            limiter
	telemetry          limiter
	apiRates           apiRates

	mu         sync.Mutex
	machines   map[key]*machine // the connections this server holds, and the machines it hosts
	bgCtx      context.Context  // cancelled when Run stops, for background tasks started by HTTP handlers
	bgStopping bool
	bgWG       sync.WaitGroup
	mcpAsked   map[key]time.Time // when each MCP server was last asked for its tools in the background
	seq        atomic.Uint64
	relay      relay
}

type key struct{ org, name string }

// machine is a connection this server holds, and the calls waiting on it. Its agents are kept in the
// database, so every server sees them.
type machine struct {
	conn *websocket.Conn
	// local answers the calls of a machine the server hosts itself (see hosted.go), which has no conn.
	local   pool.Local
	id      string    // the connection's ID in the presence table
	since   time.Time // when the connection was made
	pending map[string]chan pool.Frame
}

// New makes a server. adminToken guards org creation; empty disables it.
func New(store *Store, adminToken string, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	s := &Server{store: store, adminToken: adminToken, log: log, machines: map[key]*machine{}, ID: newID(), ChatKept: DefaultChatKept}
	s.relay.s = s
	if store.db.PG {
		s.relay.dsn = store.db.DSN
	}
	_ = store.Beat(s.ID, "")
	return s
}

// Run keeps this server's presence alive, relays calls from other servers, samples each org's counts
// for its trend, and sweeps old rows, until ctx ends; then it marks its machines offline.
func (s *Server) Run(ctx context.Context) {
	s.mu.Lock()
	s.bgCtx = ctx
	s.bgStopping = false
	s.mu.Unlock()
	if s.relay.dsn != "" {
		go s.relay.listen(ctx)
		go s.relay.pickUp(ctx)
	}
	go s.watchReceipts(ctx)
	// Other servers read this one's build to tell whether it is replacing them, and this one theirs,
	// before any extension asks to host a machine.
	if s.Build != "" {
		if err := s.store.Built(s.Build); err != nil {
			s.log.Warn("recording the build", "err", err)
		}
	}
	if err := s.store.Beat(s.ID, s.Build); err != nil {
		s.log.Warn("heartbeat", "err", err)
	}
	// Run returns once its extensions and background tasks have stopped what they were doing.
	var background sync.WaitGroup
	defer background.Wait()
	stopBG := func() {
		s.mu.Lock()
		s.bgStopping = true
		s.mu.Unlock()
		s.bgWG.Wait()
	}
	defer stopBG()
	for _, e := range s.Extensions {
		if b, ok := e.(extensionapi.Background); ok {
			background.Go(func() { b.Run(ctx) })
		}
	}
	for _, task := range s.Tasks {
		background.Go(func() { task(ctx) })
	}
	beat := time.NewTicker(heartbeat)
	defer beat.Stop()
	sweep := time.NewTicker(10 * time.Minute)
	defer sweep.Stop()
	trend := time.NewTicker(trendStep)
	defer trend.Stop()
	// The first sample comes soon after starting, once machines have had time to reconnect, so a
	// restart leaves a short gap in the graphs rather than a whole step.
	first := time.After(trendSettle)
	for {
		select {
		case <-ctx.Done():
			stopBG()
			if err := s.store.Stopped(s.ID); err != nil {
				s.log.Warn("presence", "err", err)
			}
			return
		case <-beat.C:
			if err := s.store.Beat(s.ID, s.Build); err != nil {
				s.log.Warn("heartbeat", "err", err)
			}
			if s.relay.dsn != "" {
				s.dropStale()
			}
		case <-first:
			s.sampleTrends()
		case <-trend.C:
			s.sampleTrends()
		case <-sweep.C:
			if err := s.store.Sweep(); err != nil {
				s.log.Warn("sweep", "err", err)
			}
			if err := s.store.sweepChat(s.ChatKept); err != nil {
				s.log.Warn("sweep", "err", err)
			}
			if err := s.store.sweepReceipts(); err != nil {
				s.log.Warn("sweep", "err", err)
			}
		}
	}
}

// Register adds the org routes, and every extension's, to mux. An extension whose saved state cannot
// be read is left off, and logged.
func (s *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("PUT /api/org/drop-policy", s.webAPI(person, s.setDropPolicy))
	mux.HandleFunc("POST /v1/orgs", s.handleCreateOrg)
	mux.HandleFunc("GET /v1/billing/orgs/{org}", s.handleBillingOrg)
	mux.HandleFunc("POST /api/billing/assertion", s.webAPI(person, s.handleWebBillingAssertion))
	mux.HandleFunc("POST /v1/orgs/{org}/join-token", s.handleRotateToken)
	mux.HandleFunc("POST /v1/join", s.handleJoin)
	mux.HandleFunc("POST /v1/signup", s.handleSignup)
	mux.HandleFunc("POST /v1/{org}/invite", s.authed(s.handleInvite))
	mux.HandleFunc("GET /v1/{org}/connect", s.authed(s.handleConnect))
	mux.HandleFunc("POST /v1/{org}/leave", s.authed(s.handleLeave))
	mux.HandleFunc("POST /v1/{org}/machines", s.authed(s.handleMachines))
	mux.HandleFunc("POST /v1/{org}/machines/remove", s.authed(s.joinedOrMod(s.handleRemoveMachine)))
	mux.HandleFunc("POST /v1/{org}/list", s.authed(s.handleList))
	mux.HandleFunc("POST /v1/{org}/list/view", s.authed(s.joinedOrMod(s.handleListView)))
	mux.HandleFunc("POST /v1/{org}/people", s.authed(s.handlePeople))
	mux.HandleFunc("POST /v1/{org}/people/prefer", s.authed(s.handlePrefer))
	mux.HandleFunc("POST /v1/{org}/read", s.authed(s.joinedOrMod(s.handleRead)))
	mux.HandleFunc("POST /v1/{org}/send", s.authed(s.joinedOrMod(s.handleSend)))
	mux.HandleFunc("POST /v1/{org}/events", s.authed(s.handleAgentEvents))
	mux.HandleFunc("POST /v1/{org}/conversations", s.authed(s.handleConversations))
	mux.HandleFunc("POST /v1/{org}/ask", s.authed(s.joinedOrMod(s.handleAsk)))
	mux.HandleFunc("POST /v1/{org}/name", s.authed(s.handleName))
	mux.HandleFunc("POST /v1/{org}/start", s.authed(s.joinedOrMod(s.handleStart)))
	mux.HandleFunc("POST /v1/{org}/start/worktree", s.authed(s.joinedOrMod(s.handleStart)))
	mux.HandleFunc("POST /v1/{org}/stop/worktree", s.authed(s.joinedOrMod(s.handleStop)))
	mux.HandleFunc("POST /v1/{org}/start/sessions", s.authed(s.joinedOrMod(s.handleStartSessions)))
	mux.HandleFunc("POST /v1/{org}/peek", s.authed(s.handlePeek))
	mux.HandleFunc("POST /v1/{org}/keys", s.authed(s.handleKeys))
	mux.HandleFunc("POST /v1/{org}/stop", s.authed(s.joinedOrMod(s.handleStop)))
	mux.HandleFunc("POST /v1/{org}/messages", s.authed(s.handleRecordMessages))
	mux.HandleFunc("POST /v1/{org}/mods", s.authed(s.handleMods))
	mux.HandleFunc("POST /v1/{org}/mods/deploy", s.authed(s.handleDeploy))
	mux.HandleFunc("POST /v1/{org}/mods/{name}/call", s.authed(s.handleCall))
	mux.HandleFunc("POST /v1/mods/revoke", s.handleModRevoke)
	mux.HandleFunc("POST /v1/mods/heartbeat", s.handleModHeartbeat)
	mux.HandleFunc("POST /v1/{org}/ext/{name}/{method}", s.authed(s.handleExt))
	s.registerWeb(mux)
	s.registerLogin(mux)
	s.registerConnect(mux)
	s.registerDevice(mux)
	s.registerApprovals(mux)
	s.registerAPI(mux)
	if s == nil {
		return
	}
	s.registerTailnet(mux)
	s.registerExtensions(mux)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]*pool.Error{"error": {Code: code, Message: msg}})
}

func storeError(w http.ResponseWriter, err error) {
	var gone *goneError
	var refused *refusedError
	switch {
	case errors.As(err, &gone):
		writeError(w, http.StatusGone, gone.Code, gone.Msg)
	case errors.As(err, &refused):
		writeError(w, http.StatusConflict, "refused", refused.Msg)
	case errors.Is(err, errBadRequest):
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
	case errors.Is(err, ErrExists):
		writeError(w, http.StatusConflict, "exists", err.Error())
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, ErrBadName):
		writeError(w, http.StatusBadRequest, "bad_name", err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "failed", err.Error())
	}
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
		return false
	}
	return true
}

func bearer(r *http.Request) string {
	return strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
}

func (s *Server) admin(w http.ResponseWriter, r *http.Request) bool {
	if s.adminToken == "" || subtle.ConstantTimeCompare([]byte(bearer(r)), []byte(s.adminToken)) != 1 {
		writeError(w, http.StatusUnauthorized, "unauthorized", "org administration needs the server's admin token")
		return false
	}
	return true
}

func (s *Server) handleCreateOrg(w http.ResponseWriter, r *http.Request) {
	if !s.admin(w, r) {
		return
	}
	var in struct {
		Name string `json:"name"`
	}
	if !decode(w, r, &in) {
		return
	}
	token, err := s.store.CreateOrg(in.Name)
	if err != nil {
		storeError(w, err)
		return
	}
	s.record(r, in.Name, Event{Event: evOrgCreated, Actor: "the server's admin", Detail: "admin"})
	writeJSON(w, http.StatusCreated, map[string]string{"org": in.Name, "join_token": token})
}

func (s *Server) handleRotateToken(w http.ResponseWriter, r *http.Request) {
	if !s.admin(w, r) {
		return
	}
	token, err := s.store.RotateJoinToken(r.PathValue("org"))
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"org": r.PathValue("org"), "join_token": token})
}

func (s *Server) handleJoin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token   string `json:"token"`
		Machine string `json:"machine"`
	}
	if !decode(w, r, &in) {
		return
	}
	org, cred, invitedBy, err := s.store.Join(in.Token, in.Machine)
	if err != nil {
		storeError(w, err)
		return
	}
	s.bind(r, org, in.Machine)
	s.log.Info("machine joined", "org", org, "machine", in.Machine)
	if invitedBy != "" {
		s.record(r, org, Event{Event: evMachineJoined, Actor: s.store.nameOf(invitedBy), Target: in.Machine, Detail: joinedByInvite})
	} else {
		s.record(r, org, Event{Event: evMachineJoined, Actor: in.Machine, Target: in.Machine, Detail: joinedByJoinToken})
	}
	writeJSON(w, http.StatusCreated, pool.JoinResponse{Org: org, Machine: in.Machine, Credential: cred})
}

// caller is who made a request: a machine, or a running mod with the capabilities its token grants.
type caller struct {
	host         string // fingerprint of the authenticated hosted machine credential
	org, machine string
	joinedAt     time.Time
	// node is the tailnet device a machine is bound to, or empty.
	node string
	mod  *mods.Grant
}

// may reports whether the caller may use a capability; machines may use them all.
func (c caller) may(capability string) bool { return c.mod == nil || c.mod.Can[capability] }

// Hosted workers use the hire-tool API, which checks current scope. A hosted credential is not a
// joined computer's credential and cannot use its unscoped agent RPCs.
func (s *Server) joinedOrMod(fn func(http.ResponseWriter, *http.Request, caller)) func(http.ResponseWriter, *http.Request, caller) {
	return func(w http.ResponseWriter, r *http.Request, c caller) {
		if c.host != "" {
			writeError(w, http.StatusForbidden, "forbidden", "use the tools granted to your hire")
			return
		}
		fn(w, r, c)
	}
}

// authed admits a request carrying a credential for the org in the path: a machine's, or a running mod's.
func (s *Server) authed(h func(http.ResponseWriter, *http.Request, caller)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r = untracked(r)
		tok := bearer(r)
		// A machine the server hosts is the server's own, so its credential is asked nothing more.
		if k, ok := s.hostedCaller(tok); ok && k.org == r.PathValue("org") {
			h(w, r, caller{org: k.org, machine: k.name, host: hash(tok)})
			return
		}
		if strings.HasPrefix(tok, "cdx_") && s.Mods != nil && s.ModsSecret != "" {
			if g, ok := mods.VerifyGrant(s.ModsSecret, tok, time.Now()); ok && g.Org == r.PathValue("org") && g.CallID != "" && g.InstanceID != "" {
				revoked, err := s.store.IsModCallRevoked(g.CallID)
				if err != nil {
					s.log.Warn("checking mod call revocation", "err", err)
					writeError(w, http.StatusServiceUnavailable, "unavailable", "the server could not check this credential just now; try again")
					return
				}
				if revoked {
					writeError(w, http.StatusUnauthorized, "unauthorized", "this mod call has ended")
					return
				}
				live, err := s.store.IsModInstanceLive(g.InstanceID, s.modInstanceTTL())
				if err != nil {
					s.log.Warn("checking mods service instance", "err", err)
					writeError(w, http.StatusServiceUnavailable, "unavailable", "the server could not verify this credential just now; try again")
					return
				}
				if !live {
					writeError(w, http.StatusUnauthorized, "unauthorized", "this mods service instance is no longer live")
					return
				}
				curCan, exists, err := s.currentModCan(r.Context(), g.Org, g.Mod)
				if err != nil {
					s.log.Warn("checking mod permissions", "org", g.Org, "mod", g.Mod, "err", err)
					writeError(w, http.StatusServiceUnavailable, "unavailable", "the server could not check this mod's permissions just now; try again")
					return
				}
				if !exists {
					writeError(w, http.StatusUnauthorized, "unauthorized", "this mod no longer exists")
					return
				}
				effective := make(map[string]bool, len(g.Can))
				for c, allowed := range g.Can {
					if allowed && curCan[c] {
						effective[c] = true
					}
				}
				g.Can = effective
				h(w, r, caller{org: g.Org, mod: &g})
				return
			}
		} else if m, ok, err := s.store.Authenticate(tok); err != nil {
			// Not 401: that says the credential is no longer any good.
			s.log.Warn("checking a credential", "err", err)
			writeError(w, http.StatusServiceUnavailable, "unavailable", "the server could not check this credential just now; try again")
			return
		} else if ok && m.Org == r.PathValue("org") {
			bound, err := s.boundTo(r, m)
			if err != nil {
				// Not 401: that says the credential is no longer any good.
				writeError(w, http.StatusServiceUnavailable, "unavailable", "the server could not check this machine's tailnet device just now; try again")
				return
			}
			if !bound {
				writeError(w, http.StatusUnauthorized, "unauthorized", "this credential works only from the tailnet device "+m.Name+" joined from, while its person is in org "+m.Org)
				return
			}
			h(w, r, caller{org: m.Org, machine: m.Name, node: m.Node, joinedAt: m.JoinedAt})
			return
		}
		writeError(w, http.StatusUnauthorized, "unauthorized", "this credential is not a member of org "+r.PathValue("org"))
	}
}

// machineSource binds a machine name to this enrollment, not a later machine
// that joins under the same name.
func (c caller) machineSource() string {
	if c.joinedAt.IsZero() {
		return ""
	}
	return "machine/" + c.machine + "/" + c.joinedAt.UTC().Format(time.RFC3339Nano)
}

// actor is who the activity log says sent a message: the sending agent, else the machine or mod.
func (c caller) actor(agent string) string {
	switch {
	case c.mod != nil:
		return "mod " + c.mod.Mod
	case agent != "":
		return agent
	}
	return c.machine
}

// recordMessage logs a message by who sent it, to whom, and how (send, ask, or reply), and whether it
// was refused or failed; never what it said.
func (s *Server) recordMessage(r *http.Request, org, from, to, kind string, perr *pool.Error) {
	detail := kind
	if perr != nil {
		detail += ": " + perr.Code
	}
	s.record(r, org, Event{Event: evMessage, Actor: from, Target: to, Detail: detail})
}

// machinesOnly refuses mods, for endpoints only a machine may use.
func machinesOnly(w http.ResponseWriter, c caller) bool {
	if c.mod != nil {
		writeError(w, http.StatusForbidden, "forbidden", "mods cannot use this endpoint")
		return false
	}
	return true
}

// allowed refuses a mod whose can list lacks capability.
func allowed(w http.ResponseWriter, c caller, capability string) bool {
	if !c.may(capability) {
		writeError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("mod %s needs %q in its can list", c.mod.Mod, capability))
		return false
	}
	return true
}

func (s *Server) handleLeave(w http.ResponseWriter, r *http.Request, c caller) {
	if !machinesOnly(w, c) {
		return
	}
	if err := s.store.Leave(c.org, c.machine); err != nil {
		storeError(w, err)
		return
	}
	s.disconnect(c.org, c.machine, "it left the org")
	s.log.Info("machine left", "org", c.org, "machine", c.machine)
	s.record(r, c.org, Event{Event: evMachineLeft, Actor: c.machine, Target: c.machine})
	writeJSON(w, http.StatusOK, map[string]bool{"left": true})
}

func statusFor(e *pool.Error) int {
	switch e.Code {
	case "not_found":
		return http.StatusNotFound
	case "forbidden":
		return http.StatusForbidden
	case "offline":
		return http.StatusServiceUnavailable
	case "timeout":
		return http.StatusGatewayTimeout
	case "unsupported", "bad_request":
		return http.StatusBadRequest
	}
	return http.StatusBadGateway
}

// writeAgentError answers a request for an agent that is not there, or an ID that names none.
func writeAgentError(w http.ResponseWriter, err error) {
	var perr *pool.Error
	if errors.As(err, &perr) {
		writeError(w, statusFor(perr), perr.Code, perr.Message)
		return
	}
	writeError(w, http.StatusBadRequest, "bad_request", err.Error())
}

func (s *Server) modsOn(w http.ResponseWriter) bool {
	if s.Mods == nil {
		writeError(w, http.StatusNotImplemented, "unsupported", "this server does not run mods")
		return false
	}
	s.wireModTypes()
	return true
}

func modError(w http.ResponseWriter, err error) {
	var e *mods.Error
	if errors.As(err, &e) {
		status := map[string]int{
			"not_found":   http.StatusNotFound,
			"bad_request": http.StatusBadRequest,
			"mod_failed":  http.StatusUnprocessableEntity,
			"unavailable": http.StatusServiceUnavailable,
		}[e.Code]
		if status == 0 {
			status = http.StatusBadRequest
		}
		writeError(w, status, e.Code, e.Message)
		return
	}
	writeError(w, http.StatusServiceUnavailable, "unavailable", "the mods service is unavailable: "+err.Error())
}

const defaultModCacheTTL = 15 * time.Second

type cachedModList struct {
	list []mods.Summary
	at   time.Time
}

// listModsCached returns the org's mod tool list for display (handleMods), caching briefly and
// serving a stale cached list if the mods service is temporarily unreachable.
// Do NOT use this for authorization; use currentModCan instead.
func (s *Server) listModsCached(ctx context.Context, org string) ([]mods.Summary, error) {
	ttl := s.ModCacheTTL
	if ttl == 0 {
		ttl = defaultModCacheTTL
	}
	s.modsCacheMu.Lock()
	entry, has := s.modsCache[org]
	s.modsCacheMu.Unlock()
	if has && ttl > 0 && time.Since(entry.at) < ttl {
		return slices.Clone(entry.list), nil
	}
	list, err := s.Mods.List(ctx, org)
	if err != nil {
		if has {
			s.log.Warn("mods service unavailable, serving cached mod list", "org", org, "err", err)
			return slices.Clone(entry.list), nil
		}
		return nil, err
	}
	s.modsCacheMu.Lock()
	if s.modsCache == nil {
		s.modsCache = map[string]cachedModList{}
	}
	s.modsCache[org] = cachedModList{list: slices.Clone(list), at: time.Now()}
	s.modsCacheMu.Unlock()
	return list, nil
}

// currentModCan performs an authoritative, fail-closed lookup of a mod's live existence and
// current capability set directly against the mods service. It bypasses s.modsCache so deletions,
// redeploys on any org-server instance, and mods-service outages take effect immediately.
func (s *Server) currentModCan(ctx context.Context, org, name string) (map[string]bool, bool, error) {
	m, _, err := s.Mods.Get(ctx, org, name)
	if err != nil {
		var me *mods.Error
		if errors.Is(err, mods.ErrNotFound) || (errors.As(err, &me) && me.Code == "not_found") {
			return nil, false, nil
		}
		return nil, false, err
	}
	if m == nil {
		return nil, false, nil
	}
	return normalizeModCan(m.Can), true, nil
}

func normalizeModCan(can []string) map[string]bool {
	out := make(map[string]bool, len(can))
	for _, c := range can {
		out[c] = true
	}
	return out
}

// handleModRevoke records an ended mod call ID from the mods service so its signed cdx_ token
// cannot be reused after the Deno process exits. It is idempotent.
func (s *Server) handleModRevoke(w http.ResponseWriter, r *http.Request) {
	got := strings.TrimSpace(r.Header.Get(mods.SecretHeader))
	if s.ModsSecret == "" || subtle.ConstantTimeCompare([]byte(got), []byte(s.ModsSecret)) != 1 {
		writeError(w, http.StatusUnauthorized, "unauthorized", "invalid mods service secret")
		return
	}
	var in struct {
		CallID  string `json:"call_id"`
		Expires int64  `json:"expires"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.CallID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "call_id is required")
		return
	}
	if in.Expires <= 0 {
		in.Expires = time.Now().Add(mods.DefaultTimeout + time.Minute).UnixMilli()
	}
	if err := s.store.RevokeModCall(in.CallID, in.Expires); err != nil {
		storeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

const defaultModInstanceTTL = 30 * time.Second

func (s *Server) modInstanceTTL() time.Duration {
	if s.ModInstanceTTL > 0 {
		return s.ModInstanceTTL
	}
	return defaultModInstanceTTL
}

// handleModHeartbeat records a mods-service instance's heartbeat (or graceful stop).
func (s *Server) handleModHeartbeat(w http.ResponseWriter, r *http.Request) {
	got := strings.TrimSpace(r.Header.Get(mods.SecretHeader))
	if s.ModsSecret == "" || subtle.ConstantTimeCompare([]byte(got), []byte(s.ModsSecret)) != 1 {
		writeError(w, http.StatusUnauthorized, "unauthorized", "invalid mods service secret")
		return
	}
	var in struct {
		InstanceID string `json:"instance_id"`
		Stopped    bool   `json:"stopped"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.InstanceID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "instance_id is required")
		return
	}
	if err := s.store.BeatModInstance(in.InstanceID, in.Stopped); err != nil {
		storeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) invalidateModsCache(org string) {
	s.modsCacheMu.Lock()
	delete(s.modsCache, org)
	s.modsCacheMu.Unlock()
}

// modCapabilities returns the full set of capabilities a mod may request on this server:
// core capabilities plus every capability supplied by the registered extensions.
func (s *Server) modCapabilities() []string {
	return s.modCapabilitiesFor("")
}

// handleExt dispatches generic extension calls: POST /v1/{org}/ext/{name}/{method}.
func (s *Server) handleExt(w http.ResponseWriter, r *http.Request, c caller) {
	name := r.PathValue("name")
	method := r.PathValue("method")
	s.syncOrgExtensions(c.org)
	named := s.registry().Named(c.org, name)
	if len(named) == 0 {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("no extension named %q", name))
		return
	}
	for _, b := range named {
		if !mayCall(w, b, c) || b.CallMethod(w, r, c.ext(), method) {
			return
		}
	}
	msg := fmt.Sprintf("extension %q has no method %q", name, method)
	for _, b := range named {
		// Agents and commands know an MCP tool as list_issues, where the server may call it ListIssues.
		if m, ok := b.(*mcpBinding); ok {
			if t, ok := m.tool(func(t mcpTool) bool { return snake(t.Name) == snake(method) }); ok {
				msg += fmt.Sprintf("; the server calls it %q", t.Name)
			}
		}
	}
	writeError(w, http.StatusNotFound, "not_found", msg)
}

func (s *Server) handleMods(w http.ResponseWriter, r *http.Request, c caller) {
	if !s.modsOn(w) || !machinesOnly(w, c) {
		return
	}
	list, err := s.listModsCached(r.Context(), c.org)
	if err != nil {
		modError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleDeploy(w http.ResponseWriter, r *http.Request, c caller) {
	if !s.modsOn(w) || !machinesOnly(w, c) {
		return
	}
	var in struct {
		Source string `json:"source"`
		Agent  string `json:"agent"`
	}
	if !decode(w, r, &in) {
		return
	}
	meta, err := s.describeModForOrg(r.Context(), c.org, in.Source)
	if err != nil {
		modError(w, err)
		return
	}
	if err := s.checkModRequires(r.Context(), c.org, meta.Requires); err != nil {
		modError(w, err)
		return
	}
	ownerCap, _ := s.capabilityRequiresOwner(c.org, meta.Can)
	// An owner approves this mod by name, and this source: another file under the same name asks again.
	if !s.approveChange(w, r, c.org, c.machine, change{actModDeploy, meta.Name, hash(in.Source)}, ownerCap) {
		return
	}
	author := c.machine
	if in.Agent != "" {
		author = c.machine + "/" + in.Agent
	}
	res, err := s.Mods.Put(r.Context(), c.org, author, in.Source, meta)
	if err != nil {
		modError(w, err)
		return
	}
	s.invalidateModsCache(c.org)
	writeJSON(w, http.StatusOK, res)
}

// handleCall runs a mod for a machine (the CLI, an agent) or for another mod with "call".
func (s *Server) handleCall(w http.ResponseWriter, r *http.Request, c caller) {
	if !s.modsOn(w) || !allowed(w, c, "call") {
		return
	}
	var in struct {
		Input json.RawMessage `json:"input"`
		Agent string          `json:"agent"`
	}
	if !decode(w, r, &in) {
		return
	}
	s.allowLongWrite(w)
	who, depth := mods.Caller{Kind: "machine", Machine: c.machine}, 0
	switch {
	case c.mod != nil:
		who, depth = mods.Caller{Kind: "mod", Mod: c.mod.Mod}, c.mod.Depth+1
	case in.Agent != "":
		who = mods.Caller{Kind: "agent", Machine: c.machine, Agent: c.machine + "/" + in.Agent}
	}
	if c.mod != nil {
		who.OriginHost = c.mod.OriginHost
		who.OriginMachine = c.mod.OriginMachine
		for _, spec := range s.registry().Capabilities(c.org) {
			if spec.RequiresOwner && !c.mod.Can[spec.Name] {
				who.BlockedCaps = append(who.BlockedCaps, spec.Name)
			}
		}
	} else if pool.IsAgentMachine(c.machine) {
		who.OriginHost = c.host
		who.OriginMachine = c.machine
	}
	out, err := s.Mods.Call(r.Context(), c.org, r.PathValue("name"), in.Input, who, depth)
	if err != nil {
		modError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]json.RawMessage{"output": out})
}

// allowLongWrite lets a response wait for a mod to finish: the HTTP server's
// write timeout is far shorter than a mod's time limit.
func (s *Server) allowLongWrite(w http.ResponseWriter) {
	timeout := mods.DefaultTimeout
	if t, ok := s.Mods.(interface{ CallTimeout() time.Duration }); ok && t.CallTimeout() > 0 {
		timeout = t.CallTimeout()
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(timeout + time.Minute))
}
