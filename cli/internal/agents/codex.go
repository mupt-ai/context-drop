package agents

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// codexProvider treats a Codex thread as live while a Codex process holds its
// writer lock (~/.codex/thread-writer-locks/<thread>.lock) and delivers
// messages by steering the turn it is running (codex_steer.go), or with
// `codex queue`, which the thread picks up once it is idle.
type codexProvider struct{}

func (codexProvider) Kind() string { return Codex }

func (e *Env) codexHome() string {
	if v := e.Getenv("CODEX_HOME"); v != "" {
		return v
	}
	return e.path(".codex")
}

func (codexProvider) Discover(ctx context.Context, env *Env) ([]Session, error) {
	home := env.codexHome()
	locks, _ := filepath.Glob(filepath.Join(home, "thread-writer-locks", "*.lock"))
	if len(locks) == 0 {
		return nil, nil
	}
	held, err := env.OpenFiles(ctx, locks)
	if err != nil {
		return nil, err
	}
	names := codexThreadNames(home)
	type live struct {
		id  string
		pid int
	}
	var threads []live
	for _, lock := range locks {
		pids := held[lock]
		if len(pids) == 0 {
			// lsof may report the resolved path.
			if resolved, err := filepath.EvalSymlinks(lock); err == nil {
				pids = held[resolved]
			}
		}
		if len(pids) == 0 {
			continue
		}
		sort.Ints(pids)
		threads = append(threads, live{strings.TrimSuffix(filepath.Base(lock), ".lock"), pids[0]})
	}
	procs, _ := env.Procs(ctx)
	var candidates []Session
	for _, th := range threads {
		rollout := codexRolloutPath(home, th.id)
		s := Session{Agent: Codex, NativeID: th.id, PID: th.pid, Transcript: rollout, Delivery: "codex steer, else queue"}
		if proc, ok := procs[th.pid]; ok {
			s.StartedAt = proc.Start
			s.TTY = proc.TTY
			if codexDesktopProcess(proc.Command) {
				s.App = AppCodexDesktop
				s.Delivery = "codex queue"
			}
		}
		s.Name = names[th.id].name
		if rollout != "" {
			if meta, err := readFirstJSONLine(rollout); err == nil {
				payload := obj(meta, "payload")
				s.Cwd = str(payload, "cwd")
				if created := parseTime(str(payload, "timestamp")); !created.IsZero() {
					s.StartedAt = created // when the thread began, not when its process did
				}
				if parent := codexParent(payload); parent != "" {
					s.Subagent = true
					s.ParentNativeID = parent
					s.Name = firstNonEmpty(str(payload, "agent_nickname"), s.Name)
					s.Title = str(payload, "agent_role")
				}
			}
			s.Status, s.UpdatedAt = codexStatus(rollout)
			s.derivedName = names[th.id].derived(codexFirstAsked(rollout))
		} else {
			s.Status = StatusIdle // Codex writes the rollout with the first message
			s.derivedName = names[th.id].derived(time.Time{})
		}
		s.ID = MakeID(Codex, s.NativeID)
		candidates = append(candidates, s)
	}
	var noCwd []int
	for _, s := range candidates {
		if s.Cwd == "" && !strings.Contains(procs[s.PID].Command, "--managed-daemon") {
			noCwd = append(noCwd, s.PID)
		}
	}
	if len(noCwd) > 0 {
		cwds, _ := env.Cwds(ctx, noCwd)
		for i := range candidates {
			if candidates[i].Cwd == "" {
				candidates[i].Cwd = cwds[candidates[i].PID]
			}
		}
	}
	return codexOpenThreads(ctx, env, procs, candidates), nil
}

