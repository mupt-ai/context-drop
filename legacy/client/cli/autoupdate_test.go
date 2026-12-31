package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/client/update"
	"contextdrop.dev/context-drop/legacy/shared/config"
)

func TestAutoUpdateIsOnUntilTheConfigOrTheEnvironmentSaysOff(t *testing.T) {
	useTempCLIConfig(t)
	t.Setenv(update.AutoEnv, "")
	if on, err := autoUpdateEnabled(); err != nil || !on {
		t.Fatalf("with no setting: %v, %v; want on", on, err)
	}
	if out, _, err := executeRoot(t, "update", "--auto", "off"); err != nil || out != "automatic updates are off\n" {
		t.Fatalf("update --auto off = %q, %v", out, err)
	}
	if cfg, err := config.LoadCLIConfigFile(); err != nil || !cfg.NoAutoUpdate {
		t.Fatalf("config after --auto off: %+v, %v", cfg, err)
	}
	if on, _ := autoUpdateEnabled(); on {
		t.Fatal("on after --auto off")
	}
	// The environment wins over the file, either way.
	t.Setenv(update.AutoEnv, "1")
	if on, _ := autoUpdateEnabled(); !on {
		t.Fatalf("%s=1 left it off", update.AutoEnv)
	}
	t.Setenv(update.AutoEnv, "")
	if out, _, err := executeRoot(t, "update", "--auto", "on"); err != nil || out != "automatic updates are on\n" {
		t.Fatalf("update --auto on = %q, %v", out, err)
	}
	t.Setenv(update.AutoEnv, "off")
	if on, _ := autoUpdateEnabled(); on {
		t.Fatalf("%s=off left it on", update.AutoEnv)
	}
	if _, errOut, err := executeRoot(t, "update", "--auto", "on"); err != nil || !strings.Contains(errOut, update.AutoEnv+"=off still overrides") {
		t.Fatalf("update --auto on under %s=off: stderr %q, %v", update.AutoEnv, errOut, err)
	}
	if _, _, err := executeRoot(t, "update", "--auto", "sometimes"); err == nil {
		t.Fatal("--auto sometimes was taken")
	}
	if _, _, err := executeRoot(t, "update", "--auto", "off", "--check"); err == nil {
		t.Fatal("--auto with --check was taken")
	}
}

func TestAnUnreadableConfigSkipsAutomaticUpdates(t *testing.T) {
	path := useTempCLIConfig(t)
	t.Setenv(update.AutoEnv, "")
	os.WriteFile(path, []byte("auto_update = [not toml"), 0o600)
	if on, err := autoUpdateEnabled(); on || err == nil {
		t.Fatalf("unreadable config: %v, %v; want off with the error", on, err)
	}
}

func TestTheServiceKeepsTheAutoUpdateSetting(t *testing.T) {
	f := newFakeMachine(t, "linux")
	t.Setenv(update.AutoEnv, "0")
	server, token := orgToJoin(t)
	if _, _, err := executeRoot(t, "join", "--server", server, "--name", "box", "--no-daemon", "--no-agents", token); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeRoot(t, "daemon", "install"); err != nil {
		t.Fatal(err)
	}
	if unit := f.read(t, ".config/systemd/user/context-drop.service"); !strings.Contains(unit, `Environment="`+update.AutoEnv+`=0"`) {
		t.Fatalf("the unit drops %s:\n%s", update.AutoEnv, unit)
	}
}

