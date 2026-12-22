package servermain

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/api"
	"contextdrop.dev/context-drop/internal/billing"
	"contextdrop.dev/context-drop/internal/config"
	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/inbox"
	"contextdrop.dev/context-drop/internal/llm"
	"contextdrop.dev/context-drop/internal/mods"
	"contextdrop.dev/context-drop/internal/modsserver"
	"contextdrop.dev/context-drop/internal/orgserver"
	"contextdrop.dev/context-drop/internal/storage"
	"contextdrop.dev/context-drop/internal/tailnet/tsnode"
	"contextdrop.dev/context-drop/internal/telemetry"
)

var exit = os.Exit

// Main runs the Context Drop HTTP server CLI entrypoint.
// Extensions compiled into the binary register themselves via init() before Main runs.
func Main() {
	if wantsHelp(os.Args[1:]) {
		fmt.Fprint(os.Stdout, serverHelp)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "import" {
		if err := importState(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			exit(1)
		}
		return
	}
	if err := run(); err != nil {
		slog.Error("server failed", "err", err)
		exit(1)
	}
}

const serverHelp = `Run the Context Drop HTTP server.

Usage:
  context-drop-server
  context-drop-server import ORGS_JSON [MODS_DIR]   copy an older server's state into the database

Configuration is provided with environment variables:
  CONTEXT_DROP_ADDR                  listen address (default :8080)
  CONTEXT_DROP_BASE_URL              public base URL for generated drop links
  CONTEXT_DROP_STORAGE               storage backend: local or gcs (default local)
  CONTEXT_DROP_DATA_DIR              data directory for local storage (default .data)
  CONTEXT_DROP_GCS_BUCKET            GCS bucket for gcs storage
  CONTEXT_DROP_GCS_PREFIX            optional GCS object prefix
  CONTEXT_DROP_UPLOAD_TOKEN          optional bearer token (unset allows public uploads)
  CONTEXT_DROP_DEFAULT_TTL           default drop TTL (default 24h)
  CONTEXT_DROP_MAX_TTL               maximum drop TTL (default 168h)
  CONTEXT_DROP_MAX_BYTES             maximum upload size in bytes (default 26214400)
  CONTEXT_DROP_UPLOADS_PER_HOUR      anonymous uploads per client IP per hour (default 60, 0 = off)
  CONTEXT_DROP_UPLOAD_BYTES_PER_HOUR anonymous upload bytes per client IP per hour (default 262144000, 0 = off)
  CONTEXT_DROP_PROXY_HOPS            trusted proxies in front appending X-Forwarded-For (Cloud Run: 1; GCP HTTPS LB: 2)
  CONTEXT_DROP_ADMIN_TOKEN           bearer token for creating orgs (unset disables org creation)
  CONTEXT_DROP_OPEN_SIGNUP           true lets anyone create an org with cdrop init (5 an hour per address)
  CONTEXT_DROP_DATABASE_URL          Postgres URL or DSN; servers sharing one database act as one (unset uses SQLite)
  CONTEXT_DROP_ORG_STATE             SQLite database of orgs, machines, and extensions (default <data dir>/orgs.db; a .json path is imported once). On GCS storage it is backed up to state/ in the bucket
  CONTEXT_DROP_DENO                  Deno executable for in-process mods (default: deno on PATH; without it or CONTEXT_DROP_MODS_URL, mods are off)
  CONTEXT_DROP_MODS_URL              remote context-drop-mods service URL (unset runs mods in-process on loopback when Deno is installed)
  CONTEXT_DROP_MODS_SECRET           shared secret for org-server <-> mods-service auth and signed cdx_ tokens
  CONTEXT_DROP_MODS_DB               database URL or SQLite path for in-process mods (default <data dir>/mods.db, or CONTEXT_DROP_DATABASE_URL on Postgres)
  CONTEXT_DROP_MODS_API              org-server callback URL mods call in remote mode (default: CONTEXT_DROP_BASE_URL)
  CONTEXT_DROP_MODS_IAM_AUTH         true/false to force or disable Cloud Run IAM ID tokens to CONTEXT_DROP_MODS_URL (default: auto for *.run.app)
  CONTEXT_DROP_MODS_DIR              legacy on-disk mods directory imported once on startup (default <data dir>/mods)
  CONTEXT_DROP_TOKEN_KEY             seals stored extension secrets (default: made once, in token.key beside the SQLite database)
  CONTEXT_DROP_HOST_SECRET           optional signing secret for remote extensions' cde_ Host API tokens
  CONTEXT_DROP_GITHUB_CLIENT_ID      GitHub OAuth app people sign in to the dashboard with, and its
  CONTEXT_DROP_GITHUB_CLIENT_SECRET    secret (callback: <console URL>/auth/github/callback)
  CONTEXT_DROP_GOOGLE_CLIENT_ID      Google OAuth client for the same, and its
  CONTEXT_DROP_GOOGLE_CLIENT_SECRET    secret (callback: <console URL>/auth/google/callback)
                                     With neither, there are no accounts: machines join with invites
  CONTEXT_DROP_MESSAGE_DAYS          days the console's Messages page keeps what agents said to each other
                                     (default 30; 0 keeps none)
  CONTEXT_DROP_CONSOLE_URL           origin the dashboard is served at, on its own host (default: the
                                     root of the base URL); set, the base URL serves a home page and the API
  CONTEXT_DROP_TAILSCALE             true runs the server inside your Tailscale network, at
                                     https://context-drop.<tailnet>.ts.net and nowhere public: the tailnet
                                     says who people and machines are, so there are no accounts or invites
  TS_AUTHKEY                         auth key that joins the tailnet (unset: open the link the server logs)
  CONTEXT_DROP_TAILSCALE_HOSTNAME    the server's name in the tailnet (default context-drop)
  CONTEXT_DROP_TAILSCALE_DIR         where its tailnet device keys are kept (default <data dir>/tailscale)
  CONTEXT_DROP_TAILSCALE_GRANTS_ONLY true takes orgs' people only from the tailnet policy's grants
  CONTEXT_DROP_TAILSCALE_FUNNEL      true also serves extension webhooks, and nothing else, to
                                     the internet through Tailscale Funnel
  CONTEXT_DROP_AGENTS_WORKER          the address of the hires' worker (hires-worker), which runs them
                                     on pi-durable; unset, this server runs no hires
  CONTEXT_DROP_AGENTS_WORKER_TOKEN    the secret the worker takes calls with (its AGENTS_WORKER_TOKEN)
  CONTEXT_DROP_AGENTS_API             the address the worker reaches this server at (default: the base URL)
  CONTEXT_DROP_AGENTS_KEY             a model API key for hires of orgs that bring none (unset: every
                                     org brings its own), from Anthropic, OpenAI, Google, or OpenRouter
  CONTEXT_DROP_AGENTS_PROVIDER        whose key that is, when the key does not show it
  CONTEXT_DROP_AGENTS_MODEL           the model for it (default: the provider's usual one)
  CONTEXT_DROP_AGENTS_BASE_URL        an OpenAI-compatible endpoint the key is for, instead of a provider
  CONTEXT_DROP_E2B_KEY               an E2B API key for hires' computers, for orgs that bring none
                                     (unset: an agent has a computer only with its org's own key)
  CONTEXT_DROP_E2B_TEMPLATE          the E2B template their computers are made from (default base)
  CONTEXT_DROP_BILLING_URL           the billing service (billing/); set, those computers run only for orgs that
                                     pay for them, and are billed by the second
  CONTEXT_DROP_BILLING_TOKEN         the secret this server and the billing service share
  CONTEXT_DROP_POSTHOG_KEY           a PostHog project key: sends the console's screens, signups, a few
                                     activity-log events and message counts (needs CONTEXT_DROP_TOKEN_KEY).
                                     Hosted signup alerts contain no email or person identifier.
                                     Unset: nothing is sent.
  CONTEXT_DROP_POSTHOG_HOST          the PostHog to send them to (default https://us.i.posthog.com)
  CONTEXT_DROP_SENTRY_DSN            a Sentry DSN: reports the server's panics and logged errors, and the
                                     console's script errors, scrubbed of data (unset: none are sent)
  CONTEXT_DROP_SENTRY_ENVIRONMENT    the Sentry environment they are reported under (default production)
`

func wantsHelp(args []string) bool {
	return len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help")
}

func run() error {
	cfg, err := config.LoadServerConfig()
	if err != nil {
		return err
	}
	return runWithConfig(context.Background(), cfg)
}

func runWithConfig(ctx context.Context, cfg config.ServerConfig) error {
	var node *tsnode.Node
	if cfg.Tailscale {
		// The server's address in the tailnet is its base URL, so it joins before anything is built.
		var err error
		if node, err = tsnode.Start(ctx, tsnode.Options{Hostname: cfg.TailscaleHostname, Dir: cfg.TailscaleDir}); err != nil {
			return err
		}
		defer node.Close()
		if cfg.BaseURL == "" {
			cfg.BaseURL = node.URL()
		}
		if cfg.BaseURL == "" {
			return fmt.Errorf("the tailnet gives its devices no HTTPS names: turn on MagicDNS and HTTPS certificates in its DNS settings (https://tailscale.com/s/https)")
		}
	}
	tel, err := newTelemetry(cfg)
	if err != nil {
		return err
	}
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		tel.Close(sctx)
		cancel()
	}()
	store, err := newStore(ctx, cfg)
	if err != nil {
		return err
	}
	orgs, stopMods, err := newOrgServer(ctx, cfg, store)
	if err != nil {
		return err
	}
	defer func() {
		if stopMods != nil {
			sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = stopMods(sctx)
			cancel()
		}
	}()
	httpServer := newHTTPServer(cfg, store, orgs)
	if tel != nil {
		orgs.Telemetry = tel
		orgs.HostedSignupAlerts = tel.Analytics() && productionConsole(cfg)
		httpServer.Handler = tel.Recover(httpServer.Handler)
	}
	var onTailnet []listening
	if node != nil {
		if onTailnet, err = listenOnTailnet(node, cfg, httpServer.Handler, orgs); err != nil {
			return err
		}
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	startCleanup(ctx, store, cfg)
	ran := make(chan struct{})
	go func() {
		orgs.Run(ctx)
		close(ran)
	}()

	err = serve(ctx, httpServer, cfg, onTailnet...)
	// The org server puts away what it was in the middle of, such as a hire's conversation,
	// before the process goes; a server told to stop is given seconds, so it is not waited on for long.
	stop()
	select {
	case <-ran:
	case <-time.After(8 * time.Second):
		slog.Warn("stopped before the org server had put everything away")
	}
	return err
}

// productionConsole uses deployment settings, never a request's Host header.
func productionConsole(cfg config.ServerConfig) bool {
	return os.Getenv("K_SERVICE") == "context-drop" && (cfg.BaseURL == "https://contextdrop.dev" || cfg.BaseURL == "https://cdrop.dev") &&
		(cfg.ConsoleURL == "https://console.contextdrop.dev" || cfg.ConsoleURL == "https://app.cdrop.dev") &&
		(cfg.PostHogHost == "" || cfg.PostHogHost == telemetry.DefaultPostHogHost) &&
		(cfg.SentryEnvironment == "" || cfg.SentryEnvironment == "production")
}

// newTelemetry is where the server sends product events and errors, when its environment names
// PostHog or Sentry; nil otherwise, which sends nothing. With Sentry, every error the server logs is
// reported too.
func newTelemetry(cfg config.ServerConfig) (*telemetry.Client, error) {
	tel, err := telemetry.New(telemetry.Config{
		PostHogKey:  cfg.PostHogKey,
		PostHogHost: cfg.PostHogHost,
		SentryDSN:   cfg.SentryDSN,
		Environment: cfg.SentryEnvironment,
		Release:     os.Getenv("K_REVISION"),
		Salt:        cfg.TokenKey,
	})
	if err != nil || tel == nil {
		return nil, err
	}
	if tel.Errors() {
		slog.SetDefault(slog.New(tel.Handler(slog.NewTextHandler(os.Stderr, nil))))
	}
	slog.Info("telemetry is on", "analytics", tel.Analytics(), "errors", tel.Errors())
	return tel, nil
}

// listening is a listener the server serves beside its main one, and what it serves there.
type listening struct {
	what string
	ln   net.Listener
	h    http.Handler
}

// listenOnTailnet opens the server's listeners in its tailnet. HTTPS there serves everything, to
// requests that each carry the device they came from. Port 80 only sends people on to HTTPS. With
// Funnel, the public internet reaches extension webhooks, and nothing else.
func listenOnTailnet(node *tsnode.Node, cfg config.ServerConfig, h http.Handler, orgs *orgserver.Server) ([]listening, error) {
	tls, err := node.ListenTLS()
	if err != nil {
		return nil, fmt.Errorf("serve HTTPS on the tailnet: %w", err)
	}
	out := []listening{{"tailnet", tls, node.Identify(h)}}
	if plain, err := node.Listen(":80"); err != nil {
		slog.Warn("not listening on the tailnet's port 80", "err", err)
	} else {
		out = append(out, listening{"tailnet port 80", plain, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// 308 keeps the method and body, so a CLI given the plain address still gets through.
			http.Redirect(w, r, node.URL()+r.URL.RequestURI(), http.StatusPermanentRedirect)
		})})
	}
	if cfg.TailscaleFunnel {
		funnel, err := node.ListenFunnel()
		if err != nil {
			return nil, fmt.Errorf("open Funnel for webhooks (the tailnet policy must give this device the funnel attribute): %w", err)
		}
		out = append(out, listening{"funnel, webhooks only", funnel, api.SecureHeaders(orgs.PublicHandler())})
	}
	return out, nil
}

