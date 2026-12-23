package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeReleases serves one release as GitHub does, and counts the requests made of it.
type fakeReleases struct {
	latest    string
	downloads atomic.Int32 // archive and checksum requests
	checks    atomic.Int32 // latest-release requests
}

func serveReleases(t *testing.T, latest, binary string, corrupt bool) *fakeReleases {
	t.Helper()
	f := &fakeReleases{latest: latest}
	archiveName, err := Platform(latest)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "cdrop", Mode: 0o755, Size: int64(len(binary)), Typeflag: tar.TypeReg})
	tw.Write([]byte(binary))
	tw.Close()
	gz.Close()
	sum := sha256.Sum256(buf.Bytes())
	recorded := hex.EncodeToString(sum[:])
	if corrupt {
		recorded = strings.Repeat("0", 64)
	}
	base := "/releases/download/" + latest + "/"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			f.checks.Add(1)
			http.Redirect(w, r, "/releases/tag/"+latest, http.StatusFound)
		case base + archiveName:
			f.downloads.Add(1)
			w.Write(buf.Bytes())
		case base + "context-drop_" + strings.TrimPrefix(latest, "v") + "_checksums.txt":
			f.downloads.Add(1)
			fmt.Fprintf(w, "%s  %s\n", recorded, archiveName)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	old := BaseURL
	BaseURL = srv.URL
	t.Cleanup(func() { BaseURL = old })
	return f
}

// installed writes the running binary, at version, into a folder of its own, and returns its path.
func installed(t *testing.T) string {
	t.Helper()
	target := filepath.Join(t.TempDir(), "cdrop")
	if err := os.WriteFile(target, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	return target
}

// fakeClock drives Auto.Run: every wait moves the clock to its end, and the given number of waits in,
// ctx is cancelled so Run returns.
type fakeClock struct {
	now    time.Time
	waits  []time.Duration // how long each wait was
	cancel context.CancelFunc
	limit  int
}

func (c *fakeClock) attach(a *Auto, cancel context.CancelFunc, limit int) {
	c.cancel, c.limit = cancel, limit
	a.now = func() time.Time { return c.now }
	a.sleep = func(ctx context.Context, until time.Time) error {
		if len(c.waits) >= c.limit {
			c.cancel()
			return ctx.Err()
		}
		c.waits = append(c.waits, until.Sub(c.now))
		c.now = until
		return nil
	}
	a.jit = func(n int64) int64 { return n / 2 }
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestCheckInstallsANewerReleaseAfterVerifyingIt(t *testing.T) {
	serveReleases(t, "v0.5.0", "NEW-BINARY", false)
	target := installed(t)
	var verified string
	a := Auto{Current: "v0.4.0", Target: target, Client: http.DefaultClient, Verify: func(_ context.Context, bin, version string) error {
		data, _ := os.ReadFile(bin)
		if filepath.Dir(bin) != filepath.Dir(target) || string(data) != "NEW-BINARY" || version != "v0.5.0" {
			t.Errorf("verify(%s, %s) ran %q; want the new release staged beside the target", bin, version, data)
		}
		verified = bin
		return nil
	}}
	up, ok, err := a.Check(context.Background())
	if err != nil || !ok {
		t.Fatalf("Check = %+v, %v, %v", up, ok, err)
	}
	if up != (Update{From: "v0.4.0", To: "v0.5.0", Path: target}) {
		t.Fatalf("update = %+v", up)
	}
	if data, _ := os.ReadFile(target); string(data) != "NEW-BINARY" {
		t.Fatalf("binary = %q", data)
	}
	if _, err := os.Stat(verified); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the staged copy %s was left behind (%v)", verified, err)
	}
}

func TestCheckKeepsTheBinaryWhenTheChecksumIsWrong(t *testing.T) {
	serveReleases(t, "v0.5.0", "NEW-BINARY", true)
	target := installed(t)
	a := Auto{Current: "v0.4.0", Target: target, Client: http.DefaultClient}
	if _, ok, err := a.Check(context.Background()); ok || err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("Check = %v, %v; want a checksum mismatch", ok, err)
	}
	if data, _ := os.ReadFile(target); string(data) != "OLD" {
		t.Fatalf("binary = %q, want it unchanged", data)
	}
}

func TestCheckKeepsTheBinaryWhenTheNewOneDoesNotRun(t *testing.T) {
	serveReleases(t, "v0.5.0", "NEW-BINARY", false)
	target := installed(t)
	a := Auto{Current: "v0.4.0", Target: target, Client: http.DefaultClient, Verify: func(context.Context, string, string) error {
		return errors.New("exec format error")
	}}
	if _, ok, err := a.Check(context.Background()); ok || err == nil || !strings.Contains(err.Error(), "did not run") {
		t.Fatalf("Check = %v, %v; want the failed run", ok, err)
	}
	if data, _ := os.ReadFile(target); string(data) != "OLD" {
		t.Fatalf("binary = %q, want it unchanged", data)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(target), ".cdrop.*")); len(left) > 0 {
		t.Fatalf("left behind %v", left)
	}
}

