package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/api/orgserver"
	"contextdrop.dev/context-drop/internal/pool"
)

// coordHost stages two Pi sessions without the extension, both in one git
// worktree and each in a tmux pane: a (pid 42, pane %1) and b (pid 43, pane
// %2). This command runs as pid 500 in a shell under a, so a is "self".
type coordHost struct {
	repo     string
	a, b     string // session IDs
	mu       sync.Mutex
	procs    map[int]agents.Process
	polls    int
	onPoll   func(n int, procs map[int]agents.Process) error
	commands []string
	signals  []string
}

func newCoordHost(t *testing.T) *coordHost {
	t.Helper()
	home := t.TempDir()
	t.Setenv("CONTEXT_DROP_HOME", filepath.Join(home, ".context-drop"))
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 11, 11, 9, 0, 0, 0, time.Local)
	h := &coordHost{
		repo: repo,
		a:    agents.MakeID(agents.Pi, fmt.Sprintf("pid-42-%d", start.Unix())),
		b:    agents.MakeID(agents.Pi, fmt.Sprintf("pid-43-%d", start.Unix())),
		procs: map[int]agents.Process{
			42:  {PID: 42, PPID: 1, TTY: "/dev/ttys001", Command: "pi", Start: start},
			43:  {PID: 43, PPID: 1, TTY: "/dev/ttys002", Command: "pi", Start: start},
			41:  {PID: 41, PPID: 42, Command: "zsh"},
			500: {PID: 500, PPID: 41, Command: "cdrop"},
		},
	}
	oldEnv, oldProviders, oldSelf := newEnv, allProviders, selfPID
	t.Cleanup(func() { newEnv, allProviders, selfPID = oldEnv, oldProviders, oldSelf })
	allProviders = func() []agents.Provider { return agents.Providers() }
	selfPID = func() int { return 500 }
	newEnv = func() (*agents.Env, error) {
		return &agents.Env{
			Home: home,
			Run: func(_ context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
				cmd := strings.Join(append([]string{name}, args...), " ")
				if len(stdin) > 0 {
					cmd += " <<< " + string(stdin)
				}
				h.mu.Lock()
				h.commands = append(h.commands, cmd)
				h.mu.Unlock()
				switch {
				case strings.HasPrefix(cmd, "tmux list-panes"):
					return []byte("%1\t/dev/ttys001\twork\t1\t@1\ta\t0\n%2\t/dev/ttys002\twork\t2\t@2\tb\t0\n"), nil
				case strings.HasPrefix(cmd, "tmux send-keys"), strings.HasPrefix(cmd, "tmux load-buffer"), strings.HasPrefix(cmd, "tmux paste-buffer"),
					strings.HasPrefix(cmd, "tmux kill-pane"):
					return nil, nil
				}
				return nil, os.ErrNotExist
			},
			Processes: func(context.Context) (map[int]agents.Process, error) {
				h.mu.Lock()
				defer h.mu.Unlock()
				h.polls++
				if h.onPoll != nil {
					if err := h.onPoll(h.polls, h.procs); err != nil {
						return nil, err
					}
				}
				out := map[int]agents.Process{}
				for pid, p := range h.procs {
					out[pid] = p
				}
				return out, nil
			},
			OpenFiles: func(context.Context, []string) (map[string][]int, error) { return nil, nil },
			Cwds: func(context.Context, []int) (map[int]string, error) {
				return map[int]string{42: repo, 43: filepath.Join(repo, "src")}, nil
			},
			Getenv: func(k string) string {
				if k == "CONTEXT_DROP_HOME" {
					return filepath.Join(home, ".context-drop")
				}
				return ""
			},
			Signal: func(pid int, sig syscall.Signal) error {
				h.mu.Lock()
				defer h.mu.Unlock()
				h.signals = append(h.signals, fmt.Sprint(sig, " ", pid))
				delete(h.procs, pid)
				return nil
			},
		}, nil
	}
	return h
}

