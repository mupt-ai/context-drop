package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/mods"
	"contextdrop.dev/context-drop/internal/pool"
	"github.com/spf13/cobra"
)

// agentRuns stands in for the agent `context-drop claude` runs in the terminal: it records the
// command line, does what the test wants while the agent is "up", and exits with status.
func agentRuns(t *testing.T, status int, while func()) *[]string {
	t.Helper()
	old := runForeground
	t.Cleanup(func() { runForeground = old })
	var argv []string
	runForeground = func(_ context.Context, got []string) (int, error) {
		argv = slices.Clone(got)
		if while != nil {
			while()
		}
		return status, nil
	}
	return &argv
}

func TestAHarnessNameStartsItHereOnTheNetwork(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude")
	server, token := orgToJoin(t)
	if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes", "--no-agents"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	runDaemon(t)
	org := joinTeammate(t, server, token)
	home := filepath.Join(f.home, ".context-drop")

	// This command is process 900; the agent it starts is its child, and nobody shares it by hand.
	selfPID = func() int { return 900 }
	f.mu.Lock()
	f.procs[900] = agents.Process{PID: 900, PPID: 1, Command: "context-drop claude", Start: time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)}
	f.mu.Unlock()
	var first string
	argv := agentRuns(t, 0, func() {
		first = f.claude(t, 51, "11111111-aaaa", "/work/app")
		f.mu.Lock()
		p := f.procs[51]
		p.PPID = 900
		f.procs[51] = p
		f.mu.Unlock()
		org.lists("laptop", "laptop/"+first)
		// /clear while it runs: still the same agent.
		second := f.claude(t, 51, "22222222-bbbb", "/work/app")
		f.mu.Lock()
		p = f.procs[51]
		p.PPID = 900
		f.procs[51] = p
		f.mu.Unlock()
		org.lists("laptop", "laptop/"+second)
	})

	out, errOut, err := executeRoot(t, "claude", "--resume", "abc", "--fork-session", "-p", "hi there")
	if err != nil {
		t.Fatalf("claude: %v\n%s", err, errOut)
	}
	if want := []string{"/opt/bin/claude", "--resume", "abc", "--fork-session", "-p", "hi there"}; !slices.Equal(*argv, want) {
		t.Fatalf("ran %q, want %q", *argv, want)
	}
	if out != "" || !strings.Contains(errOut, "Sharing with acme as laptop\n") {
		t.Fatalf("stdout %q, stderr %q: the one line goes to standard error", out, errOut)
	}
	// What is followed is this command's own process, and with it the agent's, once it has a session.
	procs, _ := pool.LoadProcesses(home)
	if !slices.ContainsFunc(procs, func(p pool.SharedProcess) bool { return p.PID == 900 }) {
		t.Fatalf("following %+v, want this command's own process among them", procs)
	}

	// Taking the session off stops following what started it, so it is not put back.
	second := agents.MakeID(agents.Claude, "22222222-bbbb")
	if out, _, err := executeRoot(t, "unshare", second); err != nil || !strings.HasPrefix(out, "Took "+second+" ") {
		t.Fatalf("unshare: %q, %v", out, err)
	}
	if procs, _ := pool.LoadProcesses(home); len(procs) != 0 {
		t.Fatalf("still following %+v after unshare", procs)
	}
}

func TestAHarnessStartedHereEndsWithItsExitStatus(t *testing.T) {
	newFakeMachine(t, "darwin", "codex")
	argv := agentRuns(t, 3, nil)
	_, errOut, err := executeRoot(t, "codex", "exec", "--json", "run the tests")
	var status ExitStatus
	if !errors.As(err, &status) || int(status) != 3 {
		t.Fatalf("err = %v, want exit status 3", err)
	}
	if want := []string{"/opt/bin/codex", "exec", "--json", "run the tests"}; !slices.Equal(*argv, want) {
		t.Fatalf("ran %q, want %q", *argv, want)
	}
	// In no org, it still starts, and says it is not shared.
	if !strings.Contains(errOut, "Not shared: this machine isn't in an org.") {
		t.Fatalf("stderr = %q", errOut)
	}
}