func TestCheckNeverDowngradesOrReinstalls(t *testing.T) {
	for _, current := range []string{"v0.5.0", "v0.6.0", "v1.0.0-rc.1"} {
		t.Run(current, func(t *testing.T) {
			f := serveReleases(t, "v0.5.0", "NEW-BINARY", false)
			target := installed(t)
			a := Auto{Current: current, Target: target, Client: http.DefaultClient}
			if _, ok, err := a.Check(context.Background()); ok || err != nil {
				t.Fatalf("Check = %v, %v; want nothing to do", ok, err)
			}
			if f.downloads.Load() != 0 {
				t.Fatalf("downloaded %d files for a release that is not newer", f.downloads.Load())
			}
			if data, _ := os.ReadFile(target); string(data) != "OLD" {
				t.Fatalf("binary = %q, want it unchanged", data)
			}
		})
	}
}

func TestCheckUpdatesAPrereleaseToItsRelease(t *testing.T) {
	serveReleases(t, "v0.5.0", "NEW-BINARY", false)
	target := installed(t)
	if _, ok, err := (Auto{Current: "v0.5.0-rc.2", Target: target, Client: http.DefaultClient}).Check(context.Background()); !ok || err != nil {
		t.Fatalf("Check = %v, %v; want v0.5.0 over its release candidate", ok, err)
	}
}

func TestEligibleSkipsSourceBuildsPackageManagersAndUnwritableFolders(t *testing.T) {
	writable := installed(t)
	if err := (Auto{Current: "v0.4.0", Target: writable}).Eligible(); err != nil {
		t.Fatalf("a release in a writable folder: %v", err)
	}
	for _, v := range []string{"dev", "", "0.4.0", "v0.4", "v0.4.0-rc.1+build.5"} {
		err := (Auto{Current: v, Target: writable}).Eligible()
		if v == "v0.4.0-rc.1+build.5" {
			if err != nil {
				t.Errorf("version %q: %v, want a release", v, err)
			}
			continue
		}
		if !errors.Is(err, ErrSourceBuild) {
			t.Errorf("version %q: %v, want ErrSourceBuild", v, err)
		}
	}
	for path, manager := range map[string]string{
		"/opt/homebrew/Cellar/cdrop/0.4.0/bin/cdrop":              "Homebrew",
		"/home/linuxbrew/.linuxbrew/Cellar/cdrop/0.4.0/bin/cdrop": "Homebrew",
		"/nix/store/abc-cdrop-0.4.0/bin/cdrop":                    "Nix",
		"/usr/bin/cdrop":                                          "the system's package manager",
	} {
		err := (Auto{Current: "v0.4.0", Target: path}).Eligible()
		if !errors.Is(err, ErrManaged) || !strings.Contains(err.Error(), manager) {
			t.Errorf("%s: %v, want ErrManaged by %s", path, err, manager)
		}
	}
	for _, path := range []string{"/usr/local/bin/cdrop", "/opt/homebrew/bin/cdrop", "/home/me/.local/bin/cdrop"} {
		if m := Managed(path); m != "" {
			t.Errorf("Managed(%s) = %s, want none: the installer puts cdrop there", path, m)
		}
	}
	if os.Geteuid() == 0 {
		t.Skip("root writes to any folder")
	}
	locked := t.TempDir()
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	if err := (Auto{Current: "v0.4.0", Target: filepath.Join(locked, "cdrop")}).Eligible(); !errors.Is(err, ErrNotWritable) {
		t.Fatalf("unwritable folder: %v, want ErrNotWritable", err)
	}
}

func TestRunDoesNothingForABinaryThatCannotUpdate(t *testing.T) {
	f := serveReleases(t, "v0.5.0", "NEW-BINARY", false)
	a := Auto{Current: "dev", Target: installed(t), Client: http.DefaultClient, Log: quiet()}
	a.sleep = func(context.Context, time.Time) error {
		t.Fatal("a source build waited for a check")
		return nil
	}
	if _, ok := a.Run(context.Background()); ok {
		t.Fatal("a source build updated")
	}
	if f.checks.Load() != 0 {
		t.Fatalf("a source build asked for the latest release %d times", f.checks.Load())
	}
}

func TestRunInstallsAfterTheFirstWaitAndKeepsTheSchedule(t *testing.T) {
	serveReleases(t, "v0.5.0", "NEW-BINARY", false)
	target := installed(t)
	state := filepath.Join(t.TempDir(), "auto-update.json")
	a := Auto{Current: "v0.4.0", Target: target, Client: http.DefaultClient, State: state, Log: quiet(), FirstWait: time.Minute, Every: 6 * time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clock := &fakeClock{now: time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)}
	clock.attach(&a, cancel, 5)
	up, ok := a.Run(ctx)
	if !ok || up.To != "v0.5.0" || up.Path != target {
		t.Fatalf("Run = %+v, %v", up, ok)
	}
	// The first check waits FirstWait and up to as long again, never none.
	if len(clock.waits) != 1 || clock.waits[0] < time.Minute || clock.waits[0] > 2*time.Minute {
		t.Fatalf("waits = %v, want one of one to two minutes", clock.waits)
	}
	st := readSchedule(t, state)
	if st.Failures != 0 || st.Next.Sub(clock.now) < 5*time.Hour || st.Next.Sub(clock.now) > 7*time.Hour {
		t.Fatalf("schedule = %+v at %v, want the next check about Every later", st, clock.now)
	}
}

