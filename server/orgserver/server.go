package orgserver

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/mods"
	"contextdrop.dev/context-drop/server/cloudvm"
	"contextdrop.dev/context-drop/server/db"
	"contextdrop.dev/context-drop/server/llm"
	"contextdrop.dev/context-drop/server/mcpremote"
)

// Server serves the org endpoints.
type Server struct {
	cloud      cloudManager
	grantCloud func(context.Context, string, string, string) (map[string]any, error)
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
	// Extensions connect orgs to where their people talk.
	Extensions []sdk.Extension
	// ExtensionsOff is set where the server was built with extensions and runs none of them, for want of the
	// key their tokens are sealed with (CONTEXT_DROP_TOKEN_KEY): the console says so where it would list them.
	ExtensionsOff bool
	// Registry holds all registered extensions (bundled in-process and remote) fed by manifests.
	Registry *sdk.MemoryRegistry
	// mux is every route of the server's, and api the API's (registerAPI).
	mux, api *http.ServeMux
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
	// MessagesKept is how long messages are kept (default DefaultMessagesKept); zero or less keeps only the
	// ones people have yet to read.
	MessagesKept time.Duration
	// Push calls browsers' push services (default: a client that reaches only public addresses).
	Push *http.Client
	// Telemetry takes product events and the console's errors; nil sends none.
	Telemetry Telemetry
	// HostedSignupAlerts marks production signups for an anonymous PostHog alert.
	HostedSignupAlerts bool
	signups            limiter
	devices            limiter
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
	s := &Server{store: store, adminToken: adminToken, log: log, machines: map[key]*machine{}, ID: newID(), MessagesKept: DefaultMessagesKept, Push: pushClient()}
	if m, err := cloudvm.FromEnv(); err != nil {
		s.log.Error("invalid cloud VM configuration")
	} else if m != nil {
		s.cloud = m
	}
	s.grantCloud = s.cloudCredentials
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
	if s.cloud != nil {
		background.Go(func() { s.cloudLoop(ctx) })
	}
	stopBG := func() {
		s.mu.Lock()
		s.bgStopping = true
		s.mu.Unlock()
		s.bgWG.Wait()
	}
	defer stopBG()
	for _, e := range s.Extensions {
		if b, ok := e.(sdk.Background); ok {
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
			if err := s.store.sweepMessages(s.MessagesKept); err != nil {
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
	mux.HandleFunc("POST /v1/{org}/invite", s.authed(s.joinedOrMod(s.handleInvite)))
	mux.HandleFunc("GET /v1/{org}/connect", s.authed(s.joinedOrMod(s.handleConnect)))
	mux.HandleFunc("POST /v1/{org}/leave", s.authed(s.joinedOrMod(s.handleLeave)))
	mux.HandleFunc("POST /v1/{org}/machines", s.authed(s.handleMachines))
	mux.HandleFunc("POST /v1/{org}/machines/remove", s.authed(s.joinedOrMod(s.handleRemoveMachine)))
	mux.HandleFunc("POST /v1/{org}/list", s.authed(s.handleList))
	mux.HandleFunc("POST /v1/{org}/links", s.authed(s.joinedOrMod(s.handleLinks)))
	mux.HandleFunc("POST /v1/{org}/list/view", s.authed(s.joinedOrMod(s.handleListView)))
	mux.HandleFunc("POST /v1/{org}/read", s.authed(s.joinedOrMod(s.handleRead)))
	mux.HandleFunc("POST /v1/{org}/send", s.authed(s.joinedOrMod(s.handleSend)))
	mux.HandleFunc("POST /v1/{org}/events", s.authed(s.handleAgentEvents))
	mux.HandleFunc("POST /v1/{org}/conversations", s.authed(s.handleConversations))
	mux.HandleFunc("POST /v1/{org}/ask", s.authed(s.joinedOrMod(s.handleAsk)))
	mux.HandleFunc("POST /v1/{org}/name", s.authed(s.handleName))
	mux.HandleFunc("POST /v1/{org}/start", s.authed(s.joinedOrMod(s.handleStart)))
	mux.HandleFunc("POST /v1/{org}/start/sessions", s.authed(s.joinedOrMod(s.handleStartSessions)))
	mux.HandleFunc("POST /v1/{org}/peek", s.authed(s.handlePeek))
	mux.HandleFunc("POST /v1/{org}/keys", s.authed(s.handleKeys))
	mux.HandleFunc("POST /v1/{org}/stop", s.authed(s.joinedOrMod(s.handleStop)))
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
	s.registerMessages(mux)
	s.registerNames(mux)
	s.registerLinks(mux)
	s.registerTailnet(mux)
	s.registerExtensions(mux)
}

// The responses every endpoint writes, and how it reads a request, are the extension SDK's.
var (
	writeJSON  = sdk.WriteJSON
	writeError = sdk.WriteError
	fail       = sdk.Fail
	decode     = sdk.Decode
)

func storeError(w http.ResponseWriter, err error) {
	var gone *goneError
	var refused *refusedError
	var perr *pool.Error
	switch {
	case errors.As(err, &perr):
		fail(w, perr)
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
	joinedAt     time.Time // when the machine joined; zero for a hosted one
	// node is the tailnet device a machine is bound to, or empty.
	node string
	mod  *mods.Grant
}

// session is the full ID of the agent on the caller's machine that a request says it is from, or empty.
func (c caller) session(agent string) string {
	id := c.machine + "/" + agent
	if _, _, ok := pool.SplitID(id); !ok {
		return ""
	}
	return id
}

// originOn is who machine is told asks to start or stop agents on it, for it to decide: the caller's
// machine, the person who added it, and whether they added both.
func (s *Server) originOn(c caller, machine string) *pool.Origin {
	if cloudName.MatchString(c.machine) {
		return &pool.Origin{Machine: c.machine}
	}
	return &pool.Origin{Machine: c.machine, SameOwner: s.store.SameOwner(c.org, c.machine, machine), Owner: s.store.Owner(c.org, c.machine)}
}

// sender is the name the caller's messages arrive under, with the label it gave itself.
func (c caller) sender(label string) string {
	if c.mod != nil {
		return "mod " + c.mod.Mod
	}
	return sender(label, c.machine)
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
		if strings.HasPrefix(tok, apiKeyPrefix) {
			s.api.ServeHTTP(w, r) // a person's key or an app's: the path is the API's, not an org's
			return
		}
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
			if cloudName.MatchString(m.Name) {
				switch r.Pattern {
				case "POST /v1/{org}/invite", "POST /v1/{org}/leave", "POST /v1/{org}/machines/remove":
					writeError(w, 403, "forbidden", "guest agents cannot change machine membership")
					return
				}
			}
			h(w, r, caller{org: m.Org, machine: m.Name, node: m.Node, joinedAt: m.JoinedAt})
			return
		}
		writeError(w, http.StatusUnauthorized, "unauthorized", "this credential is not a member of org "+r.PathValue("org"))
	}
}

// machineSource names the caller's machine as it joined the org, not a later one that joins under the same name.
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

// writeAgentError answers a request for an agent that is not there, or an ID that names none.
func writeAgentError(w http.ResponseWriter, err error) {
	failAs(w, err, http.StatusBadRequest, "bad_request")
}

// failAs answers with err: as it says when it is a pool.Error, else as status and code.
func failAs(w http.ResponseWriter, err error, status int, code string) {
	var perr *pool.Error
	if errors.As(err, &perr) {
		fail(w, perr)
		return
	}
	writeError(w, status, code, err.Error())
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
