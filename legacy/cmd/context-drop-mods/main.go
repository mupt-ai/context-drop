package main

import (
	"cmp"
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

	"contextdrop.dev/context-drop/legacy/mods"
	modsserver "contextdrop.dev/context-drop/legacy/modsserver"
	"contextdrop.dev/context-drop/legacy/services/server/db"
)

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "--help" || os.Args[1] == "-h" || os.Args[1] == "help") {
		fmt.Fprint(os.Stdout, helpText)
		return
	}
	if err := run(); err != nil {
		slog.Error("mods service failed", "err", err)
		os.Exit(1)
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
  CONTEXT_DROP_MODS_API_BASE     optional pinned org-server callback URL (default: per-call api_base from org server)
  CONTEXT_DROP_MODS_TIMEOUT      per-call execution timeout (default 15m)
  CONTEXT_DROP_MODS_HEARTBEAT    how often to heartbeat to the org server during calls (default 10s)
  CONTEXT_DROP_DATABASE_CONNS    max open Postgres connections (default 8)
`

func run() error {
	addr := env("CONTEXT_DROP_MODS_ADDR", ":"+env("PORT", "8081"))
	secret := env("CONTEXT_DROP_MODS_SECRET", "")
	if secret == "" {
		return fmt.Errorf("CONTEXT_DROP_MODS_SECRET is required")
	}
	dbAddr := env("CONTEXT_DROP_MODS_DB", filepath.Join(env("CONTEXT_DROP_DATA_DIR", ".data"), "mods.db"))
	apiBase := strings.TrimRight(env("CONTEXT_DROP_MODS_API_BASE", ""), "/")
	timeout, err := durationEnv("CONTEXT_DROP_MODS_TIMEOUT", mods.DefaultTimeout)
	if err != nil {
		return err
	}
	heartbeat, err := durationEnv("CONTEXT_DROP_MODS_HEARTBEAT", modsserver.DefaultHeartbeatEvery)
	if err != nil {
		return err
	}

	rt, err := modsserver.NewRuntime(env("CONTEXT_DROP_DENO", ""))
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

// env is what an environment variable holds, trimmed, or def when it is unset.
func env(name, def string) string {
	return cmp.Or(strings.TrimSpace(os.Getenv(name)), def)
}

// durationEnv is the positive duration an environment variable holds, or def when it is unset.
func durationEnv(name string, def time.Duration) (time.Duration, error) {
	raw := env(name, "")
	if raw == "" {
		return def, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration, got %q", name, raw)
	}
	return d, nil
}

func loopback(addr string) string {
	_, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		port = "8081"
	}
	return "http://127.0.0.1:" + port
}