func TestRunBacksOffAFailingUpdateAcrossRestarts(t *testing.T) {
	f := serveReleases(t, "v0.5.0", "NEW-BINARY", true)
	target := installed(t)
	state := filepath.Join(t.TempDir(), "auto-update.json")
	a := Auto{Current: "v0.4.0", Target: target, Client: http.DefaultClient, State: state, Log: quiet(),
		FirstWait: time.Minute, MinRetry: 10 * time.Minute, MaxRetry: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clock := &fakeClock{now: time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)}
	clock.attach(&a, cancel, 6)
	if _, ok := a.Run(ctx); ok {
		t.Fatal("installed a release whose checksum is wrong")
	}
	// The jitter is fixed at the middle of its range: retries at 3/4 of 10m, 20m, 40m, then the 1h cap.
	want := []time.Duration{90 * time.Second, 450 * time.Second, 900 * time.Second, 1800 * time.Second, 2700 * time.Second, 2700 * time.Second}
	if fmt.Sprint(clock.waits) != fmt.Sprint(want) {
		t.Fatalf("waits = %v, want %v", clock.waits, want)
	}
	if got := f.checks.Load(); got != 6 {
		t.Fatalf("checked %d times, want one a wait", got)
	}
	if data, _ := os.ReadFile(target); string(data) != "OLD" {
		t.Fatalf("binary = %q, want it unchanged", data)
	}
	st := readSchedule(t, state)
	if st.Failures != 6 || !strings.Contains(st.LastError, "checksum mismatch") || !st.Next.After(clock.now) {
		t.Fatalf("schedule = %+v at %v", st, clock.now)
	}

	// A daemon that restarts waits for the schedule it left, not only the first wait.
	restarted := a
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	start := clock.now
	again := &fakeClock{now: start}
	again.attach(&restarted, cancel, 1)
	restarted.Run(ctx)
	if len(again.waits) != 1 || again.waits[0] != st.Next.Sub(start) {
		t.Fatalf("after a restart waited %v, want until the saved next check (%v)", again.waits, st.Next.Sub(start))
	}
}

func TestRunChecksNothingWhileTurnedOff(t *testing.T) {
	f := serveReleases(t, "v0.5.0", "NEW-BINARY", false)
	target := installed(t)
	on := false
	a := Auto{Current: "v0.4.0", Target: target, Client: http.DefaultClient, Log: quiet(), Every: time.Hour,
		Enabled: func() (bool, error) { return on, nil }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clock := &fakeClock{now: time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)}
	clock.attach(&a, cancel, 3)
	if _, ok := a.Run(ctx); ok {
		t.Fatal("updated while turned off")
	}
	if f.checks.Load() != 0 || f.downloads.Load() != 0 {
		t.Fatalf("made %d checks and %d downloads while turned off", f.checks.Load(), f.downloads.Load())
	}

	// Turned on again, the next check updates, with no restart.
	on = true
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	clock.attach(&a, cancel, 5)
	if _, ok := a.Run(ctx); !ok {
		t.Fatal("did not update once turned on")
	}
}

func TestRunSkipsACheckWhenItCannotTellWhetherItIsOn(t *testing.T) {
	f := serveReleases(t, "v0.5.0", "NEW-BINARY", false)
	a := Auto{Current: "v0.4.0", Target: installed(t), Client: http.DefaultClient, Log: quiet(),
		Enabled: func() (bool, error) { return false, errors.New("config.toml is not valid TOML") }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	(&fakeClock{now: time.Now()}).attach(&a, cancel, 2)
	if _, ok := a.Run(ctx); ok || f.checks.Load() != 0 {
		t.Fatalf("updated (%v) or checked (%d) with an unreadable setting", ok, f.checks.Load())
	}
}

func TestEnvSetting(t *testing.T) {
	for value, want := range map[string][2]bool{
		"0": {false, true}, "false": {false, true}, "OFF": {false, true}, "no": {false, true},
		"1": {true, true}, "true": {true, true}, "on": {true, true}, "yes": {true, true},
		"": {false, false}, "maybe": {false, false},
	} {
		t.Setenv(AutoEnv, value)
		if on, set := EnvSetting(); [2]bool{on, set} != want {
			t.Errorf("%s=%q: on=%v set=%v, want %v", AutoEnv, value, on, set, want)
		}
	}
}

func TestWaitFollowsTheWallClock(t *testing.T) {
	// A real wait returns once the deadline passes, and at once when ctx ends.
	if err := (Auto{}).wait(context.Background(), time.Now().Add(-time.Second)); err != nil {
		t.Fatalf("a past deadline: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := (Auto{}).wait(ctx, time.Now().Add(time.Hour)); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled wait: %v", err)
	}
}

func readSchedule(t *testing.T, path string) schedule {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var st schedule
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	return st
}
