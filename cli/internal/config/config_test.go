package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func useTempConfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("CONTEXT_DROP_CONFIG", path)
	return path
}

func TestCLIConfigPathDefault(t *testing.T) {
	t.Setenv("CONTEXT_DROP_CONFIG", "")
	path, err := CLIConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(path, filepath.Join(AppName, "config.toml")) {
		t.Fatalf("CLIConfigPath() = %q", path)
	}
}

func TestLoadCLIConfigIgnoresRemovedKeys(t *testing.T) {
	path := useTempConfig(t)
	if err := os.WriteFile(path, []byte("chain_id = \"old\"\nendpoint = \"https://old.example\"\nupload_token = \"old\"\ndefault_ttl = \"bad\"\nclipboard = \"maybe\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCLIConfig(); err != nil {
		t.Fatalf("old keys should be harmless during migration: %v", err)
	}
}

func TestLoadCLIConfigValidationErrors(t *testing.T) {
	path := useTempConfig(t)
	for content, want := range map[string]string{
		"not a config line\n": "invalid config line",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadCLIConfig(); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("content %q error = %v", content, err)
		}
	}
}

func TestSaveCLIConfigErrors(t *testing.T) {
	parentFile := filepath.Join(t.TempDir(), "parent")
	if err := os.WriteFile(parentFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONTEXT_DROP_CONFIG", filepath.Join(parentFile, "config.toml"))
	if err := SaveCLIConfig(DefaultCLIConfig()); err == nil {
		t.Fatal("expected parent error")
	}
}

func TestLoadServerConfig(t *testing.T) {
	t.Setenv("CONTEXT_DROP_ADDR", ":9999")
	t.Setenv("CONTEXT_DROP_BASE_URL", "https://drop.example.com/")
	t.Setenv("CONTEXT_DROP_STORAGE", "gcs")
	t.Setenv("CONTEXT_DROP_DATA_DIR", ".data-test")
	t.Setenv("CONTEXT_DROP_GCS_BUCKET", "bucket")
	t.Setenv("CONTEXT_DROP_GCS_PREFIX", "/prefix/")
	cfg, err := LoadServerConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Addr != ":9999" || cfg.BaseURL != "https://drop.example.com" || cfg.Storage != "gcs" || cfg.DataDir != ".data-test" || cfg.GCSBucket != "bucket" || cfg.GCSPrefix != "prefix" {
		t.Fatalf("server config = %+v", cfg)
	}
}

// A server inside a tailnet is reached there and nowhere else: unless its operator says otherwise, the
// plain listener is for the host alone, and the base URL is left for the tailnet to give. What would
// open another way in, or sign people in some other way, stops the server from starting.
func TestAServerInATailnetListensNowhereElseByDefault(t *testing.T) {
	for _, k := range []string{"CONTEXT_DROP_ADDR", "CONTEXT_DROP_BASE_URL", "CONTEXT_DROP_TAILSCALE_DIR", "CONTEXT_DROP_GOOGLE_CLIENT_ID",
		"CONTEXT_DROP_GITHUB_CLIENT_ID", "CONTEXT_DROP_CONSOLE_URL", "CONTEXT_DROP_OPEN_SIGNUP", "CONTEXT_DROP_TAILSCALE_FUNNEL", "CONTEXT_DROP_TAILSCALE_GRANTS_ONLY"} {
		t.Setenv(k, "")
	}
	t.Setenv("CONTEXT_DROP_DATA_DIR", "/var/lib/cd")
	t.Setenv("CONTEXT_DROP_TAILSCALE", "true")
	cfg, err := LoadServerConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Tailscale || cfg.Addr != "127.0.0.1:8080" || cfg.BaseURL != "" || cfg.TailscaleHostname != "context-drop" || cfg.TailscaleDir != filepath.Join("/var/lib/cd", "tailscale") {
		t.Fatalf("a tailnet server's defaults = %+v", cfg)
	}
	// The operator can still open the plain listener, say to a load balancer's health check.
	t.Setenv("CONTEXT_DROP_ADDR", ":9090")
	if cfg, err = LoadServerConfig(); err != nil || cfg.Addr != ":9090" {
		t.Fatalf("an address the operator set: %q %v", cfg.Addr, err)
	}
	for k, v := range map[string]string{
		"CONTEXT_DROP_GOOGLE_CLIENT_ID": "id", "CONTEXT_DROP_GITHUB_CLIENT_ID": "id",
		"CONTEXT_DROP_CONSOLE_URL": "https://console.example.com", "CONTEXT_DROP_OPEN_SIGNUP": "true",
	} {
		t.Setenv(k, v)
		if _, err := LoadServerConfig(); err == nil || !strings.Contains(err.Error(), "CONTEXT_DROP_TAILSCALE") {
			t.Errorf("a tailnet server with %s set: %v", k, err)
		}
		t.Setenv(k, "")
	}
	// The switches that only mean something in a tailnet are refused outside one, not ignored.
	t.Setenv("CONTEXT_DROP_TAILSCALE", "")
	t.Setenv("CONTEXT_DROP_TAILSCALE_GRANTS_ONLY", "true")
	if _, err := LoadServerConfig(); err == nil {
		t.Error("CONTEXT_DROP_TAILSCALE_GRANTS_ONLY without CONTEXT_DROP_TAILSCALE started the server")
	}
}
