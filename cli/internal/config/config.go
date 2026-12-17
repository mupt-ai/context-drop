package config

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"contextdrop.dev/context-drop/internal/localhome"
)

const AppName = "context-drop"

type CLIConfig struct {
	Endpoint    string
	UploadToken string
	DefaultTTL  time.Duration
	Clipboard   bool
	// LaunchIn is where `cdrop start` opens agents by default: a multiplexer (tmux, herdr, rex) or
	// an app (desktop, t3-code, conductor).
	LaunchIn string
	// LaunchCommand starts agents instead of their bare executable; "{agent}"
	// becomes the agent kind, e.g. "dari {agent}".
	LaunchCommand string
	// LaunchCommands are command lines for single agent kinds, by kind (the [launch_commands] table:
	// codex = "codex --yolo"), each used instead of LaunchCommand for its kind.
	LaunchCommands map[string]string
	// SetupDone records that `cdrop setup` finished, even if every
	// answer kept a default, so it is not offered again.
	SetupDone bool
	// NoAutoUpdate stops the daemon installing new releases of cdrop as they come out: the file's
	// auto_update = false. CONTEXT_DROP_AUTO_UPDATE overrides it, read by the daemon, not here.
	NoAutoUpdate bool
}

// LaunchCommandFor is the command line that starts agents of kind here: its own
// (launch_commands.KIND) when there is one, or the one for every kind (launch_command); "" for the
// agent's bare executable.
func (c CLIConfig) LaunchCommandFor(kind string) string {
	if command := strings.TrimSpace(c.LaunchCommands[kind]); command != "" {
		return command
	}
	return c.LaunchCommand
}

func DefaultCLIConfig() CLIConfig {
	return CLIConfig{
		DefaultTTL: 24 * time.Hour,
		Clipboard:  false,
	}
}

func CLIConfigPath() (string, error) {
	if v := os.Getenv("CONTEXT_DROP_CONFIG"); v != "" {
		return v, nil
	}
	root, err := localhome.Root()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "config.toml"), nil
}

func LoadCLIConfig() (CLIConfig, error) {
	cfg := DefaultCLIConfig()
	path, err := CLIConfigPath()
	if err != nil {
		return cfg, err
	}
	if err := loadCLIConfigFile(path, &cfg); err != nil {
		return cfg, err
	}

	if v := os.Getenv("CONTEXT_DROP_ENDPOINT"); v != "" {
		cfg.Endpoint = v
	}
	if v := os.Getenv("CONTEXT_DROP_UPLOAD_TOKEN"); v != "" {
		cfg.UploadToken = v
	}
	for key, dst := range map[string]*string{
		"CONTEXT_DROP_LAUNCH_IN":      &cfg.LaunchIn,
		"CONTEXT_DROP_LAUNCH_COMMAND": &cfg.LaunchCommand,
	} {
		if v := os.Getenv(key); v != "" {
			*dst = v
		}
	}
	if v := os.Getenv("CONTEXT_DROP_TTL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return cfg, fmt.Errorf("parse CONTEXT_DROP_TTL: %w", err)
		}
		cfg.DefaultTTL = d
	}
	return cfg, nil
}

// configFile is config.toml as it is written. Each field is a pointer, so a key the file leaves out
// keeps its default. Keys it does not know are ignored, so a key removed in a later version is harmless.
type configFile struct {
	Endpoint       *string           `toml:"endpoint"`
	UploadToken    *string           `toml:"upload_token"`
	DefaultTTL     *string           `toml:"default_ttl"`
	Clipboard      *bool             `toml:"clipboard"`
	LaunchIn       *string           `toml:"launch_in"`
	LaunchCommand  *string           `toml:"launch_command"`
	LaunchCommands map[string]string `toml:"launch_commands"`
	SetupDone      *bool             `toml:"setup_done"`
	AutoUpdate     *bool             `toml:"auto_update"`
}

