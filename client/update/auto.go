package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

// AutoEnv turns automatic updates off (0, false, off, no) or on (1, true, on, yes), whatever
// config.toml's auto_update says.
const AutoEnv = "CONTEXT_DROP_AUTO_UPDATE"

// EnvSetting reads AutoEnv: on, and whether it says anything.
func EnvSetting() (on, set bool) {
	return ParseSwitch(os.Getenv(AutoEnv))
}

// ParseSwitch reads on or off, and whether s says either.
func ParseSwitch(s string) (on, ok bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "0", "false", "off", "no":
		return false, true
	case "1", "true", "on", "yes":
		return true, true
	}
	return false, false
}

// ErrSourceBuild is a binary built from source, which has no release to update from.
var ErrSourceBuild = errors.New("built from source")

// ErrManaged is a binary a package manager installed, which updates it itself.
var ErrManaged = errors.New("installed by a package manager")

// managedPaths mark a binary a package manager owns, by a part of its path with links resolved.
var managedPaths = []struct{ part, name string }{
	{"/Cellar/", "Homebrew"},
	{"/Caskroom/", "Homebrew"},
	{"/nix/store/", "Nix"},
	{"/snap/", "Snap"},
	{"/.asdf/installs/", "asdf"},
	{"/mise/installs/", "mise"},
	{"/usr/bin/", "the system's package manager"},
	{"/usr/sbin/", "the system's package manager"},
}

// Managed names the package manager that owns the binary at path, a path with no links left in it, or
// returns "".
func Managed(path string) string {
	for _, m := range managedPaths {
		if strings.Contains(filepath.ToSlash(path), m.part) {
			return m.name
		}
	}
	return ""
}

// Newer reports whether release is a newer version than current. Neither may be a source build.
func Newer(release, current string) bool {
	return semver.IsValid(release) && semver.IsValid(current) && semver.Compare(release, current) > 0
}

// Update is a release Auto installed.
type Update struct {
	From, To string
	// Path is the binary it replaced (Target), to run in place of this one.
	Path string
}

// The schedule Auto keeps when its fields leave it out.
const (
	DefaultEvery     = 6 * time.Hour
	DefaultFirstWait = 2 * time.Minute
	DefaultMinRetry  = 15 * time.Minute
	DefaultMaxRetry  = 24 * time.Hour
)

// Auto keeps a long-running binary on the latest release: it checks now and then, and installs a newer
// release the way `cdrop update` does, checksum and all, after running it once to see that it starts.
// It never installs an older release or the same one again.
type Auto struct {
	Current string // the version running
	Target  string // the binary to replace, with no links left in its path
	Client  *http.Client
	// State is the file the schedule is kept in, so a daemon that restarts (or crashes and is restarted)
	// does not check again at once, and backs off a failing update across restarts.
	State string
	// Enabled is asked before every check, so turning updates off needs no restart. Nil is on.
	Enabled func() (bool, error)
	// Verify runs the new binary, staged beside Target, before it replaces anything. Nil skips it.
	Verify func(ctx context.Context, bin, version string) error
	Log    *slog.Logger

	// Every is the time between checks; FirstWait the least time before the first one after a start.
	// A failed check is tried again after MinRetry, doubling to MaxRetry.
	Every, FirstWait, MinRetry, MaxRetry time.Duration

	now   func() time.Time
	sleep func(ctx context.Context, until time.Time) error
	jit   func(n int64) int64
}

// schedule is what State holds.
type schedule struct {
	Next      time.Time `json:"next"`
	Failures  int       `json:"failures,omitempty"`
	LastError string    `json:"last_error,omitempty"`
}

// Eligible says why this binary cannot update itself, or returns nil when it can.
func (a Auto) Eligible() error {
	if v, err := Normalize(a.Current); err != nil || v != a.Current || !semver.IsValid(v) {
		return fmt.Errorf("this binary was %w (version %s)", ErrSourceBuild, a.Current)
	}
	if m := Managed(a.Target); m != "" {
		return fmt.Errorf("%s was %w (%s)", a.Target, ErrManaged, m)
	}
	return Writable(filepath.Dir(a.Target))
}

// Check looks for a newer release once, and installs it when there is one.
func (a Auto) Check(ctx context.Context) (Update, bool, error) {
	latest, err := Latest(ctx, a.client())
	if err != nil {
		return Update{}, false, err
	}
	if !Newer(latest, a.Current) {
		return Update{}, false, nil
	}
	if err := install(ctx, a.client(), latest, a.Target, a.Verify); err != nil {
		return Update{}, false, fmt.Errorf("installing %s: %w", latest, err)
	}
	return Update{From: a.Current, To: latest, Path: a.Target}, true, nil
}