// stateBackup is where the org database is copied, so a lost disk loses at most a few minutes.
type stateBackup interface {
	PutState(ctx context.Context, name, path string) error
	GetState(ctx context.Context, name, path string) (bool, error)
}

// backupEvery is how often the org database is copied to the bucket, when it changed.
const backupEvery = 5 * time.Minute

func newOrgServer(ctx context.Context, cfg config.ServerConfig, drops storage.Store) (*orgserver.Server, func(context.Context) error, error) {
	path := cfg.OrgState
	if path == "" {
		path = filepath.Join(cfg.DataDir, "orgs.db")
	}
	if cfg.Database != "" {
		path = cfg.Database
	}
	backup, _ := drops.(stateBackup)
	if cfg.Database != "" {
		backup = nil // Postgres keeps its own backups
	}
	if backup != nil {
		if err := restoreState(ctx, backup, path); err != nil {
			return nil, nil, fmt.Errorf("restore the org database: %w", err)
		}
	}
	st, err := orgserver.OpenStore(path)
	if err != nil {
		return nil, nil, err
	}
	if objects, ok := drops.(storage.Objects); ok {
		st.SetObjects(objects) // photos go where drops do: the bucket, or the data directory
	}
	if backup != nil {
		go backUpState(ctx, backup, st)
	}
	s := orgserver.New(st, cfg.AdminToken, nil)
	// Cloud Run names each deploy's revision, and keeps the last one's servers alive beside the new ones
	// while their connections are open.
	s.Build = os.Getenv("K_REVISION")
	s.Model = llm.New(cfg.OpenAIAPIKey, cfg.LLMModel)
	s.OpenSignup = cfg.OpenSignup
	s.Tailnet, s.GrantsOnly = cfg.Tailscale, cfg.TailscaleGrantsOnly
	hops := cfg.ProxyHops
	s.ClientIP = func(r *http.Request) string { return api.ClientIP(r, hops) }
	s.PublicURL = cfg.BaseURL
	s.ConsoleURL = cfg.ConsoleURL
	s.OldConsoleURL = cfg.OldConsoleURL
	s.CallbackURL = cfg.CallbackURL
	s.ChatKept = time.Duration(cfg.MessageDays) * 24 * time.Hour
	if s.Logins, err = logins(cfg); err != nil {
		return nil, nil, err
	}
	key := cfg.TokenKey
	if key == "" && cfg.Database == "" && backup == nil {
		// One server on its own disk: keep the key beside the database, so extensions work with no setup.
		if key, err = loadOrCreateKey(filepath.Join(filepath.Dir(path), "token.key")); err != nil {
			return nil, nil, err
		}
	}
	if cfg.HostSecret != "" {
		s.ExtSecret = cfg.HostSecret
	}
	var stopMods func(context.Context) error
	if cfg.ModsURL != "" {
		if cfg.ModsSecret == "" {
			return nil, nil, fmt.Errorf("CONTEXT_DROP_MODS_URL requires CONTEXT_DROP_MODS_SECRET")
		}
		modsAPI := cfg.ModsAPI
		if modsAPI == "" {
			modsAPI = cfg.BaseURL
		}
		s.ModsSecret = cfg.ModsSecret
		s.Mods = &mods.HTTPClient{
			BaseURL: cfg.ModsURL,
			Secret:  cfg.ModsSecret,
			APIBase: modsAPI,
			IAMAuth: cfg.ModsIAMAuth,
		}
	} else if rt, err := modsserver.NewRuntime(cfg.Deno); err != nil {
		slog.Warn("mods are off", "err", err)
	} else {
		modsSecret, err := deriveModsSecret(cfg.ModsSecret, key)
		if err != nil {
			_ = rt.Close()
			return nil, nil, err
		}
		modsDBPath := cfg.ModsDB
		if modsDBPath == "" {
			if cfg.Database != "" {
				modsDBPath = cfg.Database
			} else {
				modsDBPath = filepath.Join(filepath.Dir(path), "mods.db")
			}
		}
		var mdb *db.DB
		var closeMDB bool
		if modsDBPath == path {
			mdb = st.DB()
		} else {
			mdb, err = db.Open(modsDBPath)
			if err != nil {
				_ = rt.Close()
				return nil, nil, fmt.Errorf("open mods database: %w", err)
			}
			closeMDB = true
		}
		ms, err := modsserver.OpenStore(mdb)
		if err != nil {
			if closeMDB {
				_ = mdb.Close()
			}
			_ = rt.Close()
			return nil, nil, err
		}
		if closeMDB {
			if n, err := ms.MigrateFrom(ctx, st.DB()); err != nil {
				_ = mdb.Close()
				_ = rt.Close()
				return nil, nil, fmt.Errorf("migrate legacy mod tables: %w", err)
			} else if n > 0 {
				slog.Info("migrated legacy mod rows into mods database", "count", n, "db", modsDBPath)
			}
		}
		dir := cfg.ModsDir
		if dir == "" {
			dir = filepath.Join(cfg.DataDir, "mods")
		}
		if n, err := ms.ImportDir(dir); err != nil {
			if closeMDB {
				_ = mdb.Close()
			}
			_ = rt.Close()
			return nil, nil, fmt.Errorf("import mods from %s: %w", dir, err)
		} else if n > 0 {
			slog.Info("imported mods from disk", "count", n, "dir", dir)
		}
		client, stopLoopback, err := modsserver.StartLoopback(ms, rt, loopback(cfg.Addr), modsSecret, mods.DefaultTimeout, nil)
		if err != nil {
			if closeMDB {
				_ = mdb.Close()
			}
			_ = rt.Close()
			return nil, nil, fmt.Errorf("start in-process mods service: %w", err)
		}
		s.ModsSecret = modsSecret
		s.Mods = client
		stopMods = func(sctx context.Context) error {
			err := stopLoopback(sctx)
			if closeMDB {
				_ = mdb.Close()
			}
			return err
		}
	}
	if key != "" {
		st.SetSealKey(key)
	}
	var model extensionapi.Model
	if s.Model != nil {
		model = s.Model
	}
	built, err := extensionapi.BuildAll(ctx, extensionapi.BuildContext{
		Getenv:      os.Getenv,
		Log:         slog.Default(),
		Model:       model,
		HasTokenKey: key != "",
	})
	if err != nil {
		return nil, stopMods, err
	}
	if key == "" {
		slog.Info("extensions that seal tokens are off (set CONTEXT_DROP_TOKEN_KEY to turn them on)")
		s.ExtensionsOff = len(extensionapi.Registered()) > 0
		s.Extensions = append(s.Extensions, &inbox.Ext{})
		return s, stopMods, nil
	}
	s.Extensions = append(s.Extensions, built...)
	// People are reached over the API too, after the ways the org connected.
	s.Extensions = append(s.Extensions, &inbox.Ext{})
	s.Loopback = loopback(cfg.Addr)
	agents := newAgents(cfg)
	if err := bill(ctx, cfg, st, s, agents); err != nil {
		return nil, stopMods, err
	}
	s.Extensions = append(s.Extensions, agents)
	return s, stopMods, nil
}

