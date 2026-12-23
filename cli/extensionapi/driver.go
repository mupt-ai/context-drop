package extensionapi

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sync"
)

// ModelQuestion is one yes-or-no condition Model.DecideAll weighs, under a name its answer comes back by.
type ModelQuestion struct {
	Name, Instructions string
}

// Model is the server's optional small language model, for quick decisions. Nil when unconfigured.
type Model interface {
	Complete(ctx context.Context, system, prompt string) (string, error)
	Decide(ctx context.Context, input, instructions string) (float64, error)
	DecideAll(ctx context.Context, input string, questions []ModelQuestion) (map[string]float64, error)
}

// BuildContext is what the host passes to each registered extension factory at server startup.
type BuildContext struct {
	// Getenv looks up configuration environment variables (defaults to os.Getenv).
	Getenv func(string) string
	// Log is the server's structured logger (defaults to slog.Default()).
	Log *slog.Logger
	// Model is the server's optional small language model (may be nil).
	Model Model
	// HasTokenKey reports whether the server has a token sealing key configured (CONTEXT_DROP_TOKEN_KEY).
	HasTokenKey bool
}

// Env returns the environment variable value from Getenv (or os.Getenv if nil).
func (c BuildContext) Env(key string) string {
	if c.Getenv != nil {
		return c.Getenv(key)
	}
	return os.Getenv(key)
}

// Logger returns c.Log, or slog.Default() when nil.
func (c BuildContext) Logger() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.Default()
}

// Factory constructs an in-process Extension from the server's BuildContext.
// Returning (nil, nil) indicates the extension is not enabled for this server configuration.
type Factory func(ctx context.Context, cfg BuildContext) (Extension, error)

// Driver pairs a registered extension name with its Factory.
type Driver struct {
	Name    string
	Factory Factory
}

var (
	driversMu sync.RWMutex
	drivers   []Driver
	driverMap = map[string]Factory{}
)

// Register registers a compiled-in extension factory by name, typically from an extension package's
// init() function (in the style of database/sql drivers). It panics if name is invalid, factory is nil,
// or name is already registered.
func Register(name string, factory Factory) {
	if !ValidExtensionName(name) {
		panic(fmt.Sprintf("extensionapi.Register: invalid extension name %q", name))
	}
	if factory == nil {
		panic(fmt.Sprintf("extensionapi.Register: nil factory for %q", name))
	}
	driversMu.Lock()
	defer driversMu.Unlock()
	if _, dup := driverMap[name]; dup {
		panic(fmt.Sprintf("extensionapi.Register: duplicate extension %q", name))
	}
	driverMap[name] = factory
	drivers = append(drivers, Driver{Name: name, Factory: factory})
}

// Registered returns all registered compiled-in extension drivers in registration order.
func Registered() []Driver {
	driversMu.RLock()
	defer driversMu.RUnlock()
	return slices.Clone(drivers)
}

// BuildAll instantiates every registered compiled-in extension driver with cfg.
// Drivers returning (nil, nil) are omitted.
func BuildAll(ctx context.Context, cfg BuildContext) ([]Extension, error) {
	var out []Extension
	for _, d := range Registered() {
		ext, err := d.Factory(ctx, cfg)
		if err != nil {
			return nil, fmt.Errorf("extension %s: %w", d.Name, err)
		}
		if ext != nil {
			out = append(out, ext)
		}
	}
	return out, nil
}