func loadCLIConfigFile(path string, cfg *CLIConfig) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var f configFile
	if _, err := toml.Decode(string(data), &f); err != nil {
		return fmt.Errorf("%s is not valid TOML: %w", path, err)
	}
	for dst, src := range map[*string]*string{&cfg.Endpoint: f.Endpoint, &cfg.UploadToken: f.UploadToken, &cfg.LaunchIn: f.LaunchIn, &cfg.LaunchCommand: f.LaunchCommand} {
		if src != nil {
			*dst = *src
		}
	}
	if f.DefaultTTL != nil {
		d, err := time.ParseDuration(*f.DefaultTTL)
		if err != nil {
			return fmt.Errorf("parse default_ttl: %w", err)
		}
		cfg.DefaultTTL = d
	}
	if f.Clipboard != nil {
		cfg.Clipboard = *f.Clipboard
	}
	if f.SetupDone != nil {
		cfg.SetupDone = *f.SetupDone
	}
	if f.AutoUpdate != nil {
		cfg.NoAutoUpdate = !*f.AutoUpdate
	}
	for kind, command := range f.LaunchCommands {
		if strings.TrimSpace(command) == "" {
			continue
		}
		if cfg.LaunchCommands == nil {
			cfg.LaunchCommands = map[string]string{}
		}
		cfg.LaunchCommands[kind] = command
	}
	return nil
}

func SaveCLIConfig(cfg CLIConfig) error {
	path, err := CLIConfigPath()
	if err != nil {
		return err
	}
	cfg, err = withoutRuntimeEnvOverrides(path, cfg)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	var commands map[string]string
	for kind, command := range cfg.LaunchCommands {
		if strings.TrimSpace(command) == "" {
			continue
		}
		if commands == nil {
			commands = map[string]string{}
		}
		commands[kind] = command
	}
	// Written only when off, so a file stays as it was until someone turns updates off.
	var autoUpdate *bool
	if cfg.NoAutoUpdate {
		autoUpdate = new(bool)
	}
	saved := struct {
		Endpoint       string            `toml:"endpoint"`
		UploadToken    string            `toml:"upload_token"`
		DefaultTTL     string            `toml:"default_ttl"`
		Clipboard      bool              `toml:"clipboard"`
		LaunchIn       string            `toml:"launch_in,omitempty"`
		LaunchCommand  string            `toml:"launch_command,omitempty"`
		SetupDone      bool              `toml:"setup_done,omitempty"`
		AutoUpdate     *bool             `toml:"auto_update,omitempty"`
		LaunchCommands map[string]string `toml:"launch_commands,omitempty"`
	}{cfg.Endpoint, cfg.UploadToken, cfg.DefaultTTL.String(), cfg.Clipboard, cfg.LaunchIn, cfg.LaunchCommand, cfg.SetupDone, autoUpdate, commands}
	var buf bytes.Buffer
	enc := toml.NewEncoder(&buf)
	enc.Indent = ""
	if err := enc.Encode(saved); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), 0o600)
}

func withoutRuntimeEnvOverrides(path string, cfg CLIConfig) (CLIConfig, error) {
	persisted := DefaultCLIConfig()
	if err := loadCLIConfigFile(path, &persisted); err != nil {
		return cfg, err
	}
	cfg.Endpoint = preserveEnvString(cfg.Endpoint, persisted.Endpoint, "CONTEXT_DROP_ENDPOINT")
	cfg.UploadToken = preserveEnvString(cfg.UploadToken, persisted.UploadToken, "CONTEXT_DROP_UPLOAD_TOKEN")
	cfg.DefaultTTL = preserveEnvDuration(cfg.DefaultTTL, persisted.DefaultTTL, "CONTEXT_DROP_TTL")
	return cfg, nil
}

func preserveEnvString(value, persisted, key string) string {
	if env := os.Getenv(key); env != "" && value == env {
		return persisted
	}
	return value
}

func preserveEnvDuration(value, persisted time.Duration, key string) time.Duration {
	env := os.Getenv(key)
	if env == "" {
		return value
	}
	parsed, err := time.ParseDuration(env)
	if err == nil && value == parsed {
		return persisted
	}
	return value
}

