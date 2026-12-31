package harnesses

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"net"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	agents "contextdrop.dev/context-drop/mods/agents/api"
)

// Start installs the launch-specific adapter before starting the child. Call
// cleanup immediately after Wait, including on non-zero exits.
func (r Runner) Start(ctx context.Context, cmd *exec.Cmd, w agents.Work) (func(), error) {
	closeInbox, err := r.Attach(ctx, cmd, w)
	if err != nil {
		return nil, err
	}
	socket := envValue(cmd.Env, "CDROP_INBOX_SOCKET")
	var target consumer
	if socket != "" {
		switch w.Launch.Kind {
		case "codex":
			// A plain terminal must own its writer lock instead of sharing a
			// daemon. Preserve explicit native arguments, remote and cloud modes.
			if len(cmd.Args) == 1 {
				cmd.Args = append(cmd.Args, "--no-daemon")
			}
			if localCodex(cmd.Args[1:]) {
				target = &codexQueue{}
			}
		case "opencode":
			if id := openCodeSession(cmd, w.Launch); id != "" {
				target = openCodeInbox{id, slices.Contains(w.Launch.Args, "--standalone")}
			}
		}
	}
	if err := cmd.Start(); err != nil {
		closeInbox()
		return nil, err
	}
	if target == nil {
		return closeInbox, nil
	}
	watch, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); consume(watch, cmd, socket, target) }()
	return func() { cancel(); <-done; closeInbox() }, nil
}

func envValue(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if value, ok := strings.CutPrefix(env[i], key+"="); ok {
			return value
		}
	}
	return ""
}

type disposition int

const (
	uncertain disposition = iota // do not replay a possibly accepted message
	notReady                     // no submission occurred, or the harness explicitly refused it
	accepted
)

type consumer interface {
	deliver(context.Context, *exec.Cmd, string) disposition
}

func consume(ctx context.Context, cmd *exec.Cmd, socket string, target consumer) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !receive(ctx, cmd, socket, target) {
				return
			}
		}
	}
}

func receive(ctx context.Context, cmd *exec.Cmd, socket string, target consumer) bool {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return true
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	var msg envelope
	if json.NewDecoder(conn).Decode(&msg) != nil || msg.ID == "" {
		return true
	}
	switch target.deliver(ctx, cmd, msg.Text) {
	case notReady:
		return true
	case accepted:
		return json.NewEncoder(conn).Encode(map[string]string{"accepted": msg.ID}) == nil
	default:
		return false
	}
}

// Helpers use the same local installation, directory and session store as
// the child. They need neither the agent grant nor the private inbox socket.
func helper(ctx context.Context, child *exec.Cmd, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, child.Path, args...)
	cmd.Dir = child.Dir
	cmd.Env = slices.DeleteFunc(slices.Clone(child.Env), func(e string) bool { return strings.HasPrefix(strings.ToUpper(e), "CDROP_") })
	cmd.WaitDelay = 250 * time.Millisecond
	return cmd
}

func localCodex(args []string) bool {
	for _, arg := range args {
		if arg == "--" {
			break
		}
		key, _, _ := strings.Cut(arg, "=")
		switch key {
		case "--remote", "--cloud", "app-server", "exec-server", "queue", "agents":
			return false
		}
	}
	return true
}

type codexQueue struct{ thread string }

var threadLock = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}\.lock$`)

// Bind only to an unambiguous writer lock held by this exact PID. Never
// infer a session from cwd, timestamps, names, or a shared daemon.
func codexThread(ctx context.Context, cmd *exec.Cmd) string {
	home := envValue(cmd.Env, "CODEX_HOME")
	if home == "" {
		base := envValue(cmd.Env, "HOME")
		if base == "" {
			return ""
		}
		home = filepath.Join(base, ".codex")
	}
	if !filepath.IsAbs(home) {
		abs, err := filepath.Abs(filepath.Join(cmd.Dir, home))
		if err != nil {
			return ""
		}
		home = abs
	}
	locks, err := filepath.EvalSymlinks(filepath.Join(home, "thread-writer-locks"))
	if err != nil {
		return ""
	}
	out, err := exec.CommandContext(ctx, "lsof", "-nP", "-a", "-p", strconv.Itoa(cmd.Process.Pid), "-Fn").Output()
	if err != nil {
		return ""
	}
	return writerThread(locks, string(out))
}

func writerThread(dir, files string) string {
	var thread string
	for _, line := range strings.Split(files, "\n") {
		path, ok := strings.CutPrefix(line, "n")
		if !ok || filepath.Dir(path) != dir || !threadLock.MatchString(filepath.Base(path)) {
			continue
		}
		id := strings.TrimSuffix(filepath.Base(path), ".lock")
		if thread != "" && thread != id {
			return ""
		}
		thread = id
	}
	return thread
}

func (q *codexQueue) deliver(ctx context.Context, cmd *exec.Cmd, text string) disposition {
	id := codexThread(ctx, cmd)
	if id == "" {
		return notReady
	}
	if q.thread != "" && q.thread != id {
		return uncertain
	}
	q.thread = id
	out, err := helper(ctx, cmd, "queue", "--thread", id, "--message", text).CombinedOutput()
	if err == nil {
		return accepted
	}
	// A fresh TUI holds a lock before Codex persists its first turn.
	if bytes.Contains(out, []byte("no rollout found for thread id "+id)) {
		return notReady
	}
	return uncertain
}

// Create a fresh session only on plain interactive launches or native run
// invocations. Do not redirect resume, fork, server or other subcommands.
func openCodeSession(cmd *exec.Cmd, l agents.Launch) string {
	pos := 1
	if l.Prompt != "" {
		pos++
	} else if len(l.Args) > 0 && l.Args[0] == "run" {
		pos++
	} else if len(l.Args) > 0 && (len(l.Args) != 1 || l.Args[0] != "--standalone") {
		return ""
	}
	for _, arg := range l.Args {
		key, _, _ := strings.Cut(arg, "=")
		if strings.HasPrefix(key, "-s") || strings.HasPrefix(key, "-c") {
			return ""
		}
		switch key {
		case "--session", "-s", "--continue", "-c", "--fork", "--server", "--help", "-h", "--version", "-v", "--":
			return ""
		}
	}
	id := "ses_" + rand.Text()
	cmd.Args = slices.Insert(cmd.Args, pos, "--session", id)
	return id
}

type openCodeInbox struct {
	id         string
	standalone bool
}

func (s openCodeInbox) deliver(ctx context.Context, cmd *exec.Cmd, text string) disposition {
	args := []string{"api"}
	if s.standalone {
		args = append(args, "--standalone")
	}
	body, _ := json.Marshal(map[string]any{"text": text, "delivery": "steer", "resume": !s.standalone})
	args = append(args, "POST", "/api/session/"+s.id+"/prompt", "-d", string(body))
	data, err := helper(ctx, cmd, args...).Output()
	var result struct {
		Data struct{ ID, SessionID string }
	}
	if err == nil && json.Unmarshal(data, &result) == nil && result.Data.ID != "" && result.Data.SessionID == s.id {
		return accepted
	}
	if e, ok := err.(*exec.ExitError); ok && bytes.Contains(e.Stderr, []byte("SessionNotFoundError")) {
		return notReady
	}
	return uncertain
}