// codexOpenThreads drops threads that are only loaded in the shared app-server
// daemon, and attributes open managed-daemon threads to their interactive Codex
// TUI client when that client can be identified unambiguously.
//
// The shared daemon keeps a thread's writer lock after its terminal client
// exits, so a daemon-held thread counts as open only when a live Codex TUI
// client explicitly names it (`codex resume <id>`), or when a Codex TUI client
// runs in the thread's directory and the thread has been active (rollout or TUI
// reference file modified) since that client started. Attributing the thread to
// its TUI client lets mux location, `context-drop codex`, and `stop` target the
// terminal running that thread rather than the shared daemon, while daemonPID
// keeps `self` resolution working for commands the daemon executes.
//
// Threads held by a dedicated process (codex exec, a private app-server) are
// open for as long as that process runs.
func codexOpenThreads(ctx context.Context, env *Env, procs map[int]Process, candidates []Session) []Session {
	type codexClient struct {
		proc       Process
		dir        string
		cdArg      string
		resumed    string
		resumedOne bool // true when no extra positional token followed resumed
	}
	var clients []codexClient
	for _, p := range procs {
		if p.TTY == "" {
			continue
		}
		ok, resumed, resumedOne, cdDir := codexTUIClient(p.Command)
		if !ok {
			continue
		}
		c := codexClient{proc: p, cdArg: cdDir, resumed: resumed, resumedOne: resumedOne}
		if filepath.IsAbs(cdDir) && isDirPath(cdDir) {
			c.dir = canonicalDir(cdDir)
		}
		clients = append(clients, c)
	}
	// Deterministic order: newest start first, then highest PID, so if two clients
	// ever name the same thread, the most recently opened one wins.
	sort.Slice(clients, func(i, j int) bool {
		if !clients[i].proc.Start.Equal(clients[j].proc.Start) {
			return clients[i].proc.Start.After(clients[j].proc.Start)
		}
		return clients[i].proc.PID > clients[j].proc.PID
	})
	var needCwd []int
	for _, c := range clients {
		if c.dir == "" {
			needCwd = append(needCwd, c.proc.PID)
		}
	}
	if len(needCwd) > 0 {
		cwds, _ := env.Cwds(ctx, needCwd)
		for i := range clients {
			if clients[i].dir == "" {
				cwd := cwds[clients[i].proc.PID]
				if clients[i].cdArg != "" && !filepath.IsAbs(clients[i].cdArg) && cwd != "" {
					if joined := filepath.Join(cwd, clients[i].cdArg); isDirPath(joined) {
						cwd = joined
					}
				}
				clients[i].dir = canonicalDir(cwd)
			}
		}
	}

	home := env.codexHome()
	isManaged := make([]bool, len(candidates))
	refTimes := make([]time.Time, len(candidates))
	for i, s := range candidates {
		holder := procs[s.PID]
		isManaged[i] = strings.Contains(holder.Command, "--managed-daemon")
		if isManaged[i] {
			refTimes[i] = modTime(filepath.Join(home, "tui-thread-reference-capabilities", s.NativeID))
		}
	}
	// activeSince reports whether managed candidate i was active after client c
	// started. A reference file touched right after a daemon restart (within 30s
	// of the daemon starting) does not count as activity for an older client that
	// predates the restart, so restarting the daemon does not resurrect dormant
	// threads.
	activeSince := func(i int, c Process) bool {
		cutoff := c.Start.Add(-5 * time.Second)
		if !candidates[i].UpdatedAt.Before(cutoff) {
			return true
		}
		ref := refTimes[i]
		if ref.IsZero() || ref.Before(cutoff) {
			return false
		}
		holderStart := procs[candidates[i].PID].Start
		if !holderStart.IsZero() && c.Start.Before(holderStart.Add(-5*time.Second)) && !ref.After(holderStart.Add(30*time.Second)) {
			return false
		}
		return true
	}

	// Pass 1: clients that explicitly name a thread (`codex resume <id-or-name>`).
	// Match native IDs first; match unique thread names only when no extra
	// positional tokens followed (so space-split quoted names cannot match a
	// different thread named after the first word).
	byNative := map[string]int{}
	nameCount := map[string]int{}
	byName := map[string]int{}
	for i, s := range candidates {
		if !isManaged[i] || s.Subagent {
			continue
		}
		byNative[s.NativeID] = i
		if s.Name != "" {
			key := strings.ToLower(s.Name)
			nameCount[key]++
			byName[key] = i
		}
	}
	open := map[string]bool{}
	assigned := map[int]Process{} // candidate index -> TUI client
	claimed := map[int]bool{}     // client PID -> claimed by an explicit resume or 1-to-1 match
	for _, c := range clients {
		if c.resumed == "" {
			continue
		}
		// A client that names a thread is that thread's, whether or not it is found here: it is never
		// paired with another thread in its directory below.
		claimed[c.proc.PID] = true
		idx, ok := byNative[c.resumed]
		if !ok && c.resumedOne {
			key := strings.ToLower(c.resumed)
			if nameCount[key] == 1 {
				idx, ok = byName[key]
			}
		}
		if !ok {
			continue
		}
		if _, already := assigned[idx]; already {
			continue
		}
		open[candidates[idx].NativeID] = true
		assigned[idx] = c.proc
	}

	// Pass 2: remaining managed-daemon threads match clients in the same directory.
	clientsByDir := map[string][]codexClient{}
	for _, c := range clients {
		if c.dir == "" {
			continue
		}
		clientsByDir[c.dir] = append(clientsByDir[c.dir], c)
	}
	unmatchedByDir := map[string][]int{}
	for i, s := range candidates {
		if !isManaged[i] {
			open[s.NativeID] = true
			continue
		}
		if s.Subagent {
			continue
		}
		if open[s.NativeID] {
			continue
		}
		dir := canonicalDir(s.Cwd)
		if dir == "" {
			continue
		}
		for _, c := range clientsByDir[dir] {
			if activeSince(i, c.proc) {
				open[s.NativeID] = true
				unmatchedByDir[dir] = append(unmatchedByDir[dir], i)
				break
			}
		}
	}

	// Attribute remaining open managed-daemon threads to a TUI client only when
	// the pairing is 1-to-1 (exactly one unclaimed client matches the thread AND
	// that client matches only that one unassigned thread). Multiple open threads
	// eligible for a single surviving client stay on the shared daemon PID so a
	// recently closed private thread in the same directory is never attributed to
	// (or shared/stopped through) an unrelated surviving client.
	for dir, indices := range unmatchedByDir {
		dirClients := clientsByDir[dir]
		for {
			var unclaimed []codexClient
			for _, c := range dirClients {
				if !claimed[c.proc.PID] {
					unclaimed = append(unclaimed, c)
				}
			}
			if len(unclaimed) == 0 {
				break
			}
			threadClients := map[int][]Process{}
			clientThreads := map[int][]int{}
			for _, idx := range indices {
				if _, ok := assigned[idx]; ok {
					continue
				}
				for _, c := range unclaimed {
					if activeSince(idx, c.proc) {
						threadClients[idx] = append(threadClients[idx], c.proc)
						clientThreads[c.proc.PID] = append(clientThreads[c.proc.PID], idx)
					}
				}
			}
			progressed := false
			for _, idx := range indices {
				cs := threadClients[idx]
				if len(cs) == 1 && len(clientThreads[cs[0].PID]) == 1 {
					assigned[idx] = cs[0]
					claimed[cs[0].PID] = true
					progressed = true
				}
			}
			if !progressed {
				break
			}
		}
	}

	// Apply client PIDs to top-level threads, and propagate open status and
	// client attribution transitively through nested subagents.
	parentClient := map[string]Process{}
	for i := range candidates {
		if !isManaged[i] || candidates[i].Subagent {
			continue
		}
		if c, ok := assigned[i]; ok {
			candidates[i].daemonPID = candidates[i].PID
			candidates[i].PID = c.PID
			candidates[i].TTY = c.TTY
			parentClient[candidates[i].NativeID] = c
		}
	}
	for {
		progressed := false
		for _, s := range candidates {
			if !s.Subagent || open[s.NativeID] || !open[s.ParentNativeID] {
				continue
			}
			open[s.NativeID] = true
			if c, ok := parentClient[s.ParentNativeID]; ok {
				parentClient[s.NativeID] = c
			}
			progressed = true
		}
		if !progressed {
			break
		}
	}
	var sessions []Session
	for _, s := range candidates {
		if s.Subagent {
			s.ParentID = MakeID(Codex, s.ParentNativeID)
			if c, ok := parentClient[s.ParentNativeID]; ok {
				s.daemonPID = s.PID
				s.PID = c.PID
				s.TTY = c.TTY
			}
		}
		if open[s.NativeID] {
			sessions = append(sessions, s)
		}
	}
	return sessions
}

