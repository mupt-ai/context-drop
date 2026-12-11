package modsserver

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"time"

	"contextdrop.dev/context-drop/internal/mods"
)

// StartLoopback starts the mods HTTP service on an ephemeral loopback port (127.0.0.1:0) and
// returns a standard mods.HTTPClient pointing at it, so single-binary self-host uses the exact
// same HTTP code path as a remote mods service deployment.
func StartLoopback(store *Store, rt *Runtime, apiBase, secret string, timeout time.Duration, log *slog.Logger) (*mods.HTTPClient, func(context.Context) error, error) {
	if log == nil {
		log = slog.Default()
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	baseURL := "http://" + ln.Addr().String()
	svc := NewService(store, rt, "", baseURL, secret, log)
	if timeout > 0 {
		svc.Timeout = timeout
	}
	srv := &http.Server{
		Handler:           NewHandler(svc, log),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Warn("in-process mods server stopped", "err", err)
		}
	}()
	stop := func(ctx context.Context) error {
		svc.Shutdown(ctx)
		err := srv.Shutdown(ctx)
		_ = rt.Close()
		return err
	}
	client := &mods.HTTPClient{
		BaseURL: baseURL,
		Secret:  secret,
		APIBase: apiBase,
		Timeout: svc.CallTimeout(),
	}
	return client, stop, nil
}
