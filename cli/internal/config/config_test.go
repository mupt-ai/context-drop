package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestLoadCLIConfigDefaults(t *testing.T) {
	useTempConfig(t)
	cfg, err := LoadCLIConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Endpoint != "" || cfg.DefaultTTL != 24*time.Hour || cfg.Clipboard {
		t.Fatalf("defaults = %+v", cfg)
	}
}

func TestLoadCLIConfigFileAndEnvOverrides(t *testing.T) {
	path := useTempConfig(t)
	content := "endpoint = \"https://file.example\"\nupload_token = \"upload-file\"\ndefault_ttl = \"1h\"\nclipboard = true\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONTEXT_DROP_ENDPOINT", "https://env.example")
	t.Setenv("CONTEXT_DROP_UPLOAD_TOKEN", "upload-env")
	t.Setenv("CONTEXT_DROP_TTL", "30m")
	cfg, err := LoadCLIConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Endpoint != "https://env.example" || cfg.UploadToken != "upload-env" || cfg.DefaultTTL != 30*time.Minute || !cfg.Clipboard {
		t.Fatalf("config = %+v", cfg)
	}
}

func TestLoadCLIConfigIgnoresRemovedKeys(t *testing.T) {
	path := useTempConfig(t)
	if err := os.WriteFile(path, []byte("chain_id = \"old\"\nmachine_id = \"old\"\nchain_session_token = \"old\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCLIConfig(); err != nil {
		t.Fatalf("old keys should be harmless during migration: %v", err)
	}
}

func TestLoadCLIConfigValidationErrors(t *testing.T) {
	path := useTempConfig(t)
	for content, want := range map[string]string{
		"default_ttl = \"bad\"\n": "parse default_ttl",
		"clipboard = \"maybe\"\n": "is not valid TOML",
		"not a config line\n":     "is not valid TOML",
		"launch_in = tmux\n":      "is not valid TOML",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadCLIConfig(); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("content %q error = %v", content, err)
		}
	}
	if err := os.WriteFile(path, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONTEXT_DROP_TTL", "bad")
	if _, err := LoadCLIConfig(); err == nil || !strings.Contains(err.Error(), "CONTEXT_DROP_TTL") {
		t.Fatalf("env ttl error = %v", err)
	}
}

func TestSaveCLIConfigPreservesRuntimeEnvOverrides(t *testing.T) {
	path := useTempConfig(t)
	persisted := CLIConfig{Endpoint: "https://file.example", UploadToken: "upload-file", DefaultTTL: time.Hour, Clipboard: true}
	if err := SaveCLIConfig(persisted); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONTEXT_DROP_ENDPOINT", "https://env.example")
	t.Setenv("CONTEXT_DROP_UPLOAD_TOKEN", "upload-env")
	runtimeCfg, err := LoadCLIConfig()
	if err != nil {
		t.Fatal(err)
	}
	runtimeCfg.Clipboard = false
	if err := SaveCLIConfig(runtimeCfg); err != nil {
		t.Fatal(err)
	}
	loaded := DefaultCLIConfig()
	if err := loadCLIConfigFile(path, &loaded); err != nil {
		t.Fatal(err)
	}
	if loaded.Endpoint != persisted.Endpoint || loaded.UploadToken != persisted.UploadToken || loaded.Clipboard {
		t.Fatalf("persisted config = %+v", loaded)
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
	if _, err := withoutRuntimeEnvOverrides(t.TempDir(), DefaultCLIConfig()); err == nil {
		t.Fatal("expected directory error")
	}
}

func TestLoadServerConfig(t *testing.T) {
	t.Setenv("CONTEXT_DROP_ADDR", ":9999")
	t.Setenv("CONTEXT_DROP_BASE_URL", "https://drop.example.com/")
	t.Setenv("CONTEXT_DROP_STORAGE", "gcs")
	t.Setenv("CONTEXT_DROP_DATA_DIR", ".data-test")
	t.Setenv("CONTEXT_DROP_GCS_BUCKET", "bucket")
	t.Setenv("CONTEXT_DROP_GCS_PREFIX", "/prefix/")
	t.Setenv("CONTEXT_DROP_UPLOAD_TOKEN", "upload-secret")
	t.Setenv("CONTEXT_DROP_DEFAULT_TTL", "2h")
	t.Setenv("CONTEXT_DROP_MAX_TTL", "24h")
	t.Setenv("CONTEXT_DROP_MAX_BYTES", "1234")
	cfg, err := LoadServerConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Addr != ":9999" || cfg.BaseURL != "https://drop.example.com" || cfg.Storage != "gcs" || cfg.DataDir != ".data-test" || cfg.GCSBucket != "bucket" || cfg.GCSPrefix != "prefix" || cfg.UploadToken != "upload-secret" || cfg.DefaultTTL != 2*time.Hour || cfg.MaxTTL != 24*time.Hour || cfg.MaxBytes != 1234 {
		t.Fatalf("server config = %+v", cfg)
	}
}

func TestConfigHelpersAndServerErrors(t *testing.T) {
	if got := preserveEnvDuration(time.Hour, 2*time.Hour, "MISSING_ENV"); got != time.Hour {
		t.Fatalf("duration = %s", got)
	}
	t.Setenv("DURATION_ENV", "1h")
	if got := preserveEnvDuration(time.Hour, 2*time.Hour, "DURATION_ENV"); got != 2*time.Hour {
		t.Fatalf("duration = %s", got)
	}
	if got := envString("MISSING_STRING_ENV", "fallback"); got != "fallback" {
		t.Fatalf("string = %q", got)
	}
	if got := envInt64("MISSING_INT_ENV", 42); got != 42 {
		t.Fatalf("int = %d", got)
	}
	t.Setenv("CONTEXT_DROP_UPLOAD_TOKEN", "")
	if cfg, err := LoadServerConfig(); err != nil || cfg.UploadToken != "" {
		t.Fatalf("public server config = %+v, error = %v", cfg, err)
	}
	t.Setenv("CONTEXT_DROP_UPLOAD_TOKEN", "secret")
	t.Setenv("CONTEXT_DROP_DEFAULT_TTL", "bad")
	if _, err := LoadServerConfig(); err == nil || !strings.Contains(err.Error(), "CONTEXT_DROP_DEFAULT_TTL") {
		t.Fatalf("duration error = %v", err)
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

func TestLaunchCommandsForSingleAgentsAreReadKeptAndComeFirst(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("CONTEXT_DROP_CONFIG", path)
	t.Setenv("CONTEXT_DROP_LAUNCH_COMMAND", "")
	if err := os.WriteFile(path, []byte("launch_command = \"dari {agent}\"\n\n[launch_commands]\ncodex = \"codex --yolo\"\npi = \"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadCLIConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.LaunchCommandFor("codex"); got != "codex --yolo" {
		t.Fatalf("codex: %q", got)
	}
	for _, kind := range []string{"claude", "pi"} {
		if got := cfg.LaunchCommandFor(kind); got != "dari {agent}" {
			t.Fatalf("%s: %q, want the command for every agent", kind, got)
		}
	}
	// Saving the config keeps them.
	if err := SaveCLIConfig(cfg); err != nil {
		t.Fatal(err)
	}
	again, err := LoadCLIConfig()
	if err != nil || again.LaunchCommandFor("codex") != "codex --yolo" || again.LaunchCommand != "dari {agent}" {
		t.Fatalf("after saving: %+v (%v)", again, err)
	}
}

// The file is read as TOML: comments after a value, and the dotted form of a table, mean what they
// say. What is saved is read back the same.
func TestTheConfigFileIsTOML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("CONTEXT_DROP_CONFIG", path)
	t.Setenv("CONTEXT_DROP_LAUNCH_IN", "")
	t.Setenv("CONTEXT_DROP_LAUNCH_COMMAND", "")
	content := "# where agents open\nlaunch_in = \"tmux\"  # my note\nlaunch_commands.claude = \"dari claude\"\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadCLIConfig()
	if err != nil || cfg.LaunchIn != "tmux" || cfg.LaunchCommandFor("claude") != "dari claude" {
		t.Fatalf("config = %+v (%v)", cfg, err)
	}
	cfg.SetupDone = true
	if err := SaveCLIConfig(cfg); err != nil {
		t.Fatal(err)
	}
	saved, _ := os.ReadFile(path)
	for _, want := range []string{`launch_in = "tmux"`, "setup_done = true", "[launch_commands]\nclaude = \"dari claude\""} {
		if !strings.Contains(string(saved), want) {
			t.Fatalf("saved file has no %q:\n%s", want, saved)
		}
	}
	again, err := LoadCLIConfig()
	if err != nil || again.LaunchIn != "tmux" || again.LaunchCommandFor("claude") != "dari claude" || !again.SetupDone {
		t.Fatalf("read back = %+v (%v)", again, err)
	}
}

func TestAutoUpdateIsWrittenOnlyWhenOff(t *testing.T) {
	path := useTempConfig(t)
	if err := SaveCLIConfig(DefaultCLIConfig()); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); strings.Contains(string(data), "auto_update") {
		t.Fatalf("a config with updates on says so:\n%s", data)
	}
	off := DefaultCLIConfig()
	off.NoAutoUpdate = true
	if err := SaveCLIConfig(off); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), "auto_update = false") {
		t.Fatalf("config with updates off:\n%s", data)
	}
	if cfg, err := LoadCLIConfigFile(); err != nil || !cfg.NoAutoUpdate {
		t.Fatalf("loaded %+v, %v; want updates off", cfg, err)
	}
	os.WriteFile(path, []byte("auto_update = true\n"), 0o600)
	if cfg, err := LoadCLIConfigFile(); err != nil || cfg.NoAutoUpdate {
		t.Fatalf("loaded %+v, %v; want updates on", cfg, err)
	}
}

// A server that changed its name says where its dashboard was and what its integrations were set up
// with. Each is an origin, and the old dashboard is a host of its own beside the new one.
func TestAServerThatMovedNamesWhereItWas(t *testing.T) {
	for _, k := range []string{"CONTEXT_DROP_TAILSCALE", "CONTEXT_DROP_CONSOLE_URL", "CONTEXT_DROP_OLD_CONSOLE_URL", "CONTEXT_DROP_CALLBACK_URL"} {
		t.Setenv(k, "")
	}
	t.Setenv("CONTEXT_DROP_BASE_URL", "https://new.example")
	t.Setenv("CONTEXT_DROP_CONSOLE_URL", "https://console.new.example")
	t.Setenv("CONTEXT_DROP_OLD_CONSOLE_URL", "https://console.old.example/")
	t.Setenv("CONTEXT_DROP_CALLBACK_URL", "https://old.example/")
	cfg, err := LoadServerConfig()
	if err != nil || cfg.OldConsoleURL != "https://console.old.example" || cfg.CallbackURL != "https://old.example" {
		t.Fatalf("a moved server's config = %q, %q, %v", cfg.OldConsoleURL, cfg.CallbackURL, err)
	}
	for _, c := range []struct{ key, value, want string }{
		{"CONTEXT_DROP_OLD_CONSOLE_URL", "https://console.new.example", "another host"},
		{"CONTEXT_DROP_OLD_CONSOLE_URL", "https://new.example", "another host"},
		{"CONTEXT_DROP_OLD_CONSOLE_URL", "console.old.example", "must be an origin"},
		{"CONTEXT_DROP_CALLBACK_URL", "https://old.example/v1", "must be an origin"},
		{"CONTEXT_DROP_CALLBACK_URL", "https://old.example#top", "must be an origin"},
		{"CONTEXT_DROP_OLD_CONSOLE_URL", "https://ada@console.old.example", "must be an origin"},
		{"CONTEXT_DROP_CONSOLE_URL", "https://console.new.example?x=1", "must be an origin"},
		{"CONTEXT_DROP_CONSOLE_URL", "", "needs CONTEXT_DROP_CONSOLE_URL"},
	} {
		was := os.Getenv(c.key)
		t.Setenv(c.key, c.value)
		if _, err := LoadServerConfig(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s=%q: %v", c.key, c.value, err)
		}
		t.Setenv(c.key, was)
	}
}

func TestRetirementRequiresCompletedMigration(t *testing.T) {
	t.Setenv("CONTEXT_DROP_RETIRE_LEGACY_HOSTS", "true")
	t.Setenv("CONTEXT_DROP_BASE_URL", "https://cdrop.dev")
	t.Setenv("CONTEXT_DROP_CONSOLE_URL", "https://console.cdrop.dev")
	t.Setenv("CONTEXT_DROP_OLD_CONSOLE_URL", "")
	t.Setenv("CONTEXT_DROP_CALLBACK_URL", "https://contextdrop.dev")
	if _, err := LoadServerConfig(); err == nil {
		t.Fatal("retired an active callback host")
	}
	t.Setenv("CONTEXT_DROP_CALLBACK_URL", "")
	if cfg, err := LoadServerConfig(); err != nil || !cfg.RetireLegacyHosts {
		t.Fatalf("retirement: %v", err)
	}
}

func TestUploadEndpointBinding(t *testing.T) {
	useTempConfig(t)
	t.Setenv("CONTEXT_DROP_UPLOAD_TOKEN", "")
	t.Setenv("CONTEXT_DROP_ENDPOINT", "")
	cfg := CLIConfig{UploadToken: "unbound"}
	cfg.SetUploadEndpoint("https://first.example")
	if cfg.UploadToken != "unbound" {
		t.Fatal("first endpoint lost its token")
	}
	if err := SaveCLIConfig(cfg); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONTEXT_DROP_ENDPOINT", cfg.Endpoint)
	cfg.UploadToken = "replacement"
	if err := SaveCLIConfig(cfg); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONTEXT_DROP_ENDPOINT", "https://other.example")
	runtime, err := LoadCLIConfig()
	if err != nil || runtime.UploadToken != "" {
		t.Fatalf("runtime override inherited token: %v", err)
	}
	if err := SaveCLIConfig(runtime); err != nil {
		t.Fatal(err)
	}
	saved, err := LoadCLIConfigFile()
	if err != nil || saved.Endpoint != cfg.Endpoint || saved.UploadToken != "replacement" {
		t.Fatalf("saved pair changed: %v", err)
	}
}
