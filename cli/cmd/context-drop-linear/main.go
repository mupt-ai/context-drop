package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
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

	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/extensions/linear"
)

var exit = os.Exit

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "--help" || os.Args[1] == "-h" || os.Args[1] == "help") {
		fmt.Fprint(os.Stdout, helpText)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "handover" {
		if err := runHandover(os.Args[2:]); err != nil {
			slog.Error("linear handover failed", "err", err)
			exit(1)
		}
		return
	}
	if err := run(); err != nil {
		slog.Error("linear extension service failed", "err", err)
		exit(1)
	}
}

const helpText = `Run the Context Drop Linear extension HTTP service.

Usage:
  context-drop-linear
  context-drop-linear handover [--org ORG] [--purge]

Configuration is provided with environment variables:
  PORT                                listen port (default 8082)
  CONTEXT_DROP_LINEAR_ADDR            listen address (overrides PORT, default :$PORT)
  CONTEXT_DROP_LINEAR_SECRET          shared HMAC secret for core -> extension auth (required for remote mode)
  CONTEXT_DROP_LINEAR_DB              Postgres URL/DSN or SQLite file path (default <data dir>/linear.db)
  CONTEXT_DROP_DATA_DIR               default data directory for SQLite storage (default .data)
  CONTEXT_DROP_LINEAR_TOKEN_KEY       seals stored Linear tokens and webhook secrets (default: linear-token.key beside SQLite DB)
  CONTEXT_DROP_LINEAR_PUBLIC_URL      public base URL for Linear OAuth callback and webhooks (e.g. https://contextdrop.dev)
  CONTEXT_DROP_CONSOLE_URL            optional console origin for OAuth browser handoff
  CONTEXT_DROP_LINEAR_CLIENT_ID       Linear OAuth application client ID
  CONTEXT_DROP_LINEAR_CLIENT_SECRET   Linear OAuth application client secret
  CONTEXT_DROP_LINEAR_WEBHOOK_SECRET  Linear OAuth application webhook signing secret
  CONTEXT_DROP_HOST_URL               default core org server URL for Host API callbacks (deliver, approvals)
  CONTEXT_DROP_HOST_SECRET            optional core signing secret for minting cde_ Host API tokens on async webhooks
  CONTEXT_DROP_HOST_TOKEN             optional static cdet_ Host API token
  CONTEXT_DROP_LINEAR_MIGRATE_FROM    optional core DB (Postgres URL/DSN or SQLite path) to hand over existing Linear orgs from
  CONTEXT_DROP_LINEAR_LEGACY_TOKEN_KEY old core CONTEXT_DROP_TOKEN_KEY used to unseal legacy Linear tokens during handover
  CONTEXT_DROP_LINEAR_MIGRATE_PURGE   true removes migrated Linear rows from the core DB after verified import
`

func run() error {
	addr := strings.TrimSpace(os.Getenv("CONTEXT_DROP_LINEAR_ADDR"))
	if addr == "" {
		port := strings.TrimSpace(os.Getenv("PORT"))
		if port == "" {
			port = "8082"
		}
		addr = ":" + port
	}
	secret := strings.TrimSpace(os.Getenv("CONTEXT_DROP_LINEAR_SECRET"))
	if secret == "" {
		return errors.New("CONTEXT_DROP_LINEAR_SECRET is required")
	}

	clientID := strings.TrimSpace(os.Getenv("CONTEXT_DROP_LINEAR_CLIENT_ID"))
	clientSecret := strings.TrimSpace(os.Getenv("CONTEXT_DROP_LINEAR_CLIENT_SECRET"))
	webhookSecret := strings.TrimSpace(os.Getenv("CONTEXT_DROP_LINEAR_WEBHOOK_SECRET"))
	if clientID != "" && (clientSecret == "" || webhookSecret == "") {
		return errors.New("CONTEXT_DROP_LINEAR_CLIENT_ID requires CONTEXT_DROP_LINEAR_CLIENT_SECRET and CONTEXT_DROP_LINEAR_WEBHOOK_SECRET")
	}

	store, dbAddr, err := openLinearStore()
	if err != nil {
		return err
	}
	defer store.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if migrateFrom := strings.TrimSpace(os.Getenv("CONTEXT_DROP_LINEAR_MIGRATE_FROM")); migrateFrom != "" && migrateFrom != dbAddr {
		legacyKey := firstEnv("CONTEXT_DROP_LINEAR_LEGACY_TOKEN_KEY", "CONTEXT_DROP_TOKEN_KEY")
		if legacyKey == "" {
			return errors.New("CONTEXT_DROP_LINEAR_MIGRATE_FROM requires CONTEXT_DROP_LINEAR_LEGACY_TOKEN_KEY (or CONTEXT_DROP_TOKEN_KEY)")
		}
		purge := strings.EqualFold(strings.TrimSpace(os.Getenv("CONTEXT_DROP_LINEAR_MIGRATE_PURGE")), "true") ||
			strings.TrimSpace(os.Getenv("CONTEXT_DROP_LINEAR_MIGRATE_PURGE")) == "1"
		coreDB, err := db.Open(migrateFrom)
		if err != nil {
			return fmt.Errorf("open core database for handover: %w", err)
		}
		res, err := store.TakeOverAll(ctx, coreDB, legacyKey, purge)
		_ = coreDB.Close()
		if err != nil {
			return fmt.Errorf("hand over linear state from core database: %w", err)
		}
		if len(res.Imported) > 0 || len(res.Purged) > 0 {
			slog.Info("linear state handover complete", "imported", len(res.Imported), "skipped", len(res.Skipped), "purged", len(res.Purged))
		}
	}

	hostClient := &linear.HTTPHostClient{
		BaseURL:    strings.TrimRight(strings.TrimSpace(os.Getenv("CONTEXT_DROP_HOST_URL")), "/"),
		HostSecret: strings.TrimSpace(os.Getenv("CONTEXT_DROP_HOST_SECRET")),
		Token:      strings.TrimSpace(os.Getenv("CONTEXT_DROP_HOST_TOKEN")),
	}
	ext := &linear.Ext{
		ClientID:      clientID,
		ClientSecret:  clientSecret,
		WebhookSecret: webhookSecret,
		API:           strings.TrimRight(strings.TrimSpace(os.Getenv("CONTEXT_DROP_LINEAR_API_URL")), "/"),
		TokenURL:      strings.TrimRight(strings.TrimSpace(os.Getenv("CONTEXT_DROP_LINEAR_TOKEN_URL")), "/"),
		PublicURL:     firstEnv("CONTEXT_DROP_LINEAR_PUBLIC_URL", "CONTEXT_DROP_BASE_URL"),
		ConsoleURL:    strings.TrimSpace(os.Getenv("CONTEXT_DROP_CONSOLE_URL")),
		Store:         store,
		HostAPI:       hostClient,
		Logger:        slog.Default(),
	}

	// Run background OAuth token refresh and route/dedupe pruning.
	go ext.Run(ctx)

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           ext.NewHTTPHandler(linear.HTTPConfig{Secret: secret}),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		slog.Info("context-drop-linear listening", "addr", ln.Addr().String())
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	var serveErr error
	select {
	case serveErr = <-errCh:
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); serveErr == nil {
		serveErr = err
	}
	return serveErr
}