func TestAHarnessThatIsNotInstalledIsNotStarted(t *testing.T) {
	newFakeMachine(t, "darwin")
	argv := agentRuns(t, 0, nil)
	_, _, err := executeRoot(t, "pi")
	if err == nil || err.Error() != "Pi isn't installed here: no `pi` on your PATH" || *argv != nil {
		t.Fatalf("err = %v, ran %q", err, *argv)
	}
}

func TestAHarnessStartedHereUsesTheLaunchCommand(t *testing.T) {
	newFakeMachine(t, "darwin", "dari")
	t.Setenv("CONTEXT_DROP_LAUNCH_COMMAND", "dari {agent}")
	argv := agentRuns(t, 0, nil)
	if _, _, err := executeRoot(t, "claude", "--continue"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"/opt/bin/dari", "claude", "--continue"}; !slices.Equal(*argv, want) {
		t.Fatalf("ran %q, want %q", *argv, want)
	}
}

func TestEveryArgumentAfterAHarnessNameIsTheHarnesss(t *testing.T) {
	newFakeMachine(t, "darwin", "claude")
	argv := agentRuns(t, 0, nil)
	// --help and --version are the harness's too; this command's own help is `help claude`.
	if out, _, err := executeRoot(t, "claude", "--help"); err != nil || out != "" || !slices.Equal(*argv, []string{"/opt/bin/claude", "--help"}) {
		t.Fatalf("claude --help: out %q, ran %q, %v", out, *argv, err)
	}
	*argv = nil
	out, _, err := executeRoot(t, "help", "claude")
	if err != nil || !strings.Contains(out, "Start Claude Code right here") || *argv != nil {
		t.Fatalf("help claude: %q, ran %q, %v", out, *argv, err)
	}
	// The root's help names them in one line, and does not list six more commands.
	out, _, _ = executeRoot(t, "--help")
	if !strings.Contains(out, "`context-drop claude` (or codex, pi, opencode, muse, agy)") || strings.Contains(out, "Start Codex in this terminal") {
		t.Fatalf("root help:\n%s", out)
	}
}

func TestOpenCodeStartedHereSaysHowToShareIt(t *testing.T) {
	f := newFakeMachine(t, "darwin", "opencode")
	server, token := orgToJoin(t)
	if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes", "--no-agents", "--no-daemon"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	agentRuns(t, 0, nil)
	_, errOut, err := executeRoot(t, "opencode")
	if err != nil || !strings.Contains(errOut, "add it with `context-drop share`") {
		t.Fatalf("opencode: %q, %v", errOut, err)
	}
	if procs, _ := pool.LoadProcesses(filepath.Join(f.home, ".context-drop")); len(procs) != 0 {
		t.Fatalf("following %+v: OpenCode's sessions do not run under this process", procs)
	}
}

func TestAHarnessStartedHereSaysWhenTheDaemonIsNotRunning(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude")
	server, token := orgToJoin(t)
	if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes", "--no-agents", "--no-daemon"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	selfPID = func() int { return 900 }
	f.mu.Lock()
	f.procs[900] = agents.Process{PID: 900, PPID: 1, Command: "context-drop claude", Start: time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)}
	f.mu.Unlock()
	argv := agentRuns(t, 0, nil)
	_, errOut, err := executeRoot(t, "claude")
	if err != nil || len(*argv) != 1 || !strings.Contains(errOut, "Sharing with acme as laptop") || !strings.Contains(errOut, "The daemon is not installed here") {
		t.Fatalf("claude with no daemon: ran %q, stderr %q, %v", *argv, errOut, err)
	}
}