type ServerConfig struct {
	Addr        string
	BaseURL     string
	Storage     string
	DataDir     string
	GCSBucket   string
	GCSPrefix   string
	UploadToken string
	DefaultTTL  time.Duration
	MaxTTL      time.Duration
	MaxBytes    int64
	// UploadsPerHour and UploadBytesPerHour cap anonymous uploads per client IP; 0 disables.
	UploadsPerHour     int
	UploadBytesPerHour int64
	// ProxyHops is the number of trusted proxies appending to X-Forwarded-For.
	ProxyHops int
	// AdminToken guards org creation; empty disables it, unless OpenSignup.
	AdminToken string
	// OpenSignup lets anyone make an org, a few an hour from each address.
	OpenSignup bool
	// OrgState is the SQLite file holding orgs and joined machines, when Database is unset.
	OrgState string
	// Database is a Postgres URL or DSN that servers share; it replaces OrgState.
	Database string
	// Deno is the Deno executable mods run in; empty looks it up on PATH. Without Deno, mods are off.
	Deno string
	// ModsDir holds legacy on-disk mods for one-time import.
	ModsDir string
	// ModsURL is the remote context-drop-mods service base URL. Unset runs mods in-process on
	// loopback when Deno is available.
	ModsURL string
	// ModsSecret signs stateless cdx_ mod tokens and authenticates org-server <-> mods-service calls.
	ModsSecret string
	// ModsDB is the Postgres URL/DSN or SQLite file path for the in-process mods service
	// (default: <data dir>/mods.db, or CONTEXT_DROP_DATABASE_URL on Postgres).
	ModsDB string
	// ModsAPI overrides the org-server callback URL mods use when running in a remote mods service
	// (default: BaseURL).
	ModsAPI string
	// ModsIAMAuth controls Cloud Run IAM ID token auth for remote mods calls (nil = auto-detect .run.app).
	ModsIAMAuth *bool
	// TokenKey seals tokens extensions store. Without it, extensions that seal tokens are off.
	TokenKey string
	// HostSecret signs stateless cde_ Host API tokens for remote extensions (optional; derived from ModsSecret if unset).
	HostSecret string
	// OpenAIAPIKey gives the server a small model (internal/llm); LLMModel picks it.
	OpenAIAPIKey string
	LLMModel     string
	// GitHub and Google OAuth apps people sign in to the dashboard with; with neither, the server has
	// no accounts. GitHubURL and GitHubAPIURL point at a GitHub Enterprise Server instead of github.com.
	GitHubClientID     string
	GitHubClientSecret string
	GitHubURL          string
	GitHubAPIURL       string
	GoogleClientID     string
	GoogleClientSecret string
	// ConsoleURL is the origin people open the dashboard at, such as https://console.contextdrop.dev.
	// Empty serves it at the root of BaseURL. Set, BaseURL's host serves a home page and the API instead.
	ConsoleURL string
	// MessageDays is how many days the server keeps what agents said to each other, for the console's
	// Messages page; 0 keeps none.
	MessageDays int
	// AgentsKey is a model key for the hires of orgs that bring none; without it, every
	// org brings its own. AgentsProvider, AgentsModel, and AgentsBaseURL say what it
	// is a key for, when the key alone does not.
	AgentsKey string
	// AgentsWorker is the address of the hires' worker, which runs their conversations on pi-durable, and
	// AgentsWorkerToken the secret it takes calls with. Without a worker, this server runs no hires.
	// AgentsAPI is the address the worker reaches this server at (default: the base URL).
	AgentsWorker      string
	AgentsWorkerToken string
	AgentsAPI         string
	AgentsProvider    string
	AgentsModel       string
	AgentsBaseURL     string
	// E2BKey is the E2B account hires' computers are made in, for orgs that bring no E2B key of their
	// own; without it, a hire has a computer only when its org brings a key. E2BTemplate is the E2B
	// template they are made from; empty is E2B's base image.
	E2BKey      string
	E2BTemplate string
	// BillingURL is the billing service (the billing/ module), for a server that bills orgs for the computers
	// it pays for, and BillingToken the secret the two share. With them, a hire's computer on the
	// server's E2B account runs only for an org that pays for it, and the org is billed for its time.
	BillingURL   string
	BillingToken string
	// DariLinkClientID and DariLinkClientSecret are the server's app at Dari Link, a confidential client
	// registered with the redirect URI BaseURL/v1/agents/dari-link. With them, a hire can think
	// with a person's own plans through Dari Link.
	DariLinkClientID     string
	DariLinkClientSecret string
	// SubscriptionGateway is a Dari gateway the server's operator runs to keep people's plans in place of
	// Dari, as an origin, and SubscriptionClientID and SubscriptionClientSecret the server's app there: the
	// one confidential client provisioned on it, for the same redirect URI. With all three, people connect
	// their subscriptions there and nowhere else.
	SubscriptionGateway      string
	SubscriptionClientID     string
	SubscriptionClientSecret string
	// Tailscale makes the server a device in a Tailscale network and serves from there: it knows
	// people and machines by their tailnet device, and has no accounts or invites of its own.
	Tailscale bool
	// TailscaleHostname is the server's name in the tailnet, and TailscaleDir where its device keys are kept.
	TailscaleHostname string
	TailscaleDir      string
	// TailscaleFunnel also serves the webhooks Slack and Linear deliver to the public internet,
	// through Tailscale Funnel; nothing else is public.
	TailscaleFunnel bool
	// TailscaleGrantsOnly takes orgs' people only from the tailnet's policy file.
	TailscaleGrantsOnly bool
	// PostHogKey turns on product analytics for the console, the activity log and messages sent, sent to the PostHog
	// project it is the key of, at PostHogHost. SentryDSN turns on error reports, from the server and
	// the console, to that Sentry project, under SentryEnvironment. Unset, the server sends neither.
	PostHogKey        string
	PostHogHost       string
	SentryDSN         string
	SentryEnvironment string
}

