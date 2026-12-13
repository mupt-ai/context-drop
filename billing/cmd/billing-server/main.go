// Command billing-server is Context Drop's billing service: Stripe Checkout and the customer portal for
// orgs' owners, Stripe's webhook, and entitlement reads for Context Drop's own services. It runs apart
// from Context Drop, with its own database and secrets; nothing in Context Drop imports it.
//
// Until Context Drop can vouch for owners, orgs and services (see internal/identity), it refuses every
// owner's request and every entitlement read.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"contextdrop.dev/billing/internal/billing"
	"contextdrop.dev/billing/internal/db"
	"contextdrop.dev/billing/internal/identity"
	"contextdrop.dev/billing/internal/server"
)

const usage = `billing-server serves Context Drop's billing through Stripe.

Configuration is provided with environment variables, all required:
  BILLING_DATABASE_URL         Postgres URL or DSN for billing's own database (a path is a SQLite file, for tests)
  BILLING_CONSOLE_URL          origin of Context Drop's console, where owners come from and go back to
  BILLING_STRIPE_SECRET_KEY    a Stripe secret or restricted key
  BILLING_STRIPE_WEBHOOK_SECRET the signing secret of the webhook Stripe delivers to /v1/billing/stripe
  BILLING_STRIPE_PRICES        the prices orgs may buy, as plan=price_… pairs separated by commas; each is
                               billed by the second of sandbox time, in graduated steps, on the meter below
  BILLING_STRIPE_METER_EVENT   the event name of the Stripe meter usage is sent to (sandbox_seconds)
Optional:
  BILLING_ADDR                 where to listen (default :8080)
  BILLING_STRIPE_AUTOMATIC_TAX true to have Stripe Tax charge tax, which the Stripe account must have set up
`

func main() {
	if len(os.Args) > 1 {
		fmt.Print(usage)
		return
	}
	if err := run(); err != nil {
		slog.Error("billing-server", "err", err)
		os.Exit(1)
	}
}

func env(key string) string { return strings.TrimSpace(os.Getenv(key)) }

func run() error {
	for _, key := range []string{"BILLING_DATABASE_URL", "BILLING_CONSOLE_URL", "BILLING_STRIPE_SECRET_KEY", "BILLING_STRIPE_WEBHOOK_SECRET", "BILLING_STRIPE_PRICES", "BILLING_STRIPE_METER_EVENT"} {
		if env(key) == "" {
			return fmt.Errorf("%s is not set\n\n%s", key, usage)
		}
	}
	prices, err := billing.ParsePrices(env("BILLING_STRIPE_PRICES"))
	if err != nil {
		return fmt.Errorf("BILLING_STRIPE_PRICES: %w", err)
	}
	d, err := db.Open(env("BILLING_DATABASE_URL"))
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	defer d.Close()
	// Nothing vouches for Context Drop's people, orgs or services yet: refuse them all.
	var who identity.Unwired
	b, err := billing.New(d, billing.Config{SecretKey: env("BILLING_STRIPE_SECRET_KEY"), WebhookSecret: env("BILLING_STRIPE_WEBHOOK_SECRET"),
		Prices: prices, MeterEvent: env("BILLING_STRIPE_METER_EVENT"), AutomaticTax: env("BILLING_STRIPE_AUTOMATIC_TAX") == "true", Log: slog.Default(), OrgExists: server.OrgExists(who)})
	if err != nil {
		return err
	}
	srv, err := server.New(server.Config{Billing: b, DB: d, Owners: who, Callers: who, Console: env("BILLING_CONSOLE_URL"), Log: slog.Default()})
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	srv.Register(mux)
	addr := env("BILLING_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go b.Run(ctx)
	hs := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_ = hs.Shutdown(shutdown)
	}()
	slog.Info("billing-server listening", "addr", addr, "plans", b.Plans())
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