// newAgents is the extension that runs orgs' hires, which an org has none of until it makes one.
func newAgents(cfg config.ServerConfig) *hires.Ext {
	agentsAPI := cfg.AgentsAPI
	if agentsAPI == "" {
		agentsAPI = cfg.BaseURL
	}
	return &hires.Ext{Worker: cfg.AgentsWorker, WorkerToken: cfg.AgentsWorkerToken, API: agentsAPI, Key: cfg.AgentsKey, E2BKey: cfg.E2BKey, E2BTemplate: cfg.E2BTemplate,
		Default: hires.Model{Provider: cfg.AgentsProvider, Model: cfg.AgentsModel, BaseURL: cfg.AgentsBaseURL}}
}

// bill has the server bill orgs for hires' computers on its E2B account, when it has a billing
// service: each message holds its computer time against what the org paid for, and the time is sent on.
func bill(ctx context.Context, cfg config.ServerConfig, st *orgserver.Store, s *orgserver.Server, agents *hires.Ext) error {
	if (cfg.BillingURL == "") != (cfg.BillingToken == "") {
		return fmt.Errorf("billing needs both CONTEXT_DROP_BILLING_URL and CONTEXT_DROP_BILLING_TOKEN")
	}
	if cfg.BillingURL == "" {
		return nil
	}
	computers, err := billing.New(st.DB(), &billing.Client{URL: cfg.BillingURL, Token: cfg.BillingToken}, st.OrgCreated, slog.Default())
	if err != nil {
		return fmt.Errorf("billing: %w", err)
	}
	agents.Computers = computers
	if key := os.Getenv("CONTEXT_DROP_INFERENCE_SIGNING_KEY"); key != "" {
		if len(key) < 32 || !strings.HasPrefix(cfg.BillingURL, "https://") {
			return fmt.Errorf("inference requires HTTPS billing and a signing key of at least 32 bytes")
		}
		if agents.Worker != "" && agents.E2BKey != "" {
			s.InferenceComputer = func(ctx context.Context, org string) string {
				if agents.PrepaidReady(ctx, org) {
					return "managed"
				}
				return "setup"
			}
			agents.PrepaidComputer = computers.Billing.PrepaidComputer
			agents.Prepaid = func(org, owner, hire, job, hold string) (hires.Model, string, error) {
				created, ok, err := st.OrgCreated(org)
				if err != nil || !ok || job == "" || (hire != "probe" && st.Role(org, owner) != "owner") {
					return hires.Model{}, "", fmt.Errorf("cannot authorize prepaid inference")
				}
				raw, _ := json.Marshal(struct {
					Org, Hire, Job, Hold string
					Expires              int64
				}{org + "@" + created.UTC().Format(time.RFC3339Nano), hire, job, hold, time.Now().Add(30 * time.Minute).Unix()})
				payload := base64.RawURLEncoding.EncodeToString(raw)
				mac := hmac.New(sha256.New, []byte(key))
				mac.Write([]byte("inference-v1:" + payload))
				return hires.Model{Provider: "cdrop-prepaid", Model: "gpt-6-luna", BaseURL: strings.TrimRight(cfg.BillingURL, "/") + "/v1/inference"}, payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
			}
		}
	}
	s.BillingToken, s.BillingURL = cfg.BillingToken, cfg.BillingURL
	// A deleted org's time not yet sent is kept with its deletion, which billing is told of soon after.
	s.OrgDeleting = computers.OrgDeleting
	s.OrgDeleted = func(string) { computers.Kick() }
	// The sender runs with the org server, so it stops, and is waited for, when the server is told to.
	s.Tasks = append(s.Tasks, computers.Run)
	slog.Info("hires' computers on the server's E2B account are billed", "billing", cfg.BillingURL)
	return nil
}