func TestAnExpandedAliasIsExplainedWhenTheCommandIsUnknown(t *testing.T) {
	root := NewRootCommand(BuildInfo{})
	unknown := errors.New(`unknown command "dari"`)
	// `alias cdrop='cdrop '` with `alias claude='dari claude'` leaves this.
	err := WithAliasHint(root, []string{"dari", "claude", "--continue"}, unknown)
	if !errors.Is(err, unknown) || !strings.Contains(err.Error(), "If `claude` is an alias in your shell, it was expanded here to `dari claude --continue`") ||
		!strings.Contains(err.Error(), `"dari {agent}"`) {
		t.Fatalf("hint = %v", err)
	}
	// Not for a known command that failed, an unknown one with no harness after it, or no error.
	for _, args := range [][]string{{"send", "claude", "hello"}, {"dari", "status"}, {"dari"}} {
		if got := WithAliasHint(root, args, unknown); got != unknown {
			t.Errorf("WithAliasHint(%v) = %v, want the error as it was", args, got)
		}
	}
	if WithAliasHint(root, []string{"dari", "claude"}, nil) != nil {
		t.Error("a hint without an error")
	}
}

func TestNoModCanTakeAHarnesssName(t *testing.T) {
	reserved, kinds := slices.Clone(mods.Reserved), slices.Clone(agents.Kinds)
	slices.Sort(reserved)
	slices.Sort(kinds)
	if !slices.Equal(reserved, kinds) {
		t.Fatalf("mods.Reserved = %v, harnesses = %v: every name that starts an agent is reserved", reserved, kinds)
	}
}

// A run that is over before the daemon's next scan, or on a machine whose daemon is not running, is
// still recorded: the command adds its agent's session itself, so resuming it later is shared.
func TestAHarnessStartedHereAddsItsSessionWithoutWaitingForTheDaemon(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude")
	server, token := orgToJoin(t)
	if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes", "--no-agents", "--no-daemon"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	home := filepath.Join(f.home, ".context-drop")
	oldSoon := hereFollowSoon
	hereFollowSoon = 5 * time.Millisecond
	t.Cleanup(func() { hereFollowSoon = oldSoon })

	selfPID = func() int { return 900 }
	f.mu.Lock()
	f.procs[900] = agents.Process{PID: 900, PPID: 1, Command: "context-drop claude -p hi", Start: time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)}
	f.mu.Unlock()
	var session string
	agentRuns(t, 0, func() {
		session = f.claude(t, 51, "11111111-aaaa", "/work/app")
		f.mu.Lock()
		p := f.procs[51]
		p.PPID = 900
		f.procs[51] = p
		f.mu.Unlock()
		// The agent answers and exits; no daemon scans in that time.
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if slices.Contains(pool.AddedIDs(home)(), session) {
				return
			}
		}
		t.Errorf("the session was not added while its agent ran: added %v", pool.AddedIDs(home)())
	})
	if _, _, err := executeRoot(t, "claude", "-p", "hi"); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(pool.AddedIDs(home)(), session) {
		t.Fatalf("after the run: added %v, want %s", pool.AddedIDs(home)(), session)
	}
}

func TestAHarnessStartedHereSaysWhyWhenMembershipCannotBeRead(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude")
	path := filepath.Join(f.home, ".context-drop", "org.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{ not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	argv := agentRuns(t, 0, nil)
	_, errOut, err := executeRoot(t, "claude")
	if err != nil || len(*argv) != 1 {
		t.Fatalf("the agent still starts: ran %q, %v", *argv, err)
	}
	if !strings.Contains(errOut, "Not shared: read "+path) || strings.Contains(errOut, "isn't in an org") {
		t.Fatalf("stderr = %q, want the reason the membership could not be read", errOut)
	}
}

// The first look does not wait: a session that is there when the command starts looking is added at
// once, however long the pause between looks.
func TestAHarnessStartedHereLooksForItsSessionAtOnce(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude")
	server, token := orgToJoin(t)
	if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes", "--no-agents", "--no-daemon"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	home := filepath.Join(f.home, ".context-drop")
	oldSoon := hereFollowSoon
	hereFollowSoon = time.Hour
	t.Cleanup(func() { hereFollowSoon = oldSoon })

	selfPID = func() int { return 900 }
	session := f.claude(t, 51, "11111111-aaaa", "/work/app")
	f.mu.Lock()
	f.procs[900] = agents.Process{PID: 900, PPID: 1, Command: "context-drop claude -p hi", Start: time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)}
	p := f.procs[51]
	p.PPID = 900
	f.procs[51] = p
	f.mu.Unlock()
	agentRuns(t, 0, func() {
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if slices.Contains(pool.AddedIDs(home)(), session) {
				return
			}
		}
		t.Errorf("the first look did not add the session: added %v", pool.AddedIDs(home)())
	})
	if _, _, err := executeRoot(t, "claude", "-p", "hi"); err != nil {
		t.Fatal(err)
	}
}