// script writes an executable shell script into dir.
func script(t *testing.T, dir, body string) string {
	t.Helper()
	path := filepath.Join(dir, "cdrop-new")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestVerifyReleaseRunsTheNewBinary(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	if err := verifyRelease(ctx, script(t, dir, `echo "cdrop v0.5.0 (abc1234, 2026-12-10T00:00:00Z)"`), "v0.5.0"); err != nil {
		t.Fatalf("a release that names itself: %v", err)
	}
	if err := verifyRelease(ctx, script(t, dir, `echo "cdrop v0.4.0 (abc1234, 2026-12-10T00:00:00Z)"`), "v0.5.0"); err == nil || !strings.Contains(err.Error(), "not cdrop v0.5.0") {
		t.Fatalf("a binary naming another release: %v", err)
	}
	if err := verifyRelease(ctx, script(t, dir, `exit 3`), "v0.5.0"); err == nil {
		t.Fatal("a binary that fails was taken")
	}
}

type fakeAuto struct {
	up update.Update
	ok bool
}

func (f fakeAuto) Run(context.Context) (update.Update, bool) { return f.up, f.ok }

func TestTheDaemonRestartsOntoAnUpdateBetweenCalls(t *testing.T) {
	oldPoll, oldLimit := quietPoll, quietLimit
	t.Cleanup(func() { quietPoll, quietLimit = oldPoll, oldLimit })
	quietPoll, quietLimit = time.Millisecond, time.Minute
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	run, restart := context.WithCancel(context.Background())
	defer restart()
	var answering atomic.Int64
	answering.Store(1)
	want := update.Update{From: "v0.4.0", To: "v0.5.0", Path: "/opt/bin/cdrop"}
	updated := watchForUpdate(run, restart, fakeAuto{up: want, ok: true}, &answering, log)
	time.Sleep(20 * time.Millisecond)
	if run.Err() != nil {
		t.Fatal("restarted while a call was being answered")
	}
	answering.Store(0)
	select {
	case <-run.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("did not restart once no call was being answered")
	}
	if got := <-updated; got != want {
		t.Fatalf("update = %+v", got)
	}

	// A call that never ends holds the restart back only for quietLimit.
	quietLimit = 10 * time.Millisecond
	run, restart = context.WithCancel(context.Background())
	defer restart()
	answering.Store(1)
	watchForUpdate(run, restart, fakeAuto{up: want, ok: true}, &answering, log)
	select {
	case <-run.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("waited past quietLimit")
	}

	// No update, no restart.
	run, restart = context.WithCancel(context.Background())
	defer restart()
	updated = watchForUpdate(run, restart, fakeAuto{}, &answering, log)
	time.Sleep(20 * time.Millisecond)
	select {
	case up := <-updated:
		t.Fatalf("sent %+v with no update", up)
	default:
	}
	if run.Err() != nil {
		t.Fatal("restarted with no update")
	}
}

func TestRestartIntoRunsTheNewBinaryWithTheDaemonsArguments(t *testing.T) {
	oldExec, oldArgs := execBinary, os.Args
	t.Cleanup(func() { execBinary, os.Args = oldExec, oldArgs })
	os.Args = []string{"/usr/local/bin/cdrop", "daemon", "--accept", "mine", "--allow-start", "org"}
	t.Setenv("CONTEXT_DROP_HOME", "/somewhere")
	var gotBin string
	var gotArgv, gotEnv []string
	execBinary = func(bin string, argv, env []string) error {
		gotBin, gotArgv, gotEnv = bin, argv, env
		return errors.New("exec format error")
	}
	var logged bytes.Buffer
	err := restartInto("/usr/local/bin/cdrop", slog.New(slog.NewTextHandler(&logged, nil)))
	if gotBin != "/usr/local/bin/cdrop" || strings.Join(gotArgv, " ") != "/usr/local/bin/cdrop daemon --accept mine --allow-start org" {
		t.Fatalf("ran %s %v", gotBin, gotArgv)
	}
	found := false
	for _, kv := range gotEnv {
		found = found || kv == "CONTEXT_DROP_HOME=/somewhere"
	}
	if !found {
		t.Fatal("the environment was not passed on")
	}
	// A failed exec ends the daemon with an error, so its service manager starts the new binary.
	if err == nil || !strings.Contains(err.Error(), "could not restart onto /usr/local/bin/cdrop") {
		t.Fatalf("err = %v", err)
	}
}

func TestUpdateCheckSaysWhyAutomaticUpdatesAreOff(t *testing.T) {
	useTempCLIConfig(t)
	t.Setenv(update.AutoEnv, "")
	old := version
	t.Cleanup(func() { version = old })
	version = "dev"
	if off := autoUpdateOff(filepath.Join(t.TempDir(), "cdrop")); !strings.Contains(off, "built from source") {
		t.Fatalf("autoUpdateOff = %q", off)
	}
	t.Setenv(update.AutoEnv, "0")
	if off := autoUpdateOff(filepath.Join(t.TempDir(), "cdrop")); !strings.Contains(off, update.AutoEnv) {
		t.Fatalf("autoUpdateOff = %q", off)
	}
}

// An update where this user cannot write (a root-owned /usr/local/bin) changes nothing and gives the
// installer command that does it as root.
func TestUpdateInAFolderItCannotWriteSaysHowToAsRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to any folder")
	}
	newFakeMachine(t, "linux")
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	bin := filepath.Join(dir, "cdrop")
	os.WriteFile(bin, []byte("OLD"), 0o755)
	os.Chmod(dir, 0o555)
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	selfExe = func() (string, error) { return bin, nil }
	_, _, err := executeRoot(t, "update", "--version", "v0.4.0")
	want := "curl -fsSL https://contextdrop.dev/install.sh | sudo env CONTEXT_DROP_INSTALL_DIR=" + dir + " CONTEXT_DROP_VERSION=v0.4.0 bash"
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") || !strings.HasSuffix(err.Error(), want) {
		t.Fatalf("err = %v, want it to end with %q", err, want)
	}
}
