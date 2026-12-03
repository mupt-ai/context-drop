package main

import (
	"context"
	"contextdrop.dev/context-drop/internal/llm"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"contextdrop.dev/context-drop/internal/api"
	"contextdrop.dev/context-drop/internal/chief"
	"contextdrop.dev/context-drop/internal/config"
	"contextdrop.dev/context-drop/internal/extensions/linear"
	"contextdrop.dev/context-drop/internal/extensions/slack"
	"contextdrop.dev/context-drop/internal/mods"
	"contextdrop.dev/context-drop/internal/orgserver"
	"contextdrop.dev/context-drop/internal/sandbox"
	"contextdrop.dev/context-drop/internal/storage"
	"contextdrop.dev/context-drop/internal/tailnet/tsnode"
)

var exit = os.Exit

func main() {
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
	if len(os.Args) > 1 && os.Args[1] == "install-pi-durable" {
		if err := installPiDurable(os.Args[2:]); err != nil {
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
  CONTEXT_DROP_OPEN_SIGNUP           true lets anyone create an org with context-drop init (5 an hour per address)
  CONTEXT_DROP_DATABASE_URL          Postgres URL or DSN; servers sharing one database act as one (unset uses SQLite)
  CONTEXT_DROP_ORG_STATE             SQLite database of orgs, machines, and extensions (default <data dir>/orgs.db; a .json path is imported once). On GCS storage it is backed up to state/ in the bucket
  CONTEXT_DROP_DENO                  Deno executable for mods (default: deno on PATH; without it mods are off)
  CONTEXT_DROP_MODS_DIR              deployed mods, their data, and secrets (default <data dir>/mods)
  CONTEXT_DROP_TOKEN_KEY             seals stored Slack and Linear tokens (default: made once, in token.key beside the SQLite database)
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
  CONTEXT_DROP_TAILSCALE_FUNNEL      true also serves Slack's and Linear's webhooks, and nothing else, to
                                     the internet through Tailscale Funnel
  CONTEXT_DROP_PI_DURABLE            where pi-durable is installed, which chiefs of staff run on, in Deno
                                     (unset: chiefs of staff are off). Install it with
                                     context-drop-server install-pi-durable DIR
  CONTEXT_DROP_CHIEF_DIR             each chief of staff's storage (default <data dir>/chief)
  CONTEXT_DROP_CHIEF_KEY             a model API key for the chiefs of orgs that bring none (unset: every
                                     org brings its own), from Anthropic, OpenAI, Google, or OpenRouter
  CONTEXT_DROP_CHIEF_PROVIDER        whose key that is, when the key does not show it
  CONTEXT_DROP_CHIEF_MODEL           the model for it (default: the provider's usual one)
  CONTEXT_DROP_CHIEF_BASE_URL        an OpenAI-compatible endpoint the key is for, instead of a provider
  CONTEXT_DROP_CHIEF_MAX             chiefs the server runs at once, a process each (default 4)
  CONTEXT_DROP_E2B_KEY               an E2B API key for chiefs' computers, for orgs that bring none
                                     (unset: a chief has a computer only with its org's own key)
  CONTEXT_DROP_E2B_TEMPLATE          the E2B template their computers are made from (default base)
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
	store, err := newStore(ctx, cfg)
	if err != nil {
		return err
	}
	orgs, err := newOrgServer(ctx, cfg, store)
	if err != nil {
		return err
	}
	httpServer := newHTTPServer(cfg, store, orgs)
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
	// The org server puts away what it was in the middle of, such as a chief of staff's conversation,
	// before the process goes; a server told to stop is given seconds, so it is not waited on for long.
	stop()
	select {
	case <-ran:
	case <-time.After(8 * time.Second):
		slog.Warn("stopped before the org server had put everything away")
	}
	return err
}

// listening is a listener the server serves beside its main one, and what it serves there.
type listening struct {
	what string
	ln   net.Listener
	h    http.Handler
}

// listenOnTailnet opens the server's listeners in its tailnet. HTTPS there serves everything, to
// requests that each carry the device they came from. Port 80 only sends people on to HTTPS. With
// Funnel, the public internet reaches the webhooks Slack and Linear deliver, and nothing else.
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

func newOrgServer(ctx context.Context, cfg config.ServerConfig, drops storage.Store) (*orgserver.Server, error) {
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
			return nil, fmt.Errorf("restore the org database: %w", err)
		}
	}
	st, err := orgserver.OpenStore(path)
	if err != nil {
		return nil, err
	}
	if objects, ok := drops.(storage.Objects); ok {
		st.SetObjects(objects) // photos go where drops do: the bucket, or the data directory
	}
	if backup != nil {
		go backUpState(ctx, backup, st)
	}
	s := orgserver.New(st, cfg.AdminToken, nil)
	s.Model = llm.New(cfg.OpenAIAPIKey, cfg.LLMModel)
	s.OpenSignup = cfg.OpenSignup
	s.Tailnet, s.GrantsOnly = cfg.Tailscale, cfg.TailscaleGrantsOnly
	hops := cfg.ProxyHops
	s.ClientIP = func(r *http.Request) string { return api.ClientIP(r, hops) }
	if rt, err := mods.NewRuntime(cfg.Deno); err != nil {
		slog.Warn("mods are off", "err", err)
	} else {
		ms, err := mods.OpenStore(st.DB())
		if err != nil {
			return nil, err
		}
		dir := cfg.ModsDir
		if dir == "" {
			dir = filepath.Join(cfg.DataDir, "mods")
		}
		if n, err := ms.ImportDir(dir); err != nil {
			return nil, fmt.Errorf("import mods from %s: %w", dir, err)
		} else if n > 0 {
			slog.Info("imported mods from disk", "count", n, "dir", dir)
		}
		s.Mods = mods.NewService(ms, rt, loopback(cfg.Addr), nil)
	}
	s.PublicURL = cfg.BaseURL
	s.ConsoleURL = cfg.ConsoleURL
	s.ChatKept = time.Duration(cfg.MessageDays) * 24 * time.Hour
	if s.Logins, err = logins(cfg); err != nil {
		return nil, err
	}
	key := cfg.TokenKey
	if key == "" && cfg.Database == "" && backup == nil {
		// One server on its own disk: keep the key beside the database, so Slack and Linear work with no setup.
		if key, err = loadOrCreateKey(filepath.Join(filepath.Dir(path), "token.key")); err != nil {
			return nil, err
		}
	}
	if key == "" {
		if cfg.SlackClientID != "" || cfg.LinearClientID != "" {
			return nil, fmt.Errorf("the Slack and Linear apps need CONTEXT_DROP_TOKEN_KEY to store tokens")
		}
		slog.Info("slack and linear are off (set CONTEXT_DROP_TOKEN_KEY to turn them on)")
		return s, nil
	}
	st.SetSealKey(key)
	if cfg.LinearClientID != "" && (cfg.LinearClientSecret == "" || cfg.LinearWebhookSecret == "") {
		return nil, fmt.Errorf("a Linear app needs CONTEXT_DROP_LINEAR_CLIENT_SECRET and CONTEXT_DROP_LINEAR_WEBHOOK_SECRET with CONTEXT_DROP_LINEAR_CLIENT_ID")
	}
	s.Extensions = append(s.Extensions, &linear.Ext{ClientID: cfg.LinearClientID, ClientSecret: cfg.LinearClientSecret, WebhookSecret: cfg.LinearWebhookSecret})
	if cfg.SlackClientID != "" && (cfg.SlackClientSecret == "" || cfg.SlackSigningSecret == "") {
		return nil, fmt.Errorf("slack needs CONTEXT_DROP_SLACK_CLIENT_SECRET and CONTEXT_DROP_SLACK_SIGNING_SECRET with CONTEXT_DROP_SLACK_CLIENT_ID")
	}
	// Orgs make their own Slack apps with `slack setup`; the client ID, if set, is a shared app as well.
	s.Extensions = append(s.Extensions, &slack.Ext{ClientID: cfg.SlackClientID, ClientSecret: cfg.SlackClientSecret, SigningSecret: cfg.SlackSigningSecret, Classify: slack.NewClassifier(s.Model)})
	s.Loopback = loopback(cfg.Addr)
	s.Extensions = append(s.Extensions, newChief(cfg))
	return s, nil
}

// installPiDurable is `context-drop-server install-pi-durable DIR`: it puts pi-durable, which chiefs of
// staff run on, in DIR, for CONTEXT_DROP_PI_DURABLE to name.
func installPiDurable(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: context-drop-server install-pi-durable DIR")
	}
	deno := denoPath(os.Getenv("CONTEXT_DROP_DENO"))
	if deno == "" {
		return errors.New("deno is not installed; chiefs of staff run in it (set CONTEXT_DROP_DENO)")
	}
	dir, err := filepath.Abs(args[0])
	if err != nil {
		return err
	}
	if err := chief.Install(context.Background(), deno, dir, os.Stderr); err != nil {
		return err
	}
	fmt.Printf("pi-durable is in %s. Start the server with CONTEXT_DROP_PI_DURABLE=%s\n", dir, dir)
	return nil
}

// denoPath is the Deno executable: the one named, or the one on PATH, or none.
func denoPath(named string) string {
	if named = strings.TrimSpace(named); named != "" {
		return named
	}
	found, _ := exec.LookPath("deno")
	return found
}

// newChief is the extension that runs orgs' chiefs of staff, each on pi-durable. Without pi-durable it
// is there only to say so.
func newChief(cfg config.ServerConfig) *chief.Ext {
	deno, runtime := denoPath(cfg.Deno), cfg.PiDurable
	if runtime != "" {
		if abs, err := filepath.Abs(runtime); err == nil {
			runtime = abs
		}
		if !chief.Installed(runtime) {
			slog.Warn("chiefs of staff are off: CONTEXT_DROP_PI_DURABLE has no pi-durable in it; put it there with `context-drop-server install-pi-durable DIR`", "dir", runtime)
			runtime = ""
		}
	}
	switch {
	case runtime == "":
		slog.Info("chiefs of staff are off (set CONTEXT_DROP_PI_DURABLE to where pi-durable is installed to turn them on)")
	case deno == "":
		slog.Warn("chiefs of staff are off: they run in Deno (set CONTEXT_DROP_DENO)")
	}
	dir := cfg.ChiefDir
	if dir == "" {
		dir = filepath.Join(cfg.DataDir, "chief")
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	ext := &chief.Ext{Deno: deno, Runtime: runtime, Dir: dir, Max: cfg.ChiefMax, Key: cfg.ChiefKey,
		Default: chief.Model{Provider: cfg.ChiefProvider, Model: cfg.ChiefModel, BaseURL: cfg.ChiefBaseURL}}
	if cfg.E2BKey != "" {
		ext.Sandbox = &sandbox.E2B{Key: cfg.E2BKey, Template: cfg.E2BTemplate}
	}
	return ext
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
	slog.Info("made a token key for Slack and Linear tokens; back it up with the database", "path", path)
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

	return &http.Server{
		Addr:              cfg.Addr,
		Handler:           apiServer.Handler(),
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
				slog.Warn("bucket has no lifecycle rule deleting objects after the max TTL; expired drops will never be deleted. See https://docs.contextdrop.dev/server", "bucket", cfg.GCSBucket, "max_ttl", cfg.MaxTTL)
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
		ms, err := mods.OpenStore(st.DB())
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
