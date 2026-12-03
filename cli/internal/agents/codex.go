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
// daemon. The daemon keeps a thread's writer lock after its terminal client
// exits, so such a thread counts as open only while a Codex client runs in the
// thread's directory and the thread has been active since that client started.
// Threads held by a dedicated process (codex exec, a private app-server) are
// open for as long as that process runs.
func codexOpenThreads(ctx context.Context, env *Env, procs map[int]Process, candidates []Session) []Session {
	var clients []Process
	for _, p := range procs {
		if commandBase(p.Command) == "codex" && p.TTY != "" && !strings.Contains(p.Command, " app-server") {
			clients = append(clients, p)
		}
	}
	clientStart := map[string]time.Time{}
	if len(clients) > 0 {
		pids := make([]int, len(clients))
		for i, c := range clients {
			pids[i] = c.PID
		}
		cwds, _ := env.Cwds(ctx, pids)
		for _, c := range clients {
			dir := canonicalDir(cwds[c.PID])
			if t, ok := clientStart[dir]; dir != "" && (!ok || c.Start.Before(t)) {
				clientStart[dir] = c.Start
			}
		}
	}
	open := map[string]bool{}
	for _, s := range candidates {
		holder := procs[s.PID]
		if !strings.Contains(holder.Command, "--managed-daemon") {
			open[s.NativeID] = true
			continue
		}
		start, ok := clientStart[canonicalDir(s.Cwd)]
		if ok && s.Cwd != "" && !s.UpdatedAt.Before(start.Add(-5*time.Second)) {
			open[s.NativeID] = true
		}
	}
	var sessions []Session
	for _, s := range candidates {
		if s.Subagent {
			s.ParentID = MakeID(Codex, s.ParentNativeID)
		}
		if open[s.NativeID] || (s.Subagent && open[s.ParentNativeID]) {
			sessions = append(sessions, s)
		}
	}
	return sessions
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
// `context-drop start --name`, or one set later, as with Codex's /rename, is the user's.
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
