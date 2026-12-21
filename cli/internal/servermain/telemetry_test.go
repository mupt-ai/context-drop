package servermain

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/config"
	"contextdrop.dev/context-drop/internal/telemetry/telemetrytest"
)

// The environment turns telemetry on: unset, the server makes no client and logs as it always has;
// with a Sentry DSN, an error anything in the server logs reaches Sentry.
func TestTheEnvironmentTurnsTelemetryOn(t *testing.T) {
	t.Setenv("CONTEXT_DROP_DATA_DIR", t.TempDir())
	before := slog.Default()
	t.Cleanup(func() { slog.SetDefault(before) })

	cfg, err := config.LoadServerConfig()
	if err != nil {
		t.Fatal(err)
	}
	if tel, err := newTelemetry(cfg); tel != nil || err != nil || slog.Default() != before {
		t.Fatalf("telemetry with nothing set: %v, %v", tel, err)
	}

	col := telemetrytest.New(t)
	t.Setenv("CONTEXT_DROP_SENTRY_DSN", col.SentryDSN)
	t.Setenv("CONTEXT_DROP_SENTRY_ENVIRONMENT", "staging")
	t.Setenv("K_REVISION", "context-drop-00007")
	if cfg, err = config.LoadServerConfig(); err != nil {
		t.Fatal(err)
	}
	tel, err := newTelemetry(cfg)
	if err != nil || tel == nil || !tel.Errors() || tel.Analytics() {
		t.Fatalf("telemetry with a DSN: %v, %v", tel, err)
	}
	slog.Error("relay failed", "org", "northwind", "err", errors.New("northwind is gone"))
	tel.Close(context.Background())
	errs, _ := col.Errors()
	if len(errs) != 1 || errs[0]["environment"] != "staging" || errs[0]["release"] != "context-drop-00007" || strings.Contains(col.Raw(), "northwind") {
		t.Fatalf("Sentry got %v", errs)
	}

	t.Setenv("CONTEXT_DROP_SENTRY_DSN", "not a dsn")
	if cfg, err = config.LoadServerConfig(); err != nil {
		t.Fatal(err)
	}
	if _, err := newTelemetry(cfg); err == nil || !strings.Contains(err.Error(), "CONTEXT_DROP_SENTRY_DSN") {
		t.Fatalf("a bad DSN: %v", err)
	}
}

func TestSignupAlertsProductionOnly(t *testing.T) {
	t.Setenv("K_SERVICE", "context-drop")
	prod := config.ServerConfig{BaseURL: "https://contextdrop.dev", ConsoleURL: "https://console.contextdrop.dev"}
	if !productionConsole(prod) {
		t.Fatal("production console not recognized")
	}
	prod.BaseURL = "https://cdrop.dev"
	prod.ConsoleURL = "https://console.cdrop.dev"
	if !productionConsole(prod) {
		t.Fatal("new production origins not recognized")
	}
	for _, change := range []func(*config.ServerConfig){
		func(c *config.ServerConfig) { c.BaseURL = "https://example.org" },
		func(c *config.ServerConfig) { c.ConsoleURL = "https://console.example.org" },
		func(c *config.ServerConfig) { c.PostHogHost = "https://custom.example.org" },
		func(c *config.ServerConfig) { c.SentryEnvironment = "staging" },
	} {
		cfg := prod
		change(&cfg)
		if productionConsole(cfg) {
			t.Fatal("not production")
		}
	}
	t.Setenv("K_SERVICE", "")
	if productionConsole(prod) {
		t.Fatal("local server treated as production")
	}
	t.Log("Production defaults recognized; local and custom deployments excluded")
}