func (h *coordHost) ran(prefix string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range h.commands {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

// pasted reports whether text was loaded into a tmux buffer that was then pasted into pane.
func (h *coordHost) pasted(pane, text string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i, c := range h.commands {
		load, ok := strings.CutPrefix(c, "tmux load-buffer -b ")
		buffer, loaded, _ := strings.Cut(load, " - <<< ")
		if !ok || loaded != text && text != "" || i+1 == len(h.commands) {
			continue
		}
		if h.commands[i+1] == "tmux paste-buffer -p -d -b "+buffer+" -t "+pane {
			return true
		}
	}
	return false
}

func TestSendAllSkipsTheSender(t *testing.T) {
	h := newCoordHost(t)
	_, stderr, err := executeRoot(t, "send", "--all", "--in", "tmux", "rebase", "on", "main")
	if err != nil {
		t.Fatal(err)
	}
	// The message names the sending agent, so the recipient knows where to reply.
	if !h.ran("tmux load-buffer") || !h.pasted("%2", "[context-drop] Agent "+h.a+", not your user. Reply only if you have something it needs (an answer, "+
		"a result, a question), not to acknowledge: cdrop send "+h.a+` "..."  rebase on main`) ||
		h.pasted("%1", "") || h.ran("tmux send-keys -t %1") {
		t.Fatalf("commands = %q", h.commands)
	}
	if !strings.Contains(stderr, "sent to "+h.b) || strings.Contains(stderr, h.a) {
		t.Fatalf("stderr = %q", stderr)
	}
	if _, _, err := executeRoot(t, "send", "--in", "tmux", "hi"); err == nil || !strings.Contains(err.Error(), "--all") {
		t.Fatalf("a filter without --all: %v", err)
	}
	if _, _, err := executeRoot(t, "send", "--all", "--session", "nowhere", "hi"); err == nil {
		t.Fatal("an empty group was accepted")
	}
}

func TestStopRefusesSelfAndStopsOthers(t *testing.T) {
	h := newCoordHost(t)
	if _, _, err := executeRoot(t, "stop", h.a); err == nil {
		t.Fatal("stopped its own session without --force")
	}
	stdout, _, err := executeRoot(t, "stop", h.b, "--timeout", "2s")
	if err != nil || !strings.Contains(stdout, "stopped "+h.b+" (sent SIGTERM to pi (pid 43))") {
		t.Fatalf("stop = %q, %v", stdout, err)
	}
	if strings.Join(h.signals, ",") != "terminated 43" {
		t.Fatalf("signals = %q", h.signals)
	}
	if _, _, err := executeRoot(t, "stop", "--all"); err == nil {
		t.Fatal("--all stopped the caller's own session, or found someone else to stop")
	}
	if len(h.signals) != 1 {
		t.Fatalf("signals = %q", h.signals)
	}
}

// startedFor records that `start` opened pane for the session in pid at the request of by, as Launch does.
func (h *coordHost) startedFor(t *testing.T, id string, pid int, pane, by string) {
	t.Helper()
	if err := os.MkdirAll(os.Getenv("CONTEXT_DROP_HOME"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeCoordJSON(t, filepath.Join(os.Getenv("CONTEXT_DROP_HOME"), "launched.json"), []map[string]any{{
		"session": id, "agent": agents.Pi, "pid": pid, "started": h.procs[pid].Start, "mux": agents.MuxTmux, "pane": pane,
		"at": time.Now(), "started_by": by,
	}})
}

// rewriteCoordJSON changes each record of a JSON list in path.
func rewriteCoordJSON(t *testing.T, path string, edit func(map[string]any)) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var records []map[string]any
	if err := json.Unmarshal(data, &records); err != nil {
		t.Fatal(err)
	}
	for _, r := range records {
		edit(r)
	}
	writeCoordJSON(t, path, records)
}

func TestAnAgentStartedForAnotherStopsItselfWhenItsWorkIsDone(t *testing.T) {
	h := newCoordHost(t)
	// A session a person started, or one in a pane nobody opened for it, is not let off the guard.
	h.startedFor(t, h.a, 42, "%1", "")
	if _, stderr, err := executeRoot(t, "stop", h.a); err == nil || !strings.Contains(stderr, "--force") {
		t.Fatalf("a person's session stopped itself: %v, %q", err, stderr)
	}
	// One an agent started ends itself, mid-turn as it is when it asks, and its pane closes; nothing is signalled.
	h.startedFor(t, h.a, 42, "%1", "laptop/cc-starter")
	start := h.procs[42].Start
	h.onPoll = func(_ int, procs map[int]agents.Process) error {
		if slices.Contains(h.commands, "tmux kill-pane -t %1") {
			delete(procs, 42) // the agent ends with its pane
		}
		return nil
	}
	stdout, _, err := executeRoot(t, "stop", h.a, "--timeout", "2s")
	if err != nil || !strings.Contains(stdout, "stopped "+h.a+" (closed tmux pane %1)") {
		t.Fatalf("stop itself = %q, %v", stdout, err)
	}
	h.onPoll = nil
	if !slices.Contains(h.commands, "tmux kill-pane -t %1") || len(h.signals) != 0 {
		t.Fatalf("commands %q, signals %q: want its own pane closed and nothing signalled", h.commands, h.signals)
	}
	// The record is for that process alone: one left by an earlier process with the same PID is no one's.
	h.procs[42] = agents.Process{PID: 42, PPID: 1, TTY: "/dev/ttys001", Command: "pi", Start: start}
	h.startedFor(t, h.a, 42, "%1", "laptop/cc-starter")
	rewriteCoordJSON(t, filepath.Join(os.Getenv("CONTEXT_DROP_HOME"), "launched.json"), func(r map[string]any) { r["started"] = start.Add(-time.Hour) })
	if _, stderr, err := executeRoot(t, "stop", h.a); err == nil || !strings.Contains(stderr, "--force") {
		t.Fatalf("a record of another process let the session stop itself: %v, %q", err, stderr)
	}
}

func (h *coordHost) git(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", h.repo}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %s: %v", args, out, err)
	}
}

func (h *coordHost) addWorktree(t *testing.T) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	home, err := filepath.EvalSymlinks(filepath.Dir(os.Getenv("CONTEXT_DROP_HOME")))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ".context-drop", "worktrees", "repo-test")
	h.git(t, "init", "-b", "main")
	h.git(t, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-m", "init")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	h.git(t, "worktree", "add", "-b", "track", path)
	return path
}

func writeCoordJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestStopSignalsAllTargetsBeforeRemovingWorktree(t *testing.T) {
	h := newCoordHost(t)
	path := h.addWorktree(t)
	start := h.procs[42].Start
	exited := agents.Session{ID: "pi-exited", Agent: agents.Pi, PID: 44, StartedAt: start, Status: agents.StatusIdle}
	providers := allProviders
	allProviders = func() []agents.Provider {
		return append(providers(), listedProvider{sessions: []agents.Session{exited}})
	}
	writeCoordJSON(t, filepath.Join(os.Getenv("CONTEXT_DROP_HOME"), "launched.json"), []map[string]any{{
		"session": exited.ID, "agent": exited.Agent, "pid": exited.PID, "started": start,
		"worktree": path, "repo_root": h.repo, "at": start,
	}})
	makeEnv := newEnv
	newEnv = func() (*agents.Env, error) {
		e, err := makeEnv()
		if err != nil {
			return nil, err
		}
		run := e.Run
		e.Run = func(ctx context.Context, stdin []byte, cmd string, args ...string) ([]byte, error) {
			if cmd == "git" {
				if slices.Contains(args, "remove") && strings.Join(h.signals, ",") != "terminated 42,terminated 43" {
					t.Errorf("worktree removal started with signals %v", h.signals)
				}
				return exec.CommandContext(ctx, cmd, args...).CombinedOutput()
			}
			return run(ctx, stdin, cmd, args...)
		}
		return e, nil
	}
	results, err := stopAgents(t.Context(), stopOptions{targets: []string{exited.ID, h.a, h.b}, removeWorktree: true, force: true})
	if err != nil || len(results) != 3 || results[0].WorktreeRemoved != path || !results[1].Stopped || !results[2].Stopped {
		t.Fatalf("stop results = %+v, %v", results, err)
	}
}

