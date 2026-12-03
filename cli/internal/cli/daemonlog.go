package cli

import (
	"bufio"
	"bytes"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

// A daemon that fails as it starts is started again by its service manager, every ten seconds on
// macOS, and fails the same way: the reason is only in its log. `daemon status`, and the commands that
// warn the daemon is down, read the last error from there.

// daemonLogLimit is how large daemon.log grows before the daemon, starting, moves it to daemon.log.1.
// A crash loop adds a line every ten seconds, so the lines from before it stay for days.
const daemonLogLimit = 1 << 20

// trimDaemonLog keeps the log launchd writes from growing without end: past daemonLogLimit, its lines
// move to daemon.log.1, replacing the one before. It runs only when stderr is that log. launchd holds
// the file open, so it is copied and emptied rather than renamed: this run's lines still land in it.
func trimDaemonLog(stderr *os.File) {
	if goos != "darwin" || stderr == nil {
		return
	}
	path, err := daemonLog()
	if err != nil {
		return
	}
	logInfo, err := os.Stat(path)
	if err != nil || logInfo.Size() <= daemonLogLimit {
		return
	}
	if errInfo, err := stderr.Stat(); err != nil || !os.SameFile(logInfo, errInfo) {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	if err := os.WriteFile(path+".1", data, 0o644); err != nil {
		return
	}
	_ = os.Truncate(path, 0)
}

// daemonError is the last error the daemon logged, and when the log last changed (zero when unknown).
type daemonError struct {
	Msg string
	At  time.Time
}

// lastDaemonError finds the last error in the daemon's log: launchd's file on macOS, the journal on
// Linux. ok is false when there is none.
func lastDaemonError() (e daemonError, ok bool) {
	var tail []byte
	if goos == "darwin" {
		path, err := daemonLog()
		if err != nil {
			return e, false
		}
		f, err := os.Open(path)
		if err != nil {
			return e, false
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return e, false
		}
		const window = 64 << 10
		if info.Size() > window {
			_, _ = f.Seek(info.Size()-window, io.SeekStart)
		}
		tail, _ = io.ReadAll(f)
		e.At = info.ModTime()
	} else {
		// Only what the daemon wrote to stdout and stderr: the unit's journal also has systemd's lines
		// about it (starting, failed, scheduled restart), which are not its error. _TRANSPORT is set by
		// the journal itself, so it is there even for a process that printed one line and exited.
		tail, _ = runCombined("journalctl", "--user", "-u", systemdUnit, "_TRANSPORT=stdout", "-n", "200", "--no-pager", "-o", "cat")
	}
	sc := bufio.NewScanner(bytes.NewReader(tail))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		if msg := logError(sc.Text()); msg != "" {
			e.Msg = msg
		}
	}
	return e, e.Msg != ""
}

// logError is the error a log line reports, or "". The daemon's own lines are slog's (time=... level=...):
// those report an error at level ERROR. Any other line is what main prints when the command fails, the
// bare error, like "unknown flag: --share".
func logError(line string) string {
	line = strings.TrimSpace(line)
	if line == "" {
		return ""
	}
	if !strings.HasPrefix(line, "time=") {
		return strings.TrimSpace(strings.TrimPrefix(line, "Error: "))
	}
	if !strings.Contains(line, "level=ERROR") {
		return ""
	}
	_, msg, ok := strings.Cut(line, " msg=")
	if !ok {
		return ""
	}
	if strings.HasPrefix(msg, `"`) {
		if q, err := strconv.QuotedPrefix(msg); err == nil {
			if s, err := strconv.Unquote(q); err == nil {
				return s
			}
		}
	}
	msg, _, _ = strings.Cut(msg, " ")
	return msg
}

// daemonErrorFix says what to do about an error the daemon stopped with, when it is a known one.
func daemonErrorFix(msg string) string {
	switch {
	case strings.Contains(msg, "unknown flag"), strings.Contains(msg, "unknown shorthand flag"), strings.Contains(msg, "invalid argument"):
		// The service was written by another version, with flags this one does not take.
		return "Run `context-drop setup` to write its service again."
	}
	return ""
}
