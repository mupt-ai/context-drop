package agents

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Apps that run agents for a person without a terminal of their own: they
// start Claude Code through its SDK and Codex as an app-server, and show the
// conversation in their own window. The agent underneath is the ordinary one,
// with its usual files, so it is found, read, and messaged like any other.
const (
	AppConductor = "conductor"
	AppT3Code    = "t3-code"
)

// knownHosts are the host apps named wherever they appear among a session's
// ancestors, even past a terminal: T3 Code's server is often started from one
// (`npx t3`), and both apps have terminals of their own.
var knownHosts = map[string]bool{AppConductor: true, AppT3Code: true}

// hostApp names the app that runs the process pid, or "" for a process that
// belongs to a terminal. A known host counts anywhere among the ancestors.
// Any other macOS app counts only when no process between it and pid has a
// terminal, which is what tells an agent an editor started from one a person
// started in a terminal tab.
func hostApp(procs map[int]Process, pid int) string {
	inTerminal := false
	for seen := 0; pid > 1 && seen < 64; seen++ {
		p, ok := procs[pid]
		if !ok {
			break
		}
		inTerminal = inTerminal || p.TTY != ""
		if app := appOf(p.Command); app != "" && (knownHosts[app] || !inTerminal) {
			return app
		}
		pid = p.PPID
	}
	return ""
}

// appOf names the app a command line belongs to: the installed macOS app its
// executable is in ("/Applications/T3 Code (Beta).app/Contents/…" is
// "t3-code"), Conductor's own copies of the agents, or the T3 Code server.
// The Claude and Codex desktop apps are left to their providers, which know
// them from the session itself.
func appOf(command string) string {
	if strings.Contains(command, "/com.conductor.app/") {
		return AppConductor
	}
	if before, _, ok := strings.Cut(command, ".app/Contents/"); ok {
		name := before[strings.LastIndex(before, "/")+1:]
		if i := strings.Index(name, " ("); i > 0 {
			name = name[:i] // a release channel: "T3 Code (Beta)", "T3 Code (Nightly)"
		}
		app := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), " ", "-")
		switch {
		case knownHosts[app]:
			return app
		case app == "" || app == "claude" || app == "chatgpt" || app == "codex":
			return ""
		case strings.Contains(before, "/Applications/"):
			// Only an installed app: a framework's launcher (Homebrew's Python.app) is a bundle too.
			return app
		}
		return ""
	}
	// `npx t3` runs the server as its own executable, or as a script under node or bun.
	for i, word := range strings.Fields(command) {
		if i > 1 {
			break
		}
		if base := filepath.Base(word); base == "t3" || base == "t3code" {
			return AppT3Code
		}
	}
	return ""
}

// nameHosts fills in App for every session a host app runs.
func nameHosts(ctx context.Context, env *Env, sessions []Session) {
	if env.Processes == nil {
		return
	}
	procs, err := env.Procs(ctx)
	if err != nil {
		return
	}
	for i := range sessions {
		if s := &sessions[i]; s.App == "" && s.PID > 0 {
			s.App = hostApp(procs, s.PID)
		}
	}
}

// executable returns the path of the program pid runs, or "" when it cannot
// be read. Linux has it in /proc; on macOS ps prints it.
func (e *Env) executable(ctx context.Context, pid int) string {
	if pid <= 0 {
		return ""
	}
	path, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe")
	if err != nil {
		out, err := e.Run(ctx, nil, "ps", "-o", "comm=", "-p", strconv.Itoa(pid))
		if err != nil {
			return ""
		}
		path = strings.TrimSpace(string(out))
	}
	if !filepath.IsAbs(path) {
		return ""
	}
	if info, err := os.Stat(path); err != nil || info.IsDir() {
		return ""
	}
	return path
}