func TestStopRetriesWorktreeCleanup(t *testing.T) {
	for _, mode := range []string{"timeout", "renamed Pi session", "process scan error", "exit during retry", "dirty after exit", "natural exit"} {
		t.Run(mode, func(t *testing.T) {
			h := newCoordHost(t)
			path := h.addWorktree(t)
			dir := os.Getenv("CONTEXT_DROP_HOME")
			journal := filepath.Join(dir, "launched.json")
			start := h.procs[43].Start
			writeCoordJSON(t, journal, []map[string]any{{"session": h.b, "pid": 43, "agent": agents.Pi, "started": start,
				"mux": "tmux", "pane": "%2", "worktree": path, "repo_root": h.repo, "at": start}})
			piDir := filepath.Join(dir, "pi")
			if err := os.Mkdir(piDir, 0700); err != nil {
				t.Fatal(err)
			}
			closes := 0
			retry, want := h.b, "still running"
			if mode == "process scan error" {
				want = "cannot read process table"
				h.onPoll = func(_ int, _ map[int]agents.Process) error {
					if closes != 0 {
						return fmt.Errorf("cannot read process table")
					}
					return nil
				}
			}
			makeEnv := newEnv
			newEnv = func() (*agents.Env, error) {
				e, err := makeEnv()
				if err != nil {
					return nil, err
				}
				run := e.Run
				e.Run = func(ctx context.Context, stdin []byte, cmd string, args ...string) ([]byte, error) {
					switch {
					case cmd == "git":
						return exec.CommandContext(ctx, cmd, args...).CombinedOutput()
					case cmd == "tmux" && args[0] == "kill-pane":
						closes++ // Closing the pane does not kill this process.
						if mode == "renamed Pi session" && closes == 1 {
							writeCoordJSON(t, filepath.Join(piDir, "43.json"), map[string]any{"pid": 43, "sessionId": "changed",
								"cwd": path, "status": "idle", "updatedAt": start.UnixMilli()})
							retry = agents.MakeID(agents.Pi, "changed")
						}
						return nil, nil
					default:
						return run(ctx, stdin, cmd, args...)
					}
				}
				return e, nil
			}
			if mode != "natural exit" {
				if _, stderr, err := executeRoot(t, "stop", h.b, "--remove-worktree", "--timeout", "0s"); err == nil || !strings.Contains(stderr, want) {
					t.Fatalf("first stop: %q, %v", stderr, err)
				}
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("checkout lost while process was live: %v", err)
			}
			b, err := os.ReadFile(journal)
			if err != nil || !strings.Contains(string(b), `"worktree":`) || (mode != "natural exit" && !strings.Contains(string(b), `"pane": ""`)) {
				t.Fatalf("expected cleanup-only record: %s, %v", b, err)
			}
			h.onPoll = nil
			args := []string{"stop", retry, "--remove-worktree", "--timeout", "0s"}
			wantCloses, wantSignals, wantHow := 1, "terminated 43", "sent SIGTERM"
			if mode == "exit during retry" || mode == "natural exit" {
				wantSignals, wantHow = "", "process already exited"
				if mode == "natural exit" {
					wantCloses = 0 // The old pane record must not close a pane after its process exits.
				}
				exitPoll := h.polls + 2 // Discovery sees Pi; the fresh check in Stop does not.
				h.onPoll = func(n int, procs map[int]agents.Process) error {
					if n == exitPoll {
						delete(procs, 43)
					}
					if n > exitPoll {
						t.Error("stop rediscovered a session after its exit was verified")
					}
					return nil
				}
			}
			if mode == "dirty after exit" {
				wantSignals, wantHow = "", "process already exited"
				delete(h.procs, 43)
				if _, _, err := executeRoot(t, args...); err == nil || !strings.Contains(err.Error(), "no live session matches") {
					t.Fatalf("a worktree record alone must not make an exited Pi session resolvable: %v", err)
				}
				// Model an exited session that still resolves. Use its recorded process
				// start, rather than treating the journal as a discovery source.
				allProviders = func() []agents.Provider {
					return []agents.Provider{listedProvider{sessions: []agents.Session{{
						ID: retry, Agent: agents.Pi, PID: 43, StartedAt: start, Status: agents.StatusIdle,
					}}}}
				}
				if err := os.WriteFile(filepath.Join(path, "dirty"), []byte("unsaved"), 0600); err != nil {
					t.Fatal(err)
				}
				if _, stderr, err := executeRoot(t, args...); err == nil || !strings.Contains(stderr, "worktree "+path+" has uncommitted changes; worktree kept") {
					t.Fatalf("dirty retry: %q, %v", stderr, err)
				}
				if after, err := os.ReadFile(journal); err != nil || string(after) != string(b) || closes != 1 || len(h.signals) != 0 {
					t.Fatalf("dirty retry changed ownership or stopped something: %s %v, pane closes=%d signals=%v", after, err, closes, h.signals)
				}
				if _, err := os.Stat(filepath.Join(path, "dirty")); err != nil {
					t.Fatalf("dirty file lost: %v", err)
				}
				allProviders = func() []agents.Provider {
					return []agents.Provider{listedProvider{sessions: []agents.Session{{
						ID: retry, Agent: agents.Pi, PID: 43, StartedAt: start, Status: agents.StatusIdle,
					}}}}
				}
				args = append(args, "--force")
			}
			stdout, stderr, err := executeRoot(t, args...)
			if err != nil || !strings.Contains(stdout, "Removed worktree "+path) || !strings.Contains(stdout, wantHow) || closes != wantCloses || strings.Join(h.signals, ",") != wantSignals {
				t.Fatalf("retry: %q %q %v, pane closes=%d signals=%v", stdout, stderr, err, closes, h.signals)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("checkout still present: %v", err)
			}
			// Git agrees the branch is no longer checked out, not just the directory.
			h.git(t, "switch", "track")
			if b, err := os.ReadFile(journal); err != nil || strings.TrimSpace(string(b)) != "[]" {
				t.Fatalf("completed record still in journal: %s, %v", b, err)
			}
		})
	}
}