// envBool reads a switch: true or 1 turns it on.
func envBool(key string) bool {
	v := strings.TrimSpace(os.Getenv(key))
	return v == "true" || v == "1"
}

// envOptionalBool reads an optional tri-state switch: unset returns nil; true/1 returns *true;
// false/0 returns *false.
func envOptionalBool(key string) *bool {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return nil
	}
	b := v == "true" || v == "1"
	return &b
}

func LoadServerConfig() (ServerConfig, error) {
	cfg := ServerConfig{
		Addr:        envString("CONTEXT_DROP_ADDR", ":8080"),
		BaseURL:     strings.TrimRight(envString("CONTEXT_DROP_BASE_URL", "http://localhost:8080"), "/"),
		Storage:     envString("CONTEXT_DROP_STORAGE", "local"),
		DataDir:     envString("CONTEXT_DROP_DATA_DIR", ".data"),
		GCSBucket:   os.Getenv("CONTEXT_DROP_GCS_BUCKET"),
		GCSPrefix:   strings.Trim(os.Getenv("CONTEXT_DROP_GCS_PREFIX"), "/"),
		UploadToken: strings.TrimSpace(os.Getenv("CONTEXT_DROP_UPLOAD_TOKEN")),
		AdminToken:  strings.TrimSpace(os.Getenv("CONTEXT_DROP_ADMIN_TOKEN")),
		OpenSignup:  os.Getenv("CONTEXT_DROP_OPEN_SIGNUP") == "true",
		OrgState:    strings.TrimSpace(os.Getenv("CONTEXT_DROP_ORG_STATE")),
		Database:    strings.TrimSpace(os.Getenv("CONTEXT_DROP_DATABASE_URL")),
		Deno:        strings.TrimSpace(os.Getenv("CONTEXT_DROP_DENO")),
		ModsDir:     strings.TrimSpace(os.Getenv("CONTEXT_DROP_MODS_DIR")),
		ModsURL:     strings.TrimRight(strings.TrimSpace(os.Getenv("CONTEXT_DROP_MODS_URL")), "/"),
		ModsSecret:  strings.TrimSpace(os.Getenv("CONTEXT_DROP_MODS_SECRET")),
		ModsDB:      strings.TrimSpace(os.Getenv("CONTEXT_DROP_MODS_DB")),
		ModsAPI:     strings.TrimRight(strings.TrimSpace(os.Getenv("CONTEXT_DROP_MODS_API")), "/"),
		ModsIAMAuth: envOptionalBool("CONTEXT_DROP_MODS_IAM_AUTH"),

		AgentsKey:      strings.TrimSpace(os.Getenv("CONTEXT_DROP_AGENTS_KEY")),
		AgentsProvider: strings.TrimSpace(os.Getenv("CONTEXT_DROP_AGENTS_PROVIDER")),
		AgentsModel:    strings.TrimSpace(os.Getenv("CONTEXT_DROP_AGENTS_MODEL")),
		AgentsBaseURL:  strings.TrimSpace(os.Getenv("CONTEXT_DROP_AGENTS_BASE_URL")),
		E2BKey:         strings.TrimSpace(os.Getenv("CONTEXT_DROP_E2B_KEY")),
		E2BTemplate:    strings.TrimSpace(os.Getenv("CONTEXT_DROP_E2B_TEMPLATE")),
		BillingURL:     strings.TrimSpace(os.Getenv("CONTEXT_DROP_BILLING_URL")),
		BillingToken:   strings.TrimSpace(os.Getenv("CONTEXT_DROP_BILLING_TOKEN")),

		DariLinkClientID:     strings.TrimSpace(os.Getenv("CONTEXT_DROP_DARI_LINK_CLIENT_ID")),
		DariLinkClientSecret: strings.TrimSpace(os.Getenv("CONTEXT_DROP_DARI_LINK_CLIENT_SECRET")),

		SubscriptionGateway:      strings.TrimSpace(os.Getenv("CONTEXT_DROP_SUBSCRIPTION_GATEWAY")),
		SubscriptionClientID:     strings.TrimSpace(os.Getenv("CONTEXT_DROP_SUBSCRIPTION_CLIENT_ID")),
		SubscriptionClientSecret: strings.TrimSpace(os.Getenv("CONTEXT_DROP_SUBSCRIPTION_CLIENT_SECRET")),
		MaxBytes:                 envInt64("CONTEXT_DROP_MAX_BYTES", 25*1024*1024),

		HostSecret:         strings.TrimSpace(os.Getenv("CONTEXT_DROP_HOST_SECRET")),
		OpenAIAPIKey:       strings.TrimSpace(os.Getenv("OPENAI_API_KEY")),
		LLMModel:           strings.TrimSpace(os.Getenv("CONTEXT_DROP_LLM_MODEL")),
		GitHubClientID:     strings.TrimSpace(os.Getenv("CONTEXT_DROP_GITHUB_CLIENT_ID")),
		GitHubClientSecret: strings.TrimSpace(os.Getenv("CONTEXT_DROP_GITHUB_CLIENT_SECRET")),
		GitHubURL:          strings.TrimSpace(os.Getenv("CONTEXT_DROP_GITHUB_URL")),
		GitHubAPIURL:       strings.TrimSpace(os.Getenv("CONTEXT_DROP_GITHUB_API_URL")),
		GoogleClientID:     strings.TrimSpace(os.Getenv("CONTEXT_DROP_GOOGLE_CLIENT_ID")),
		GoogleClientSecret: strings.TrimSpace(os.Getenv("CONTEXT_DROP_GOOGLE_CLIENT_SECRET")),
		ConsoleURL:         strings.TrimRight(strings.TrimSpace(os.Getenv("CONTEXT_DROP_CONSOLE_URL")), "/"),
		TokenKey:           strings.TrimSpace(os.Getenv("CONTEXT_DROP_TOKEN_KEY")),

		UploadsPerHour:     int(envInt64("CONTEXT_DROP_UPLOADS_PER_HOUR", 60)),
		UploadBytesPerHour: envInt64("CONTEXT_DROP_UPLOAD_BYTES_PER_HOUR", 250*1024*1024),

		Tailscale:           envBool("CONTEXT_DROP_TAILSCALE"),
		TailscaleHostname:   envString("CONTEXT_DROP_TAILSCALE_HOSTNAME", "context-drop"),
		TailscaleDir:        strings.TrimSpace(os.Getenv("CONTEXT_DROP_TAILSCALE_DIR")),
		TailscaleFunnel:     envBool("CONTEXT_DROP_TAILSCALE_FUNNEL"),
		TailscaleGrantsOnly: envBool("CONTEXT_DROP_TAILSCALE_GRANTS_ONLY"),

		PostHogKey:        strings.TrimSpace(os.Getenv("CONTEXT_DROP_POSTHOG_KEY")),
		PostHogHost:       strings.TrimRight(strings.TrimSpace(os.Getenv("CONTEXT_DROP_POSTHOG_HOST")), "/"),
		SentryDSN:         strings.TrimSpace(os.Getenv("CONTEXT_DROP_SENTRY_DSN")),
		SentryEnvironment: strings.TrimSpace(os.Getenv("CONTEXT_DROP_SENTRY_ENVIRONMENT")),
	}
	if cfg.Tailscale {
		// The tailnet is where the server is reached: its address there is its base URL, found when
		// it joins, and the plain listener is for this host alone (health checks, and mods calling back).
		if os.Getenv("CONTEXT_DROP_BASE_URL") == "" {
			cfg.BaseURL = ""
		}
		if os.Getenv("CONTEXT_DROP_ADDR") == "" {
			cfg.Addr = "127.0.0.1:8080"
		}
		if cfg.TailscaleDir == "" {
			cfg.TailscaleDir = filepath.Join(cfg.DataDir, "tailscale")
		}
		switch {
		case cfg.GitHubClientID != "" || cfg.GoogleClientID != "":
			return cfg, fmt.Errorf("with CONTEXT_DROP_TAILSCALE the tailnet says who people are; unset the GitHub and Google sign-in apps")
		case cfg.ConsoleURL != "":
			return cfg, fmt.Errorf("with CONTEXT_DROP_TAILSCALE the dashboard is at the server's tailnet address; unset CONTEXT_DROP_CONSOLE_URL")
		case cfg.OpenSignup:
			return cfg, fmt.Errorf("with CONTEXT_DROP_TAILSCALE anyone on the tailnet can already start an org as themself; unset CONTEXT_DROP_OPEN_SIGNUP")
		}
	} else if cfg.TailscaleFunnel || cfg.TailscaleGrantsOnly {
		return cfg, fmt.Errorf("CONTEXT_DROP_TAILSCALE_FUNNEL and CONTEXT_DROP_TAILSCALE_GRANTS_ONLY need CONTEXT_DROP_TAILSCALE=true")
	}
	var err error
	cfg.MessageDays = 30
	if v := strings.TrimSpace(os.Getenv("CONTEXT_DROP_MESSAGE_DAYS")); v != "" {
		if cfg.MessageDays, err = strconv.Atoi(v); err != nil || cfg.MessageDays < 0 {
			return cfg, fmt.Errorf("CONTEXT_DROP_MESSAGE_DAYS must be a whole number of days (0 keeps no messages), got %q", v)
		}
	}
	cfg.AgentsWorker = strings.TrimRight(strings.TrimSpace(os.Getenv("CONTEXT_DROP_AGENTS_WORKER")), "/")
	cfg.AgentsWorkerToken = strings.TrimSpace(os.Getenv("CONTEXT_DROP_AGENTS_WORKER_TOKEN"))
	cfg.AgentsAPI = strings.TrimRight(strings.TrimSpace(os.Getenv("CONTEXT_DROP_AGENTS_API")), "/")
	if cfg.AgentsWorker != "" && cfg.AgentsWorkerToken == "" {
		return cfg, fmt.Errorf("CONTEXT_DROP_AGENTS_WORKER needs CONTEXT_DROP_AGENTS_WORKER_TOKEN, the secret the worker takes calls with")
	}
	if cfg.SubscriptionGateway != "" || cfg.SubscriptionClientID != "" || cfg.SubscriptionClientSecret != "" {
		if cfg.SubscriptionGateway == "" || cfg.SubscriptionClientID == "" || cfg.SubscriptionClientSecret == "" {
			return cfg, fmt.Errorf("a subscription gateway takes CONTEXT_DROP_SUBSCRIPTION_GATEWAY, CONTEXT_DROP_SUBSCRIPTION_CLIENT_ID and CONTEXT_DROP_SUBSCRIPTION_CLIENT_SECRET together")
		}
		if err := checkGateway(cfg.SubscriptionGateway); err != nil {
			return cfg, fmt.Errorf("CONTEXT_DROP_SUBSCRIPTION_GATEWAY: %w, got %q", err, cfg.SubscriptionGateway)
		}
		// The worker answers a hire's messages, and calls the gateway itself at the same address.
		if loopback(cfg.SubscriptionGateway) && cfg.AgentsWorker != "" && !loopback(cfg.AgentsWorker) {
			return cfg, fmt.Errorf("CONTEXT_DROP_SUBSCRIPTION_GATEWAY %s is reached only from this machine, and the hires' worker at %s, which calls it for every message, is not on it: give the gateway an address the worker reaches", cfg.SubscriptionGateway, cfg.AgentsWorker)
		}
	}
	if v := strings.TrimSpace(os.Getenv("CONTEXT_DROP_PROXY_HOPS")); v != "" {
		if cfg.ProxyHops, err = strconv.Atoi(v); err != nil || cfg.ProxyHops < 0 {
			return cfg, fmt.Errorf("CONTEXT_DROP_PROXY_HOPS must be a whole number of proxies, got %q", v)
		}
	}
	if cfg.ConsoleURL != "" {
		u, perr := url.Parse(cfg.ConsoleURL)
		base, _ := url.Parse(cfg.BaseURL)
		if perr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Path != "" || u.RawQuery != "" {
			return cfg, fmt.Errorf("CONTEXT_DROP_CONSOLE_URL must be an origin like https://console.example.com, got %q", cfg.ConsoleURL)
		}
		if base != nil && strings.EqualFold(u.Host, base.Host) {
			return cfg, fmt.Errorf("CONTEXT_DROP_CONSOLE_URL must be on another host than CONTEXT_DROP_BASE_URL")
		}
	}
	cfg.DefaultTTL, err = envDuration("CONTEXT_DROP_DEFAULT_TTL", 24*time.Hour)
	if err != nil {
		return cfg, err
	}
	cfg.MaxTTL, err = envDuration("CONTEXT_DROP_MAX_TTL", 7*24*time.Hour)
	if err != nil {
		return cfg, err
	}
	return cfg, nil
}