// logins are the ways people sign in to the dashboard: the OAuth apps the config names, or none.
func logins(cfg config.ServerConfig) ([]*orgserver.Login, error) {
	var out []*orgserver.Login
	if (cfg.GitHubClientID == "") != (cfg.GitHubClientSecret == "") {
		return nil, fmt.Errorf("GitHub sign-in needs both CONTEXT_DROP_GITHUB_CLIENT_ID and CONTEXT_DROP_GITHUB_CLIENT_SECRET")
	}
	if (cfg.GoogleClientID == "") != (cfg.GoogleClientSecret == "") {
		return nil, fmt.Errorf("Google sign-in needs both CONTEXT_DROP_GOOGLE_CLIENT_ID and CONTEXT_DROP_GOOGLE_CLIENT_SECRET")
	}
	if cfg.GitHubClientID != "" {
		out = append(out, orgserver.GitHubLogin(cfg.GitHubClientID, cfg.GitHubClientSecret, cfg.GitHubURL, cfg.GitHubAPIURL))
	}
	if cfg.GoogleClientID != "" {
		out = append(out, orgserver.GoogleLogin(cfg.GoogleClientID, cfg.GoogleClientSecret))
	}
	return out, nil
}

// deriveModsSecret picks the HMAC secret for signed mod tokens: explicit CONTEXT_DROP_MODS_SECRET
// first, else derived from TokenKey (so multi-replica monolith deployments agree without new env),
// else an ephemeral random secret for a single in-process server.
func deriveModsSecret(explicit, tokenKey string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if tokenKey != "" {
		sum := sha256.Sum256([]byte("context-drop-mods-token:" + tokenKey))
		return hex.EncodeToString(sum[:]), nil
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// loadOrCreateKey reads the token key at path, making a random one the first time.
func loadOrCreateKey(path string) (string, error) {
	if b, err := os.ReadFile(path); err == nil {
		if key := strings.TrimSpace(string(b)); key != "" {
			return key, nil
		}
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("read the token key: %w", err)
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	key := hex.EncodeToString(buf)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(key+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("save the token key: %w", err)
	}
	slog.Info("made a token key for extension tokens; back it up with the database", "path", path)
	return key, nil
}

// restoreState downloads the last backup when the server has no org state on disk, as on a new VM.
func restoreState(ctx context.Context, b stateBackup, path string) error {
	base := strings.TrimSuffix(strings.TrimSuffix(path, ".json"), ".db")
	db := base + ".db"
	for _, p := range []string{db, base + ".json"} {
		if _, err := os.Stat(p); err == nil {
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(db), 0o700); err != nil {
		return err
	}
	ok, err := b.GetState(ctx, "orgs.db", db)
	if ok {
		slog.Info("restored the org database from its backup", "path", db)
	}
	return err
}

// backUpState copies the org database to the bucket every few minutes, when it changed, and keeps
// one copy per day. It uploads at least daily even when nothing changed, since the bucket's lifecycle
// rule deletes objects after a few days.
func backUpState(ctx context.Context, b stateBackup, st *orgserver.Store) {
	tmp := st.Path() + ".backup"
	var last time.Time
	t := time.NewTicker(backupEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		wrote, err := st.Snapshot(tmp, time.Since(last) > 24*time.Hour)
		if err == nil && wrote {
			err = b.PutState(ctx, "orgs.db", tmp)
			if err == nil {
				err = b.PutState(ctx, "daily/orgs-"+time.Now().UTC().Format("2006-01-02")+".db", tmp)
			}
			if err == nil {
				last = time.Now()
			} else {
				st.Unsnapshotted() // try again next tick
			}
		}
		if err != nil {
			slog.Warn("back up the org database", "err", err)
		}
		_ = os.Remove(tmp)
	}
}

// loopback is the URL mods use to call this server from the same host.
func loopback(addr string) string {
	_, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		port = "8080"
	}
	return "http://127.0.0.1:" + port
}

func newHTTPServer(cfg config.ServerConfig, store storage.Store, orgs *orgserver.Server) *http.Server {
	apiServer := api.NewServer(api.Options{
		BaseURL:     cfg.BaseURL,
		Store:       store,
		UploadToken: cfg.UploadToken,
		DefaultTTL:  cfg.DefaultTTL,
		MaxTTL:      cfg.MaxTTL,
		MaxBytes:    cfg.MaxBytes,

		UploadsPerHour:     cfg.UploadsPerHour,
		UploadBytesPerHour: cfg.UploadBytesPerHour,
		ProxyHops:          cfg.ProxyHops,
		Orgs:               orgs,
	})

	handler := apiServer.Handler()
	if cfg.BaseURL == "https://cdrop.dev" && cfg.ConsoleURL == "https://app.cdrop.dev" {
		handler = redirectLegacyHosts(handler, cfg.RetireLegacyHosts)
	}
	return &http.Server{
		Addr:              cfg.Addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       70 * time.Second,
		WriteTimeout:      70 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

// serve runs the server on its main address, and on any more listeners with what each serves, until
// ctx ends or one of them fails.
func serve(ctx context.Context, httpServer *http.Server, cfg config.ServerConfig, more ...listening) error {
	servers := []*http.Server{httpServer}
	errCh := make(chan error, 1+len(more))
	go func() {
		slog.Info("context-drop server listening", "addr", cfg.Addr, "storage", cfg.Storage, "base_url", cfg.BaseURL)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
			return
		}
		errCh <- nil
	}()
	for _, l := range more {
		srv := &http.Server{Handler: l.h, ReadHeaderTimeout: httpServer.ReadHeaderTimeout, ReadTimeout: httpServer.ReadTimeout,
			WriteTimeout: httpServer.WriteTimeout, IdleTimeout: httpServer.IdleTimeout}
		servers = append(servers, srv)
		go func() {
			slog.Info("context-drop server listening", "on", l.what, "addr", l.ln.Addr().String())
			if err := srv.Serve(l.ln); err != nil && err != http.ErrServerClosed {
				errCh <- fmt.Errorf("%s: %w", l.what, err)
				return
			}
			errCh <- nil
		}()
	}

	var err error
	select {
	case err = <-errCh:
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, srv := range servers {
		if serr := srv.Shutdown(shutdownCtx); err == nil {
			err = serr
		}
	}
	return err
}

func newStore(ctx context.Context, cfg config.ServerConfig) (storage.Store, error) {
	switch cfg.Storage {
	case "", "local":
		return storage.NewLocal(cfg.DataDir), nil
	case "gcs":
		return storage.NewGCS(ctx, cfg.GCSBucket, cfg.GCSPrefix)
	default:
		return nil, fmt.Errorf("unknown CONTEXT_DROP_STORAGE %q", cfg.Storage)
	}
}

// startCleanup deletes expired drops. Local storage is swept hourly; on GCS the
// bucket's lifecycle rule deletes objects, so the server only checks one exists.
func startCleanup(ctx context.Context, store storage.Store, cfg config.ServerConfig) {
	switch s := store.(type) {
	case *storage.LocalStore:
		go func() {
			sweep := func() {
				if n, err := s.DeleteExpired(ctx, time.Now()); err != nil {
					slog.Warn("delete expired drops", "err", err)
				} else if n > 0 {
					slog.Info("deleted expired drops", "count", n)
				}
			}
			sweep()
			t := time.NewTicker(time.Hour)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					sweep()
				}
			}
		}()
	case *storage.GCSStore:
		go func() {
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			ok, err := s.HasDeleteLifecycle(ctx, cfg.MaxTTL)
			switch {
			case err != nil:
				slog.Warn("could not read the bucket lifecycle; make sure a delete rule removes expired drops", "bucket", cfg.GCSBucket, "err", err)
			case !ok:
				slog.Warn("bucket has no lifecycle rule deleting objects after the max TTL; expired drops will never be deleted. See https://docs.cdrop.dev/server", "bucket", cfg.GCSBucket, "max_ttl", cfg.MaxTTL)
			}
		}()
	}
}

// importState copies an older server's JSON state, and optionally its mods directory, into the database
// CONTEXT_DROP_DATABASE_URL names.
func importState(args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return fmt.Errorf("usage: context-drop-server import ORGS_JSON [MODS_DIR]")
	}
	cfg, err := config.LoadServerConfig()
	if err != nil {
		return err
	}
	if cfg.Database == "" {
		return fmt.Errorf("set CONTEXT_DROP_DATABASE_URL to the database to import into")
	}
	st, err := orgserver.OpenStore(cfg.Database)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.ImportJSON(args[0]); err != nil {
		return err
	}
	fmt.Printf("imported %d orgs from %s\n", len(st.Orgs()), args[0])
	if len(args) == 2 {
		ms, err := modsserver.OpenStore(st.DB())
		if err != nil {
			return err
		}
		n, err := ms.ImportDir(args[1])
		if err != nil {
			return err
		}
		fmt.Printf("imported %d mods from %s\n", n, args[1])
	}
	return nil
}
