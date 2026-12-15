// Command billing-server is Context Drop's billing service: Stripe Checkout and the customer portal for
// orgs' owners, Stripe's webhook, and entitlement reads for Context Drop's own services. It runs apart
// from Context Drop, with its own database and secrets; nothing in Context Drop imports it.
//
// Context Drop's server is known by the secret the two share, and vouches with it for the owners its
// console sends here. Without it, every owner's request, entitlement read and usage report is refused.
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
                               billed by the second of sandbox time, in graduated steps, on the meter below.
                               plan=price_…+price_… also charges the second price, a flat monthly fee
  BILLING_STRIPE_METER_EVENT   the event name of the Stripe meter usage is sent to (sandbox_seconds)
Optional:
  BILLING_ADDR                 where to listen (default :8080)
  BILLING_CONTEXT_DROP_URL     Context Drop's server, which billing asks whether an org is still there, and
  BILLING_SERVICE_TOKEN          the secret it shares with billing (its CONTEXT_DROP_BILLING_TOKEN); with them,
                               Context Drop reads entitlements, sends usage, says when an org is deleted,
                               and vouches for the owners its console sends here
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
	prices, fees, err := billing.ParsePrices(env("BILLING_STRIPE_PRICES"))
	if err != nil {
		return fmt.Errorf("BILLING_STRIPE_PRICES: %w", err)
	}
	d, err := db.Open(env("BILLING_DATABASE_URL"))
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	defer d.Close()
	// Without Context Drop's server and the secret the two share, nobody is admitted.
	var who identity.Unwired
	var orgs identity.Orgs = who
	var callers identity.Callers = who
	var owners identity.Assertions = who
	if (env("BILLING_CONTEXT_DROP_URL") == "") != (env("BILLING_SERVICE_TOKEN") == "") {
		return errors.New("BILLING_CONTEXT_DROP_URL and BILLING_SERVICE_TOKEN go together")
	}
	if env("BILLING_CONTEXT_DROP_URL") != "" {
		cd := identity.ContextDrop{URL: env("BILLING_CONTEXT_DROP_URL"), Token: env("BILLING_SERVICE_TOKEN")}
		orgs, callers, owners = cd, cd, cd
	}
	b, err := billing.New(d, billing.Config{SecretKey: env("BILLING_STRIPE_SECRET_KEY"), WebhookSecret: env("BILLING_STRIPE_WEBHOOK_SECRET"),
		Prices: prices, Fees: fees, MeterEvent: env("BILLING_STRIPE_METER_EVENT"), AutomaticTax: env("BILLING_STRIPE_AUTOMATIC_TAX") == "true", Log: slog.Default(), OrgExists: server.OrgExists(orgs)})
	if err != nil {
		return err
	}
	var inference *billing.Inference
	if env("BILLING_INFERENCE_ENABLED") == "true" {
		if env("BILLING_PREPAID_COMPUTER_CENTS_PER_HOUR") != "20" {
			return errors.New("prepaid computer rate must match Team overage: 20 cents/hour")
		}
		if env("BILLING_SERVICE_TOKEN") == "" {
			return errors.New("inference needs Context Drop identity")
		}
		inference, err = billing.NewInference(context.Background(), d, orgs, env("BILLING_INFERENCE_STRIPE_ACCOUNT"), env("BILLING_INFERENCE_STRIPE_KEY"), env("BILLING_INFERENCE_WEBHOOK_SECRET"), env("BILLING_INFERENCE_GATEWAY_KEY"), env("BILLING_INFERENCE_SIGNING_KEY"))
		if err != nil {
			return fmt.Errorf("inference: %w", err)
		}
	}
	srv, err := server.New(server.Config{Inference: inference, Billing: b, DB: d, Owners: owners, Callers: callers, Console: env("BILLING_CONSOLE_URL"), Log: slog.Default()})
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
	if inference != nil {
		go inference.Run(ctx)
	}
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
