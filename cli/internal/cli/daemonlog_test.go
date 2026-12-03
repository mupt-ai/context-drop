package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stoppedService is a Mac whose daemon service is written but not running, with log as its log.
func stoppedService(t *testing.T, log string) string {
	t.Helper()
	f := newFakeMachine(t, "darwin")
	runCombined = func(name string, args ...string) ([]byte, error) {
		return nil, errors.New("not loaded")
	}
	path, _ := servicePath()
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, launchdPlist([]string{"/opt/bin/context-drop", "daemon", "--share", "/x"}, nil, ""), 0o644)
	logPath := filepath.Join(f.home, ".context-drop", "daemon.log")
	os.MkdirAll(filepath.Dir(logPath), 0o755)
	os.WriteFile(logPath, []byte(log), 0o644)
	return logPath
}

func TestDaemonStatusSaysWhyTheDaemonStopped(t *testing.T) {
	stoppedService(t, "time=x level=INFO msg=starting\nunknown flag: --share\nunknown flag: --share\n")
	out, _, err := executeRoot(t, "daemon", "status")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"installed but not running", "It last stopped with: unknown flag: --share", "daemon.log, just now", "Run `context-drop setup`"} {
		if !strings.Contains(out, want) {
			t.Errorf("status says %q, want %q in it", out, want)
		}
	}
}

func TestDaemonStatusShowsAnUnknownErrorWithoutAFix(t *testing.T) {
	stoppedService(t, `time=x level=ERROR msg="the org no longer accepts this machine" org=dari`+"\n")
	out, _, _ := executeRoot(t, "daemon", "status")
	if !strings.Contains(out, "It last stopped with: the org no longer accepts this machine\n") || strings.Contains(out, "Run `") {
		t.Errorf("status says %q", out)
	}
}

func TestDaemonStatusWithACleanLogSaysNoMore(t *testing.T) {
	stoppedService(t, "time=x level=INFO msg=starting\n")
	out, _, _ := executeRoot(t, "daemon", "status")
	if strings.Contains(out, "last stopped") {
		t.Errorf("status says %q", out)
	}
}

func TestTheShareWarningSaysWhyTheDaemonStopped(t *testing.T) {
	stoppedService(t, "unknown flag: --share\n")
	var b strings.Builder
	cmd := newShareCommand()
	cmd.SetErr(&b)
	warnDaemon(cmd, true)
	if !strings.Contains(b.String(), "not running (unknown flag: --share)") {
		t.Errorf("warning is %q", b.String())
	}
}

func TestTheDaemonMovesALargeLogAside(t *testing.T) {
	logPath := stoppedService(t, strings.Repeat("x", daemonLogLimit)+"\nError: last\n")
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	trimDaemonLog(f)
	if info, _ := os.Stat(logPath); info.Size() != 0 {
		t.Errorf("daemon.log is %d bytes after the trim", info.Size())
	}
	old, _ := os.ReadFile(logPath + ".1")
	if !strings.HasSuffix(string(old), "Error: last\n") {
		t.Errorf("daemon.log.1 does not hold the old lines")
	}
	// This run's lines go on landing in daemon.log, from its start.
	f.WriteString("Error: new\n")
	if now, _ := os.ReadFile(logPath); string(now) != "Error: new\n" {
		t.Errorf("daemon.log is %q", now)
	}
}

func TestTheDaemonLeavesASmallLogAndOtherStderrAlone(t *testing.T) {
	logPath := stoppedService(t, strings.Repeat("x", daemonLogLimit+1))
	other, _ := os.Create(filepath.Join(t.TempDir(), "other"))
	defer other.Close()
	trimDaemonLog(other)
	if info, _ := os.Stat(logPath); info.Size() != daemonLogLimit+1 {
		t.Error("trimmed a log that is not the daemon's stderr")
	}
	os.WriteFile(logPath, []byte("small\n"), 0o644)
	f, _ := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0)
	defer f.Close()
	trimDaemonLog(f)
	if _, err := os.Stat(logPath + ".1"); err == nil {
		t.Error("moved aside a log under the limit")
	}
}

func TestTheDaemonMovesALargeLogAsideWhenAFlagIsBad(t *testing.T) {
	logPath := stoppedService(t, strings.Repeat("x", daemonLogLimit)+"\nunknown flag: --share\n")
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	old := os.Stderr
	os.Stderr = f
	defer func() { os.Stderr = old }()
	_, _, err = executeRoot(t, "daemon", "--no-such-flag")
	if err == nil {
		t.Fatal("a bad flag was accepted")
	}
	if info, _ := os.Stat(logPath); info.Size() != 0 {
		t.Errorf("daemon.log is %d bytes after a start that failed on its flag", info.Size())
	}
	if _, err := os.Stat(logPath + ".1"); err != nil {
		t.Error("the old lines were not kept")
	}
}

func TestOnLinuxTheErrorIsReadFromWhatTheDaemonPrintedInTheJournal(t *testing.T) {
	newFakeMachine(t, "linux")
	var got string
	runCombined = func(name string, args ...string) ([]byte, error) {
		got = strings.Join(args, " ")
		return []byte("unknown flag: --share\n"), nil
	}
	e, ok := lastDaemonError()
	if !ok || e.Msg != "unknown flag: --share" {
		t.Errorf("last error is %q, %v", e.Msg, ok)
	}
	if !strings.Contains(got, "_TRANSPORT=stdout") {
		t.Errorf("journalctl ran with %q: it would return systemd's lines about the unit too", got)
	}
}
