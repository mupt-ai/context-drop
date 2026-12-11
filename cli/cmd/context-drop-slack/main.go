package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/extensions/slack"
	"contextdrop.dev/context-drop/internal/llm"
)

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "-h" || os.Args[1] == "--help" || os.Args[1] == "help") {
		fmt.Print(helpText)
		return
	}
	if err := run(); err != nil {
		slog.Error("context-drop-slack failed", "err", err)
		os.Exit(1)
	}
}

const helpText = `Run the standalone Context Drop Slack extension service.

Configuration via environment variables:
  CONTEXT_DROP_SLACK_ADDR             listen address (default :8082)
  CONTEXT_DROP_SLACK_DATABASE_URL     Postgres URL/DSN or SQLite file path (default .data/slack.db)
  CONTEXT_DROP_SLACK_TOKEN_KEY        primary key sealing Slack tokens (auto-created beside SQLite DB if unset)
  CONTEXT_DROP_LEGACY_TOKEN_KEY       optional old CONTEXT_DROP_TOKEN_KEY during zero-interruption cutover
  CONTEXT_DROP_SLACK_SECRET           HMAC signing secret shared with Context Drop core (required)
  CONTEXT_DROP_BASE_URL               public HTTPS origin Slack reaches for webhooks, OAuth, and icons
  CONTEXT_DROP_HOST_URL               default Context Drop core Host API URL (optional; requests also carry it)
  CONTEXT_DROP_HOST_SECRET            optional core signing secret for minting cde_ Host API tokens on bot webhooks
  CONTEXT_DROP_SLACK_API_URL          optional Slack Web API base URL override (default https://slack.com/api)
  CONTEXT_DROP_SLACK_MANAGED_INSTALL  set to 1 to attempt Slack partner apps.managedInstall for bots
  OPENAI_API_KEY                      enables auto-mode question classification and channel overhearing
  CONTEXT_DROP_LLM_MODEL              model override for classification/relevance
`

func run() error {
	addr := envOr("CONTEXT_DROP_SLACK_ADDR", ":8082")
	dbAddr := envOr("CONTEXT_DROP_SLACK_DATABASE_URL", filepath.Join(".data", "slack.db"))
	primaryKey := strings.TrimSpace(os.Getenv("CONTEXT_DROP_SLACK_TOKEN_KEY"))
	legacyKey := strings.TrimSpace(os.Getenv("CONTEXT_DROP_LEGACY_TOKEN_KEY"))
	secret := strings.TrimSpace(os.Getenv("CONTEXT_DROP_SLACK_SECRET"))
	if secret == "" {
		return fmt.Errorf("CONTEXT_DROP_SLACK_SECRET is required")
	}
	publicURL := strings.TrimRight(strings.TrimSpace(os.Getenv("CONTEXT_DROP_BASE_URL")), "/")
	hostURL := strings.TrimRight(strings.TrimSpace(os.Getenv("CONTEXT_DROP_HOST_URL")), "/")
	hostSecret := strings.TrimSpace(os.Getenv("CONTEXT_DROP_HOST_SECRET"))
	slackAPIURL := strings.TrimRight(strings.TrimSpace(os.Getenv("CONTEXT_DROP_SLACK_API_URL")), "/")

	if primaryKey == "" {
		if db.IsPostgres(dbAddr) {
			return fmt.Errorf("CONTEXT_DROP_SLACK_TOKEN_KEY is required when using Postgres")
		}
		var err error
		if primaryKey, err = loadOrCreateKey(filepath.Join(filepath.Dir(dbAddr), "slack-token.key")); err != nil {
			return err
		}
	}

	kr, err := slack.NewKeyRing(primaryKey, legacyKey)
	if err != nil {
		return err
	}
	st, err := slack.OpenDBStore(dbAddr)
	if err != nil {
		return fmt.Errorf("open slack store: %w", err)
	}
	defer st.Close()

	model := llm.New(strings.TrimSpace(os.Getenv("OPENAI_API_KEY")), strings.TrimSpace(os.Getenv("CONTEXT_DROP_LLM_MODEL")))
	ext := &slack.Ext{
		API:            slackAPIURL,
		Store:          st,
		Sealer:         kr,
		PublicURL:      publicURL,
		UseV2State:     true,
		Classify:       slack.NewClassifier(model),
		Relevant:       slack.NewRelevance(model),
		ManagedInstall: os.Getenv("CONTEXT_DROP_SLACK_MANAGED_INSTALL") == "1",
		Logger:         slog.Default(),
	}
	httpHost := &slack.HTTPHost{
		DefaultHostURL: hostURL,
		PublicBaseURL:  publicURL,
		Logger:         slog.Default(),
	}
	if hostSecret != "" {
		needs := slack.ExtensionManifest().Needs
		httpHost.TokenForOrg = func(_ context.Context, org string) (string, error) {
			return extensions.SignHostGrant(hostSecret, extensions.HostGrant{
				Org:       org,
				Extension: slack.Name,
				Needs:     needs,
				Exp:       time.Now().Add(15 * time.Minute).Unix(),
			})
		}
	}
	if err := ext.Init(httpHost); err != nil {
		return fmt.Errorf("init slack extension: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Periodically prune old event deduplication IDs (older than 2 hours).
	go func() {
		t := time.NewTicker(30 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				_ = st.PruneOnce(time.Now().Add(-2 * time.Hour).UnixMilli())
			}
		}
	}()

	srv := &http.Server{
		Addr:              addr,
		Handler:           ext.ServiceHandler(slack.ServiceConfig{Secret: secret}),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       70 * time.Second,
		WriteTimeout:      70 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		slog.Info("context-drop-slack listening", "addr", addr, "public_url", publicURL, "legacy_key", legacyKey != "")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func loadOrCreateKey(path string) (string, error) {
	if b, err := os.ReadFile(path); err == nil {
		if k := strings.TrimSpace(string(b)); k != "" {
			return k, nil
		}
		return "", fmt.Errorf("token key file %s is empty", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read token key: %w", err)
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	key := hex.EncodeToString(buf)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	// Never write over a key that is there: it seals the tokens the database holds.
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
	slog.Info("created Slack extension token key; back it up with the Slack database", "path", path)
	return key, nil
}