// A process is told from a later one with the same PID by when it started. A command that cannot
// read its own start time does not put itself on the list, where a later process could pass for it.
func TestAHarnessStartedHereIsNotFollowedWithoutItsStartTime(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude")
	server, token := orgToJoin(t)
	if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes", "--no-agents", "--no-daemon"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	selfPID = func() int { return 900 }
	f.mu.Lock()
	f.procs[900] = agents.Process{PID: 900, PPID: 1, Command: "context-drop claude"} // no start time
	f.mu.Unlock()
	argv := agentRuns(t, 0, nil)
	_, errOut, err := executeRoot(t, "claude")
	if err != nil || len(*argv) != 1 {
		t.Fatalf("the agent still starts: ran %q, %v", *argv, err)
	}
	if !strings.Contains(errOut, "Not shared: could not read when this command started") || strings.Contains(errOut, "Sharing with") {
		t.Fatalf("stderr = %q", errOut)
	}
	if procs, _ := pool.LoadProcesses(filepath.Join(f.home, ".context-drop")); len(procs) != 0 {
		t.Fatalf("following %+v with no start time to know the process by", procs)
	}
}

// runHereWithClear starts `context-drop claude` with no daemon, gives its agent a session, then a
// /clear, and returns the two sessions and what the command said on standard error.
func runHereWithClear(t *testing.T, atTerminal bool) (first, second, stderr string) {
	t.Helper()
	f := newFakeMachine(t, "darwin", "claude")
	server, token := orgToJoin(t)
	if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes", "--no-agents", "--no-daemon"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	home := filepath.Join(f.home, ".context-drop")
	oldSoon, oldTerminal := hereFollowSoon, errIsTerminal
	hereFollowSoon = 5 * time.Millisecond
	errIsTerminal = func(*cobra.Command) bool { return atTerminal }
	t.Cleanup(func() { hereFollowSoon, errIsTerminal = oldSoon, oldTerminal })

	selfPID = func() int { return 900 }
	f.mu.Lock()
	f.procs[900] = agents.Process{PID: 900, PPID: 1, Command: "context-drop claude", Start: time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)}
	f.mu.Unlock()
	under := func() {
		f.mu.Lock()
		p := f.procs[51]
		p.PPID = 900
		f.procs[51] = p
		f.mu.Unlock()
	}
	waitAdded := func(id string) {
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if slices.Contains(pool.AddedIDs(home)(), id) {
				return
			}
		}
		t.Errorf("%s was not added: %v", id, pool.AddedIDs(home)())
	}
	agentRuns(t, 0, func() {
		first = f.claude(t, 51, "11111111-aaaa", "/work/app")
		under()
		waitAdded(first)
		second = f.claude(t, 51, "22222222-bbbb", "/work/app") // /clear
		under()
		waitAdded(second)
	})
	_, stderr, err := executeRoot(t, "claude")
	if err != nil {
		t.Fatal(err)
	}
	return first, second, stderr
}