func TestGroupsSkipEverySessionTheCallerMayBe(t *testing.T) {
	old := selfPID
	t.Cleanup(func() { selfPID = old })
	selfPID = func() int { return 500 }
	// The caller runs under a Codex app-server (100) that serves two threads.
	env := &agents.Env{Processes: func(context.Context) (map[int]agents.Process, error) {
		return map[int]agents.Process{500: {PID: 500, PPID: 100}, 100: {PID: 100, PPID: 1}}, nil
	}}
	idx := agents.Index{Sessions: []agents.Session{{ID: "cx-1", PID: 100}, {ID: "cx-2", PID: 100}, {ID: "cc-3", PID: 300}}}
	got := withoutSelf(context.Background(), env, idx, idx.Sessions)
	if len(got) != 1 || got[0].ID != "cc-3" {
		t.Fatalf("group = %+v", got)
	}
}

// An agent on another machine is stopped by that machine, which takes it only from whoever it lets start
// agents on it. devbox lets the org; vault lets nobody; mini runs a daemon from before the call.
func TestStopReachesAgentsOnOtherMachines(t *testing.T) {
	h := newCoordHost(t)
	store, err := orgserver.OpenStore(filepath.Join(t.TempDir(), "orgs.json"))
	if err != nil {
		t.Fatal(err)
	}
	token, err := store.CreateOrg("acme")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	orgserver.New(store, "", nil).Register(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The staged sessions run on devbox and vault; this command's machine, laptop, only asks.
	shares := func(name string, allow ...string) pool.Local {
		return pool.Shared{Local: pool.Machine{Name: name, NewEnv: newEnv, Providers: allProviders}, All: true, Machine: name, AllowStart: allow}
	}
	for name, local := range map[string]pool.Local{"devbox": shares("devbox", pool.StartOrg), "vault": shares("vault"), "mini": &remoteMachine{}} {
		m, err := pool.Join(ctx, nil, srv.URL, token, name)
		if err != nil {
			t.Fatal(err)
		}
		go pool.Daemon{Membership: m, Local: local, ScanEvery: 20 * time.Millisecond}.Run(ctx)
	}
	if _, _, err := executeRoot(t, "join", "--server", srv.URL, "--name", "laptop", "--no-daemon", "--no-agents", token); err != nil {
		t.Fatal(err)
	}
	// stop runs the command once its machine is connected.
	stop := func(args ...string) (stdout, stderr string, err error) {
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			stdout, stderr, err = executeRoot(t, append([]string{"stop"}, args...)...)
			if err == nil || !strings.Contains(stderr+err.Error(), "not connected") || time.Now().After(deadline) {
				return stdout, stderr, err
			}
		}
	}

	if _, stderr, err := stop("vault/" + h.b); err == nil || !strings.Contains(stderr, "vault does not let anyone stop agents on it") {
		t.Fatalf("stop on a machine that lets nobody start agents: %q, %v", stderr, err)
	}
	if _, stderr, err := stop("mini/cx-00000003"); err == nil || !strings.Contains(stderr, "update cdrop on mini") {
		t.Fatalf("stop on a daemon from before the call: %q, %v", stderr, err)
	}
	if _, _, err := stop("--all", "--machine", "devbox", "--in", "tmux"); err == nil || !strings.Contains(err.Error(), "narrow --all with --agent") {
		t.Fatalf("a place on another machine: %v", err)
	}
	if _, _, err := stop("--machine", "devbox", h.b); err == nil || !strings.Contains(err.Error(), "need --all") {
		t.Fatalf("--machine without --all: %v", err)
	}
	if len(h.signals) != 0 {
		t.Fatalf("signals = %q", h.signals)
	}

	stdout, stderr, err := stop("devbox/"+h.b, "--remove-worktree", "--timeout", "2s")
	if err != nil || !strings.Contains(stdout, "stopped devbox/"+h.b+" (sent SIGTERM to pi (pid 43))") {
		t.Fatalf("stop = %q, %q, %v", stdout, stderr, err)
	}
	// The caller's session is laptop's; devbox's agent of the same ID is another, and --all takes it.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		stdout, stderr, err = stop("--all", "--machine", "devbox", "--agent", "pi", "--timeout", "2s")
		if err == nil || !strings.Contains(err.Error(), "no connected agent") || time.Now().After(deadline) {
			break
		}
	}
	if err != nil || strings.TrimSpace(stdout) != "stopped devbox/"+h.a+" (sent SIGTERM to pi (pid 42))" {
		t.Fatalf("stop --all --machine = %q, %q, %v", stdout, stderr, err)
	}
	if strings.Join(h.signals, ",") != "terminated 43,terminated 42" {
		t.Fatalf("signals = %q", h.signals)
	}

	// A server from before the call has no such endpoint.
	old := httptest.NewServer(http.NotFoundHandler())
	defer old.Close()
	_, err = stopRemote(ctx, pool.Membership{Server: old.URL, Org: "acme", Machine: "laptop"}, pool.StopRequest{Target: pool.Selector{ID: "devbox/" + h.b}})
	if err == nil || !strings.Contains(err.Error(), "update the server") {
		t.Fatalf("stop through an old server: %v", err)
	}
}

