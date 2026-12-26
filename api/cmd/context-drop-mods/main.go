package main

import (
	"context"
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
	"contextdrop.dev/context-drop/internal/mods"
	"contextdrop.dev/context-drop/internal/modsserver"
)

var exit = os.Exit

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "--help" || os.Args[1] == "-h" || os.Args[1] == "help") {
		fmt.Fprint(os.Stdout, helpText)
		return
	}
	if err := run(); err != nil {
		slog.Error("mods service failed", "err", err)
		exit(1)
	}
}

const helpText = `Run the Context Drop mods HTTP service.

Usage:
  context-drop-mods

Configuration is provided with environment variables:
  PORT                           listen port (default 8081)
  CONTEXT_DROP_MODS_ADDR         listen address (overrides PORT, default :$PORT)
  CONTEXT_DROP_MODS_SECRET       shared secret for org-server auth and cdx_ token HMAC signing (required)
  CONTEXT_DROP_MODS_DB           Postgres URL/DSN or SQLite file path (default <data dir>/mods.db)
  CONTEXT_DROP_DATA_DIR          default data directory for SQLite storage (default .data)
  CONTEXT_DROP_DENO              Deno executable for running mods (default: deno on PATH)
  CONTEXT_DROP_MODS_MIGRATE_FROM optional Postgres URL/DSN or SQLite path to copy legacy mod tables from once
  CONTEXT_DROP_MODS_DIR          optional legacy on-disk mods directory to import once
  CONTEXT_DROP_MODS_API_BASE     optional pinned org-server callback URL (default: per-call api_base from org server)
  CONTEXT_DROP_MODS_TIMEOUT      per-call execution timeout (default 15m)
  CONTEXT_DROP_DATABASE_CONNS    max open Postgres connections (default 8)
`

func run() error {
	addr := strings.TrimSpace(os.Getenv("CONTEXT_DROP_MODS_ADDR"))
	if addr == "" {
		port := strings.TrimSpace(os.Getenv("PORT"))
		if port == "" {
			port = "8081"
		}
		addr = ":" + port
	}
	secret := strings.TrimSpace(os.Getenv("CONTEXT_DROP_MODS_SECRET"))
	if secret == "" {
		return fmt.Errorf("CONTEXT_DROP_MODS_SECRET is required")
	}
	dataDir := strings.TrimSpace(os.Getenv("CONTEXT_DROP_DATA_DIR"))
	if dataDir == "" {
		dataDir = ".data"
	}
	dbAddr := strings.TrimSpace(os.Getenv("CONTEXT_DROP_MODS_DB"))
	if dbAddr == "" {
		dbAddr = filepath.Join(dataDir, "mods.db")
	}
	deno := strings.TrimSpace(os.Getenv("CONTEXT_DROP_DENO"))
	apiBase := strings.TrimRight(strings.TrimSpace(os.Getenv("CONTEXT_DROP_MODS_API_BASE")), "/")
	migrateFrom := strings.TrimSpace(os.Getenv("CONTEXT_DROP_MODS_MIGRATE_FROM"))
	modsDir := strings.TrimSpace(os.Getenv("CONTEXT_DROP_MODS_DIR"))

	timeout := mods.DefaultTimeout
	if raw := strings.TrimSpace(os.Getenv("CONTEXT_DROP_MODS_TIMEOUT")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return fmt.Errorf("CONTEXT_DROP_MODS_TIMEOUT must be a positive duration, got %q", raw)
		}
		timeout = d
	}
	heartbeat := modsserver.DefaultHeartbeatEvery
	if raw := strings.TrimSpace(os.Getenv("CONTEXT_DROP_MODS_HEARTBEAT")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return fmt.Errorf("CONTEXT_DROP_MODS_HEARTBEAT must be a positive duration, got %q", raw)
		}
		heartbeat = d
	}

	rt, err := modsserver.NewRuntime(deno)
	if err != nil {
		return err
	}
	defer rt.Close()

	d, err := db.Open(dbAddr)
	if err != nil {
		return fmt.Errorf("open mods database: %w", err)
	}
	defer d.Close()

	store, err := modsserver.OpenStore(d)
	if err != nil {
		return fmt.Errorf("migrate mods schema: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if migrateFrom != "" && migrateFrom != dbAddr {
		src, err := db.Open(migrateFrom)
		if err != nil {
			return fmt.Errorf("open migration source database: %w", err)
		}
		n, err := store.MigrateFrom(ctx, src)
		_ = src.Close()
		if err != nil {
			return fmt.Errorf("migrate legacy mod tables: %w", err)
		}
		if n > 0 {
			slog.Info("migrated legacy mod rows", "count", n)
		}
	}

	if modsDir != "" {
		if n, err := store.ImportDir(modsDir); err != nil {
			return fmt.Errorf("import mods from %s: %w", modsDir, err)
		} else if n > 0 {
			slog.Info("imported mods from disk", "count", n, "dir", modsDir)
		}
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	kvBase := loopback(ln.Addr().String())
	svc := modsserver.NewService(store, rt, apiBase, kvBase, secret, nil)
	svc.Timeout = timeout
	svc.HeartbeatEvery = heartbeat

	srv := &http.Server{
		Handler:           modsserver.NewHandler(svc, nil),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		slog.Info("context-drop-mods listening", "addr", ln.Addr().String())
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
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
	// Kill running Deno children and revoke their tokens on the org server before closing HTTP or exiting.
	svc.Shutdown(shutdownCtx)
	if err := srv.Shutdown(shutdownCtx); serveErr == nil {
		serveErr = err
	}
	return serveErr
}

func loopback(addr string) string {
	_, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		port = "8081"
	}
	return "http://127.0.0.1:" + port
}