// Run checks on the schedule until it installs a release or ctx ends, and reports the release. A binary
// that cannot update itself (Eligible) returns at once, after one line in the log.
func (a Auto) Run(ctx context.Context) (Update, bool) {
	log := a.log()
	if err := a.Eligible(); err != nil {
		log.Info("automatic updates are off: "+err.Error()+"; run `cdrop update` to update", "dir", filepath.Dir(a.Target))
		return Update{}, false
	}
	st := a.load()
	off := false
	next := a.after(a.firstWait())
	if st.Next.After(next) {
		next = st.Next
	}
	for {
		if err := a.wait(ctx, next); err != nil {
			return Update{}, false
		}
		on, err := a.enabled()
		switch {
		case err != nil:
			log.Warn("automatic update skipped", "err", err)
			next = a.after(a.every())
			continue
		case !on:
			if !off {
				log.Info("automatic updates are turned off (auto_update in config.toml, or " + AutoEnv + ")")
			}
			off, next = true, a.after(a.every())
			continue
		}
		if off {
			log.Info("automatic updates are turned on")
		}
		off = false
		up, installed, err := a.Check(ctx)
		if ctx.Err() != nil {
			return Update{}, false
		}
		if err != nil {
			st.Failures++
			st.LastError = err.Error()
			retry := a.retry(st.Failures)
			log.Warn("automatic update failed; this binary was not changed", "err", err, "failures", st.Failures, "retry_in", retry.Round(time.Second))
			st.Next = a.after(retry)
		} else {
			st.Failures, st.LastError = 0, ""
			st.Next = a.after(a.jitter(a.every()))
		}
		a.save(st)
		next = st.Next
		if installed {
			return up, true
		}
	}
}

// retry is the wait after failures in a row: MinRetry doubling to MaxRetry, each at a random point in
// its second half so machines that failed together do not try again together.
func (a Auto) retry(failures int) time.Duration {
	d, limit := a.minRetry(), a.maxRetry()
	for i := 1; i < failures && d < limit; i++ {
		d *= 2
	}
	d = min(d, limit)
	return d/2 + time.Duration(a.random(int64(d/2)+1))
}

// jitter is d moved by up to a tenth either way.
func (a Auto) jitter(d time.Duration) time.Duration {
	spread := int64(d / 10)
	return d - time.Duration(spread) + time.Duration(a.random(2*spread+1))
}

func (a Auto) random(n int64) int64 {
	if n <= 0 {
		return 0
	}
	if a.jit != nil {
		return a.jit(n)
	}
	return rand.Int64N(n)
}

func (a Auto) after(d time.Duration) time.Time { return a.clock().Add(d) }

func (a Auto) clock() time.Time {
	if a.now != nil {
		return a.now()
	}
	// The wall clock, with no monotonic reading: a laptop asleep past a check checks when it wakes.
	return time.Now().Round(0)
}

// wait sleeps until the wall clock reaches until, which a computer's sleep moves past.
func (a Auto) wait(ctx context.Context, until time.Time) error {
	if a.sleep != nil {
		return a.sleep(ctx, until)
	}
	for {
		left := until.Sub(a.clock())
		if left <= 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(left, time.Minute)):
		}
	}
}

func (a Auto) firstWait() time.Duration {
	d := a.FirstWait
	if d <= 0 {
		d = DefaultFirstWait
	}
	// Between FirstWait and twice it, so a fleet that restarts together does not check together.
	return d + time.Duration(a.random(int64(d)+1))
}

func (a Auto) every() time.Duration    { return orDefault(a.Every, DefaultEvery) }
func (a Auto) minRetry() time.Duration { return orDefault(a.MinRetry, DefaultMinRetry) }
func (a Auto) maxRetry() time.Duration { return orDefault(a.MaxRetry, DefaultMaxRetry) }

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

func (a Auto) enabled() (bool, error) {
	if a.Enabled == nil {
		return true, nil
	}
	return a.Enabled()
}

func (a Auto) client() *http.Client {
	if a.Client != nil {
		return a.Client
	}
	return &http.Client{Timeout: 5 * time.Minute}
}

func (a Auto) log() *slog.Logger {
	if a.Log != nil {
		return a.Log
	}
	return slog.Default()
}

// load reads the schedule; a missing or unreadable one is a fresh start.
func (a Auto) load() schedule {
	var st schedule
	if a.State == "" {
		return st
	}
	if data, err := os.ReadFile(a.State); err == nil {
		if json.Unmarshal(data, &st) != nil {
			st = schedule{}
		}
	}
	return st
}

func (a Auto) save(st schedule) {
	if a.State == "" {
		return
	}
	data, _ := json.MarshalIndent(st, "", "  ")
	tmp := fmt.Sprintf("%s.%d", a.State, os.Getpid())
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		a.log().Warn("could not save the automatic update schedule", "err", err)
		return
	}
	if err := os.Rename(tmp, a.State); err != nil {
		os.Remove(tmp)
		a.log().Warn("could not save the automatic update schedule", "err", err)
	}
}