// The machine that stops an agent for another keeps the guards of a stop there.
func TestStopForAnotherMachineKeepsTheGuards(t *testing.T) {
	working := agents.Session{ID: "pi-0000000a", Agent: agents.Pi, NativeID: "a", Status: agents.StatusWorking}
	blocked := agents.Session{ID: "pi-0000000b", Agent: agents.Pi, NativeID: "b", Status: agents.StatusBlocked}
	sub := agents.Session{ID: "pi-0000000c", Agent: agents.Pi, NativeID: "c", Status: agents.StatusIdle, ParentID: working.ID, ParentNativeID: "a", Subagent: true}
	withSessions(t, working, blocked, sub)
	devbox := pool.Shared{Local: here(pool.Membership{Machine: "devbox"}), All: true, Machine: "devbox", AllowStart: []string{pool.StartMine}}
	ctx := context.Background()
	mine := &pool.Origin{Machine: "laptop", SameOwner: true}
	code := func(in pool.LocalStop) string {
		_, err := devbox.Stop(ctx, in)
		if err == nil {
			return ""
		}
		return pool.AsError(err).Code + ": " + err.Error()
	}
	for _, id := range []string{working.ID, blocked.ID} {
		if got := code(pool.LocalStop{ID: id, Origin: mine}); !strings.HasPrefix(got, "busy: ") || !strings.Contains(got, "--force") {
			t.Fatalf("stop %s without force: %q", id, got)
		}
		// Forced, it gets as far as the session's process, which this machine does not have.
		if got := code(pool.LocalStop{ID: id, Force: true, Origin: mine}); !strings.Contains(got, "no running process") {
			t.Fatalf("stop %s with force: %q", id, got)
		}
	}
	if got := code(pool.LocalStop{ID: sub.ID, Force: true, Origin: mine}); !strings.Contains(got, "is a subagent") {
		t.Fatalf("stop a subagent: %q", got)
	}
	if got := code(pool.LocalStop{ID: working.ID, Force: true, Origin: &pool.Origin{Machine: "bob-mbp"}}); !strings.HasPrefix(got, "forbidden: ") {
		t.Fatalf("stop from a machine that may not start agents: %q", got)
	}
	if got := code(pool.LocalStop{ID: "pi-0000000d", Origin: mine}); !strings.HasPrefix(got, "not_found: ") {
		t.Fatalf("stop a session that is not there: %q", got)
	}
}