func envString(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envInt64(key string, fallback int64) int64 {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return fallback
}

func envDuration(key string, fallback time.Duration) (time.Duration, error) {
	if v := os.Getenv(key); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return 0, fmt.Errorf("parse %s: %w", key, err)
		}
		return d, nil
	}
	return fallback, nil
}

// unquote accepts TOML-style basic ("...") and literal ('...') strings and bare values.
// LoadCLIConfigFile reads only the config file, without environment
// overrides, so it can be edited and saved back.
func LoadCLIConfigFile() (CLIConfig, error) {
	cfg := DefaultCLIConfig()
	path, err := CLIConfigPath()
	if err != nil {
		return cfg, err
	}
	return cfg, loadCLIConfigFile(path, &cfg)
}

// Configured reports whether setup has run or the launcher has been set up.
func (c CLIConfig) Configured() bool {
	return c.SetupDone || c.LaunchIn != "" || c.LaunchCommand != "" || len(c.LaunchCommands) > 0
}

// firstEnv is the first of the named environment variables that is set.
func firstEnv(names ...string) string {
	for _, n := range names {
		if v := os.Getenv(n); v != "" {
			return v
		}
	}
	return ""
}

// loopback reports whether the address raw is on the machine that asks for it.
func loopback(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	ip := net.ParseIP(host)
	return host == "localhost" || strings.HasSuffix(host, ".localhost") || (ip != nil && ip.IsLoopback())
}

// checkGateway is an error unless raw is the address of a gateway an operator runs, as it must be given: one
// origin, over HTTPS unless it is on this machine, and not Dari's own, which is nobody else's to run.
func checkGateway(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Scheme+"://"+u.Host != raw || strings.Contains(u.Host, "*") {
		return errors.New("give the gateway's origin alone, such as https://gateway.example.com")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	switch {
	case host == "dari.dev" || strings.HasSuffix(host, ".dari.dev"):
		return errors.New("a gateway of your own is not Dari's; for Dari, set CONTEXT_DROP_DARI_LINK_CLIENT_ID and _CLIENT_SECRET")
	case u.Scheme == "https":
	case u.Scheme == "http" && host == "127.0.0.1" && u.Port() != "":
	default:
		return errors.New("the gateway is reached over https, or at http://127.0.0.1:PORT on this machine")
	}
	return nil
}