// A person at the terminal gets one line at the end, naming the session the agent ended on.
func TestAHarnessStartedHereNamesItsSessionAtTheEndForAPerson(t *testing.T) {
	first, second, stderr := runHereWithClear(t, true)
	if strings.Count(stderr, "Shared as ") != 1 || !strings.HasSuffix(stderr, "Shared as laptop/"+second+"\n") || strings.Contains(stderr, first) {
		t.Fatalf("stderr = %q, want one line at the end naming %s", stderr, second)
	}
}

// An agent or script capturing the output gets the session as soon as it is known, and the newer one
// at the end when the agent has moved on.
func TestAHarnessStartedHereNamesItsSessionAtOnceWhenCaptured(t *testing.T) {
	first, second, stderr := runHereWithClear(t, false)
	i, j := strings.Index(stderr, "Shared as laptop/"+first+"\n"), strings.Index(stderr, "Shared as laptop/"+second+"\n")
	if i < 0 || j < i || strings.Count(stderr, "Shared as ") != 2 {
		t.Fatalf("stderr = %q, want %s, then %s", stderr, first, second)
	}
}

// A Pi started without the Context Drop extension is named by its process until its first message
// makes it write a session file. Captured output must not get that name: it stops being a session.
// The session is named once its ID is stable.
func TestAHarnessStartedHereDoesNotNameASessionWhoseIDWillChange(t *testing.T) {
	f := newFakeMachine(t, "darwin", "pi")
	server, token := orgToJoin(t)
	if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes", "--no-agents", "--no-daemon"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	home := filepath.Join(f.home, ".context-drop")
	oldSoon, oldTerminal := hereFollowSoon, errIsTerminal
	hereFollowSoon = 5 * time.Millisecond
	errIsTerminal = func(*cobra.Command) bool { return false }
	t.Cleanup(func() { hereFollowSoon, errIsTerminal = oldSoon, oldTerminal })

	selfPID = func() int { return 900 }
	f.mu.Lock()
	f.procs[900] = agents.Process{PID: 900, PPID: 1, Command: "context-drop pi", Start: time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)}
	f.mu.Unlock()
	placeholder := f.agent(51, "/work/app")
	f.mu.Lock()
	p := f.procs[51]
	p.PPID = 900
	f.procs[51] = p
	f.mu.Unlock()

	var stable string
	agentRuns(t, 0, func() {
		// Long enough for several looks: the placeholder is added to the share list, and not named.
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if slices.Contains(pool.AddedIDs(home)(), placeholder) {
				break
			}
		}
		time.Sleep(200 * time.Millisecond)
		// The first message: Pi writes its session file.
		file := filepath.Join(f.home, ".pi", "agent", "sessions", "--work-app--", "real.jsonl")
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Error(err)
			return
		}
		if err := os.WriteFile(file, []byte(`{"type":"session","version":3,"id":"pi-real-1"}`+"\n"), 0o600); err != nil {
			t.Error(err)
			return
		}
		stable = agents.MakeID(agents.Pi, "pi-real-1")
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if slices.Contains(pool.AddedIDs(home)(), stable) {
				return
			}
		}
	})
	_, stderr, err := executeRoot(t, "pi")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stderr, placeholder) || stable == "" || strings.Count(stderr, "Shared as ") != 1 || !strings.Contains(stderr, "Shared as laptop/"+stable+"\n") {
		t.Fatalf("stderr = %q, want one line naming %s and never %s", stderr, stable, placeholder)
	}
}

// With no session found, nothing is named: a guess would be worse than nothing.
func TestAHarnessStartedHereNamesNothingWithoutASession(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude")
	server, token := orgToJoin(t)
	if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes", "--no-agents", "--no-daemon"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	selfPID = func() int { return 900 }
	f.mu.Lock()
	f.procs[900] = agents.Process{PID: 900, PPID: 1, Command: "context-drop claude", Start: time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)}
	f.mu.Unlock()
	agentRuns(t, 0, nil)
	_, stderr, err := executeRoot(t, "claude")
	if err != nil || strings.Contains(stderr, "Shared as ") {
		t.Fatalf("stderr = %q, %v", stderr, err)
	}
}