func isDirPath(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// codexNonTUISubcommands are Codex CLI subcommands that do not run an
// interactive TUI attached to the shared managed daemon.
var codexNonTUISubcommands = map[string]bool{
	"app-server": true, "exec": true, "e": true, "review": true, "login": true, "logout": true,
	"mcp": true, "plugin": true, "remote-control": true, "app": true, "completion": true,
	"update": true, "doctor": true, "sandbox": true, "debug": true, "apply": true, "a": true,
	"queue": true, "archive": true, "delete": true, "migrate-rollouts": true,
	"migrate-nfs-db": true, "unarchive": true, "cloud": true, "exec-server": true,
	"features": true, "help": true,
}

// codexValueFlags are Codex CLI options that consume the following argument.
var codexValueFlags = map[string]bool{
	"-c": true, "--config": true, "--enable": true, "--disable": true,
	"--remote": true, "--remote-auth-token-env": true,
	"-i": true, "--image": true, "-m": true, "--model": true,
	"--local-provider": true, "-p": true, "--profile": true,
	"-s": true, "--sandbox": true, "-C": true, "--cd": true,
	"--add-dir": true, "-a": true, "--ask-for-approval": true,
}

// codexTUIClient reports whether command is an interactive Codex TUI client
// attached to the local managed daemon, returning any explicit session ID or
// name passed to `codex resume`, whether that token was the sole positional
// argument after `resume`, and any `-C`/`--cd` working directory override.
func codexTUIClient(command string) (ok bool, resumed string, resumedOne bool, cdDir string) {
	fields := strings.Fields(command)
	if len(fields) == 0 || filepath.Base(fields[0]) != "codex" {
		return false, "", false, ""
	}
	inResume := false
	resumePos := 0
	for i := 1; i < len(fields); i++ {
		tok := fields[i]
		if tok == "--" {
			if inResume {
				for j := i + 1; j < len(fields); j++ {
					if resumed == "" {
						resumed = fields[j]
					}
					resumePos++
				}
			}
			break
		}
		if strings.HasPrefix(tok, "-") {
			if tok == "--no-daemon" || tok == "--remote" || strings.HasPrefix(tok, "--remote=") {
				return false, "", false, ""
			}
			if strings.HasPrefix(tok, "-C=") {
				cdDir = strings.TrimPrefix(tok, "-C=")
				continue
			}
			if strings.HasPrefix(tok, "-C") && len(tok) > 2 {
				cdDir = tok[2:]
				continue
			}
			if strings.HasPrefix(tok, "--cd=") {
				cdDir = strings.TrimPrefix(tok, "--cd=")
				continue
			}
			if strings.Contains(tok, "=") {
				continue
			}
			if codexValueFlags[tok] {
				if (tok == "-C" || tok == "--cd") && i+1 < len(fields) {
					cdDir = fields[i+1]
				}
				i++
			}
			continue
		}
		if !inResume {
			if codexNonTUISubcommands[tok] {
				return false, "", false, ""
			}
			if tok == "resume" {
				inResume = true
				continue
			}
			// Interactive prompt or another interactive subcommand (fork, agents);
			// continue scanning only for --no-daemon/--remote/-C before returning.
			// A directory flag after them still picks the session's directory.
			for j := i + 1; j < len(fields); j++ {
				f := fields[j]
				if f == "--" {
					break
				}
				if f == "--no-daemon" || f == "--remote" || strings.HasPrefix(f, "--remote=") {
					return false, "", false, ""
				}
				switch {
				case strings.HasPrefix(f, "-C="):
					cdDir = strings.TrimPrefix(f, "-C=")
				case strings.HasPrefix(f, "--cd="):
					cdDir = strings.TrimPrefix(f, "--cd=")
				case (f == "-C" || f == "--cd") && j+1 < len(fields):
					cdDir = fields[j+1]
					j++
				case strings.HasPrefix(f, "-C") && len(f) > 2:
					cdDir = f[2:]
				}
			}
			return true, "", false, cdDir
		}
		if resumed == "" {
			resumed = tok
		}
		resumePos++
	}
	return true, resumed, resumePos == 1, cdDir
}

func codexParent(payload map[string]any) string {
	if p := str(payload, "parent_thread_id"); p != "" {
		return p
	}
	return str(payload, "source", "subagent", "thread_spawn", "parent_thread_id")
}

func codexRolloutPath(home, id string) string {
	for _, pattern := range []string{
		filepath.Join(home, "sessions", "*", "*", "*", "rollout-*"+id+".jsonl"),
		filepath.Join(home, "sessions", "rollout-*"+id+".jsonl"),
	} {
		matches, _ := filepath.Glob(pattern)
		if len(matches) > 0 {
			sort.Strings(matches)
			return matches[len(matches)-1]
		}
	}
	return ""
}

// codexName is a thread's name, as Codex records it in session_index.jsonl: once for each time it is
// named.
type codexName struct {
	name string
	// set and last are when it was first and last named, leaving out codexPlaceholder.
	set, last time.Time
}

// codexPlaceholder is the name codexNewThread gives a thread started with no name, until Codex names it.
const codexPlaceholder = "New thread"

// codexRetitle is how long after Codex names a thread its first prompt it may give it a title of its own.
const codexRetitle = 2 * time.Minute

// derived reports whether Codex made a thread's name up, rather than its user giving it one. When the
// user first asks a thread something, Codex names it the prompt, cut short, or a title of its own, or
// one and then the other ("hello", then "Greet the user"), within moments. asked is when the user
// first asked it something, zero before they have. A name set before then, such as one given with
// `cdrop start --name`, or one set later, as with Codex's /rename, is the user's.
func (n codexName) derived(asked time.Time) bool {
	if n.name == "" || n.name == codexPlaceholder {
		return true
	}
	return !asked.IsZero() && !n.set.Before(asked.Add(-codexClockSkew)) && n.last.Before(asked.Add(codexRetitle))
}

// codexClockSkew allows for the transcript and the name index being stamped at slightly different times.
const codexClockSkew = 5 * time.Second

// codexThreadNames reads the thread names Codex records in session_index.jsonl.
func codexThreadNames(home string) map[string]codexName {
	names := map[string]codexName{}
	f, err := os.Open(filepath.Join(home, "session_index.jsonl"))
	if err != nil {
		return names
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for scanner.Scan() {
		var row struct {
			ID      string `json:"id"`
			Name    string `json:"thread_name"`
			Updated string `json:"updated_at"`
		}
		if json.Unmarshal(scanner.Bytes(), &row) != nil || row.ID == "" || row.Name == "" {
			continue
		}
		at := parseTime(row.Updated)
		n := names[row.ID]
		if n.set.IsZero() && row.Name != codexPlaceholder {
			n.set = at
		}
		n.name, n.last = row.Name, at
		names[row.ID] = n
	}
	return names
}

// codexAskedAt is when each thread's user first asked it something, by rollout; it never changes.
var codexAskedAt sync.Map

// codexFirstAsked is when a thread's user first asked it something, or zero before they have.
func codexFirstAsked(rollout string) time.Time {
	if v, ok := codexAskedAt.Load(rollout); ok {
		return v.(time.Time)
	}
	f, err := os.Open(rollout)
	if err != nil {
		return time.Time{}
	}
	defer f.Close()
	scanner := bufio.NewScanner(io.LimitReader(f, 4<<20))
	scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for scanner.Scan() {
		var row map[string]any
		if json.Unmarshal(scanner.Bytes(), &row) != nil || str(row, "type") != "response_item" {
			continue
		}
		payload := obj(row, "payload")
		if str(payload, "type") != "message" || str(payload, "role") != "user" {
			continue
		}
		if text := blockText(payload["content"], "input_text", "text"); !codexInjected(text) && strings.TrimSpace(text) != "" {
			at := parseTime(str(row, "timestamp"))
			codexAskedAt.Store(rollout, at)
			return at
		}
	}
	return time.Time{}
}

func codexStatus(rollout string) (string, time.Time) {
	rows, err := readJSONLTail(rollout, 2<<20)
	updated := modTime(rollout)
	if err != nil {
		return StatusUnknown, updated
	}
	status := StatusIdle
	for _, row := range rows {
		if str(row, "type") != "event_msg" {
			continue
		}
		switch str(row, "payload", "type") {
		case "task_started", "turn_started":
			status = StatusWorking
		case "task_complete", "turn_complete", "turn_aborted", "task_aborted":
			status = StatusIdle
		case "exec_approval_request", "apply_patch_approval_request", "request_user_input":
			status = StatusBlocked
		}
	}
	return status, updated
}

func (codexProvider) Transcript(_ context.Context, _ *Env, s Session) ([]Message, error) {
	if s.Transcript == "" {
		return nil, nil // nothing has been written yet
	}
	rows, err := readJSONLTail(s.Transcript, tailBytes)
	if err != nil {
		return nil, err
	}
	var msgs []Message
	pending := map[string]int{}
	for _, row := range rows {
		if str(row, "type") != "response_item" {
			continue
		}
		payload := obj(row, "payload")
		t := parseTime(str(row, "timestamp"))
		switch str(payload, "type") {
		case "message":
			role := str(payload, "role")
			text := blockText(payload["content"], "input_text", "output_text", "text")
			if role == "user" && codexInjected(text) {
				continue
			}
			if role == "user" || role == "assistant" {
				msgs = appendMessage(msgs, role, text, t)
			}
		case "function_call":
			msgs = appendTool(msgs, pending, str(payload, "call_id"), newTool(str(payload, "name"), payload["arguments"]), t)
		case "custom_tool_call":
			msgs = appendTool(msgs, pending, str(payload, "call_id"), newTool(str(payload, "name"), payload["input"]), t)
		case "web_search_call":
			msgs = appendTool(msgs, pending, "", newTool("web_search", obj(payload, "action")), t)
		case "function_call_output", "custom_tool_call_output":
			output, failed := codexOutput(payload["output"])
			attachResult(msgs, pending, str(payload, "call_id"), output, failed)
		}
	}
	return msgs, nil
}

// codexOutput reads a tool's output. A command's output opens with a header ("Process exited with
// code 1", "Exit code: 0") before "Output:".
func codexOutput(v any) (string, bool) {
	out, ok := v.(string)
	if !ok {
		return blockText(v, "input_text", "output_text", "text"), false
	}
	head, body, ok := strings.Cut(out, "Output:\n")
	if !ok {
		return out, false
	}
	failed := false
	for _, line := range strings.Split(head, "\n") {
		code, exited := strings.CutPrefix(line, "Process exited with code ")
		if !exited {
			code, exited = strings.CutPrefix(line, "Exit code: ")
		}
		if exited && strings.TrimSpace(code) != "0" {
			failed = true
		}
		if strings.HasPrefix(line, "Process running with session ID") {
			body = "(still running) " + body
		}
	}
	return body, failed
}

// codexInjected reports context Codex adds as user messages.
func codexInjected(text string) bool {
	t := strings.TrimSpace(text)
	for _, prefix := range []string{"# AGENTS.md", "<environment_context>", "<user_instructions>", "<permissions", "<INSTRUCTIONS>", "<turn_aborted>", "<codex_internal_context"} {
		if strings.HasPrefix(t, prefix) {
			return true
		}
	}
	return false
}

func (codexProvider) Send(ctx context.Context, env *Env, s Session, text string, _ SendOptions) error {
	args := []string{"queue", "--thread", s.NativeID, "--message", text}
	var extraEnv []string
	var remote, token string
	// A thread of the shared managed daemon, attributed to its interactive client, is queued through
	// that daemon: the client's command line is not an app-server's.
	if s.daemonPID == 0 {
		if procs, err := env.Procs(ctx); err == nil {
			var tokenFile string
			if remote, tokenFile = codexRemote(procs[s.PID].Command); remote != "" {
				// The thread lives in a private app-server rather than the shared daemon.
				args = append(args, "--remote", remote)
				if tokenFile != "" {
					raw, err := os.ReadFile(tokenFile)
					if err != nil {
						return fmt.Errorf("read Codex app-server token: %w", err)
					}
					token = strings.TrimSpace(string(raw))
					args = append(args, "--remote-auth-token-env", codexTokenEnv)
					extraEnv = append(extraEnv, codexTokenEnv+"="+token)
				}
			}
		}
	}
	bin := env.codexBin(ctx, s)
	// A busy thread takes the message into its running turn; `codex queue`
	// would hold it until that turn ends and then spend a turn on it. The
	// desktop app's server is private to it, so its threads are only queued.
	if s.App != AppCodexDesktop {
		if steered, err := codexSteer(ctx, env, bin, remote, token, s.NativeID, text); steered || err != nil {
			return err
		}
	}
	if _, err := env.runEnv(ctx, extraEnv, nil, bin, args...); err != nil {
		return err
	}
	if s.App == AppCodexDesktop {
		// The desktop app's server is private to it; this link asks the app to
		// pick up the queued message without bringing a window forward.
		if err := openURL(ctx, env, "codex://threads/wake/"+s.NativeID, true); err != nil {
			return fmt.Errorf("queued, but waking the Codex desktop app failed: %w", err)
		}
	}
	return nil
}

const codexTokenEnv = "CONTEXT_DROP_CODEX_REMOTE_TOKEN"

// codexBin is the codex that queues a message for s: the one on PATH, or,
// on a machine with none, the one running the thread. An app that hosts
// Codex (Conductor, T3 Code with its own binary) brings a copy that is on
// nobody's PATH, and so does the Codex desktop app, whose copy also serves a
// thread of its that nothing runs yet.
func (e *Env) codexBin(ctx context.Context, s Session) string {
	if bin, ok := e.agentBin(ctx, Codex, s); ok || s.App != AppCodexDesktop {
		return bin
	}
	for _, own := range codexDesktopBins {
		if info, err := os.Stat(own); err == nil && !info.IsDir() {
			return own
		}
	}
	return e.Bin(Codex)
}

// codexDesktopBins are where the Codex desktop app keeps its own codex.
var codexDesktopBins = []string{
	"/Applications/ChatGPT.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex",
	"/Applications/Codex.app/Contents/Resources/codex",
}

// codexNewThread makes a Codex thread in dir that has no turns yet, and
// returns its ID. An app-server of our own starts it and names it, because
// Codex saves a thread only once it has a turn or a name, and exits. The
// thread is then on disk for whichever Codex is next asked for it.
func codexNewThread(ctx context.Context, env *Env, bin, dir, name string) (string, error) {
	if env.Converse == nil {
		return "", fmt.Errorf("cannot run a Codex app-server here")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	server, err := env.Converse(ctx, bin, "app-server")
	if err != nil {
		return "", err
	}
	defer server.Close()
	rpc := &codexRPC{server: server}
	if err := rpc.initialize(); err != nil {
		return "", err
	}
	started, err := rpc.call("thread/start", map[string]any{"cwd": dir})
	if err != nil {
		return "", err
	}
	id := str(started, "thread", "id")
	if id == "" {
		return "", fmt.Errorf("codex app-server started a thread but did not say which")
	}
	if _, err := rpc.call("thread/name/set", map[string]any{"threadId": id, "name": firstNonEmpty(name, codexPlaceholder)}); err != nil {
		return "", err
	}
	if err := server.Close(); err != nil {
		return "", err
	}
	if codexRolloutPath(env.codexHome(), id) == "" {
		return "", fmt.Errorf("codex did not save thread %s", id)
	}
	return id, nil
}

// codexRemote extracts the websocket address and token file of a private
// `codex app-server --listen ws://...` process.
func codexRemote(command string) (remote, tokenFile string) {
	if strings.Contains(command, "--managed-daemon") || !strings.Contains(command, "app-server") {
		return "", ""
	}
	f := strings.Fields(command)
	for i := 0; i < len(f)-1; i++ {
		switch f[i] {
		case "--listen":
			if strings.HasPrefix(f[i+1], "ws://") || strings.HasPrefix(f[i+1], "wss://") || strings.HasPrefix(f[i+1], "unix://") {
				remote = f[i+1]
			}
		case "--ws-token-file":
			tokenFile = f[i+1]
		}
	}
	return remote, tokenFile
}