func TestQualifiedPaneCLIAlwaysUsesOrg(t *testing.T) {
	fakeMuxHost(t, "local screen")
	const id = "cc-12345678"
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Header.Get("Authorization") != "Bearer credential" {
			t.Error("missing machine credential")
		}
		switch r.URL.Path {
		case "/v1/acme/peek":
			fmt.Fprint(w, `{"screen":"remote screen"}`)
		case "/v1/acme/keys":
			fmt.Fprint(w, `{}`)
		default:
			t.Error(r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	if err := pool.SaveMembership(os.Getenv("CONTEXT_DROP_HOME"), pool.Membership{Server: srv.URL, Machine: "self", Org: "acme", Credential: "credential"}); err != nil {
		t.Fatal(err)
	}
	for _, machine := range []string{"self", "remote"} {
		out, _, err := executeRoot(t, "peek", machine+"/"+id)
		if err != nil || out != "remote screen\n" {
			t.Fatal(out, err)
		}
		if _, _, err := executeRoot(t, "keys", machine+"/"+id, "escape"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := executeRoot(t, "keys", machine+"/"+id, "Escape"); err == nil {
			t.Fatal("accepted Escape")
		}
	}
	// `read --screen` reaches another machine's pane the way peek does.
	if out, _, err := executeRoot(t, "read", "remote/"+id, "--screen"); err != nil || out != "remote screen\n" {
		t.Fatal(out, err)
	}
	for _, args := range [][]string{{"read", "remote/" + id, "--screen", "-n", "0"}, {"read", "remote/" + id, "--screen", "-n", "201"}} {
		if _, _, err := executeRoot(t, args...); err == nil || !strings.Contains(err.Error(), "from 1 to 200") {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if requests != 5 {
		t.Fatalf("%d requests", requests)
	}
}