func runHandover(args []string) error {
	var org string
	var purge bool
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--org":
			if i+1 >= len(args) {
				return errors.New("--org requires a value")
			}
			i++
			org = strings.TrimSpace(args[i])
		case "--purge":
			purge = true
		default:
			return fmt.Errorf("unknown handover flag %q", args[i])
		}
	}
	migrateFrom := strings.TrimSpace(os.Getenv("CONTEXT_DROP_LINEAR_MIGRATE_FROM"))
	if migrateFrom == "" {
		return errors.New("CONTEXT_DROP_LINEAR_MIGRATE_FROM is required for handover")
	}
	legacyKey := firstEnv("CONTEXT_DROP_LINEAR_LEGACY_TOKEN_KEY", "CONTEXT_DROP_TOKEN_KEY")
	if legacyKey == "" {
		return errors.New("CONTEXT_DROP_LINEAR_LEGACY_TOKEN_KEY (or CONTEXT_DROP_TOKEN_KEY) is required for handover")
	}
	store, _, err := openLinearStore()
	if err != nil {
		return err
	}
	defer store.Close()

	coreDB, err := db.Open(migrateFrom)
	if err != nil {
		return fmt.Errorf("open core database: %w", err)
	}
	defer coreDB.Close()

	ctx := context.Background()
	if org != "" {
		imported, err := store.TakeOverOrg(ctx, coreDB, legacyKey, org, purge)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stdout, "org=%s imported=%v purged=%v\n", org, imported, purge && imported)
		return nil
	}
	res, err := store.TakeOverAll(ctx, coreDB, legacyKey, purge)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stdout, "imported=%d skipped=%d purged=%d\n", len(res.Imported), len(res.Skipped), len(res.Purged))
	return nil
}

func openLinearStore() (*linear.Store, string, error) {
	dataDir := strings.TrimSpace(os.Getenv("CONTEXT_DROP_DATA_DIR"))
	if dataDir == "" {
		dataDir = ".data"
	}
	dbAddr := strings.TrimSpace(os.Getenv("CONTEXT_DROP_LINEAR_DB"))
	if dbAddr == "" {
		dbAddr = filepath.Join(dataDir, "linear.db")
	}
	tokenKey := strings.TrimSpace(os.Getenv("CONTEXT_DROP_LINEAR_TOKEN_KEY"))
	if tokenKey == "" {
		if db.IsPostgres(dbAddr) {
			return nil, "", errors.New("CONTEXT_DROP_LINEAR_TOKEN_KEY is required when using Postgres")
		}
		var err error
		tokenKey, err = loadOrCreateKey(filepath.Join(filepath.Dir(dbAddr), "linear-token.key"))
		if err != nil {
			return nil, "", err
		}
	}
	d, err := db.Open(dbAddr)
	if err != nil {
		return nil, "", fmt.Errorf("open linear database: %w", err)
	}
	store, err := linear.OpenStore(d, tokenKey)
	if err != nil {
		_ = d.Close()
		return nil, "", err
	}
	return store, dbAddr, nil
}

func loadOrCreateKey(path string) (string, error) {
	if b, err := os.ReadFile(path); err == nil {
		if key := strings.TrimSpace(string(b)); key != "" {
			return key, nil
		}
		return "", fmt.Errorf("token key file %s is empty", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read token key: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	key := hex.EncodeToString(buf)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("save token key: %w", err)
	}
	if _, err := f.WriteString(key + "\n"); err != nil {
		_ = f.Close()
		return "", fmt.Errorf("save token key: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("save token key: %w", err)
	}
	slog.Info("created Linear extension token key; back it up with the Linear database", "path", path)
	return key, nil
}

func firstEnv(names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(os.Getenv(n)); v != "" {
			return v
		}
	}
	return ""
}
