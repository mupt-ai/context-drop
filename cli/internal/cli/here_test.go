package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/mods"
	"contextdrop.dev/context-drop/internal/pool"
	"github.com/spf13/cobra"
)

// agentRuns stands in for the agent `cdrop claude` runs in the terminal: it records the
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
	f.procs[900] = agents.Process{PID: 900, PPID: 1, Command: "cdrop claude", Start: time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)}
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
	if out != "" || !strings.Contains(errOut, "This session will be shared with acme as laptop.\n") {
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
	if !strings.Contains(out, "`cdrop claude` (or codex, pi, opencode, muse, agy)") || strings.Contains(out, "Start Codex in this terminal") {
		t.Fatalf("root help:\n%s", out)
	}
}

// serverHeld is a machine where one interface of a server-held harness (Codex, OpenCode) runs under
// this command, process 900, in dir, with its sessions held by a server that is nobody's child.
func serverHeld(t *testing.T, dir string, clients ...agents.Process) (*launch, *agents.Env) {
	t.Helper()
	old := selfPID
	selfPID = func() int { return 900 }
	t.Cleanup(func() { selfPID = old })
	procs := map[int]agents.Process{
		900: {PID: 900, PPID: 1, Command: "context-drop codex"},
		901: {PID: 901, PPID: 900, TTY: "/dev/ttys001", Command: "codex"},
		50:  {PID: 50, PPID: 1, Command: "codex app-server --listen unix://x"},
	}
	cwds := map[int]string{901: dir}
	for _, c := range clients {
		procs[c.PID] = c
		cwds[c.PID] = dir
	}
	env := &agents.Env{
		Getenv:    func(string) string { return "" },
		Processes: func(context.Context) (map[int]agents.Process, error) { return procs, nil },
		Cwds:      func(context.Context, []int) (map[int]string, error) { return cwds, nil },
	}
	l := &launch{kind: agents.Codex, home: t.TempDir(), dir: dir, at: time.Now(), before: map[string]bool{"cx-old": true}}
	return l, env
}

func threads(dir string, ids ...string) agents.Index {
	var idx agents.Index
	for _, id := range ids {
		idx.Sessions = append(idx.Sessions, agents.Session{ID: id, Agent: agents.Codex, PID: 50, Cwd: dir, StartedAt: time.Now()})
	}
	return idx
}

// Codex's interface and OpenCode's hand their sessions to a server, so none runs under this command.
// The session that appears in this folder after the launch is the agent's, and so is the next one it
// starts, as long as this is the only interface of its kind open here.
func TestAServerHeldAgentsSessionsAreSharedAsTheyAppear(t *testing.T) {
	ctx := context.Background()
	l, env := serverHeld(t, "/work/app")
	table, _ := env.Procs(ctx)

	// Nothing new yet: the session from before the launch is not this agent's.
	if id := l.claim(ctx, env, threads("/work/app", "cx-old"), table); id != "" {
		t.Fatalf("claimed %q with no new session", id)
	}
	// Its first message creates a session, and a session elsewhere is someone else's.
	idx := threads("/work/app", "cx-old", "cx-first")
	idx.Sessions = append(idx.Sessions, agents.Session{ID: "cx-elsewhere", Agent: agents.Codex, PID: 50, Cwd: "/work/api", StartedAt: time.Now()})
	if id := l.claim(ctx, env, idx, table); id != "cx-first" {
		t.Fatalf("claimed %q, want cx-first", id)
	}
	// A new conversation in the same agent is shared beside the first.
	if id := l.claim(ctx, env, threads("/work/app", "cx-old", "cx-first", "cx-second"), table); id != "cx-second" {
		t.Fatalf("claimed %q, want cx-second", id)
	}
	list, _ := pool.LoadAdded(l.home)
	if len(list) != 2 || list[0].ID != "cx-first" || list[1].ID != "cx-second" {
		t.Fatalf("added = %+v, want the two", list)
	}
	if why := l.whyNot(); why != "" {
		t.Fatalf("whyNot = %q after sharing", why)
	}
}

// An `unshare` can land after this command looked at what was taken off and before it claims the
// agent's next conversation. The claim yields: it does not put back what a person took off, and this
// command shares nothing more.
func TestAServerHeldAgentDoesNotClaimWhatWasTakenOffAsItClaimed(t *testing.T) {
	ctx := context.Background()
	l, env := serverHeld(t, "/work/app")
	table, _ := env.Procs(ctx)
	if id := l.claim(ctx, env, threads("/work/app", "cx-old", "cx-first"), table); id != "cx-first" {
		t.Fatalf("claimed %q, want cx-first", id)
	}
	// `unshare cx-first`, and then the agent's next conversation, before the next look.
	live := func(string) bool { return true }
	if err := pool.SaveShared(l.home, live, time.Now(), pool.SharedChange{Remove: []string{"cx-first"}}); err != nil {
		t.Fatal(err)
	}
	if id := l.claim(ctx, env, threads("/work/app", "cx-old", "cx-first", "cx-second"), table); id == "cx-second" {
		t.Fatalf("claimed %q after cx-first was taken off", id)
	}
	if got := pool.AddedIDs(l.home)(); len(got) != 0 {
		t.Fatalf("added %v after the unshare", got)
	}
	if !l.takenOff() {
		t.Fatal("this command still shares after its session was taken off")
	}
	// A session sharing is for by hand is still added, with nothing taken off.
	if err := pool.SaveShared(l.home, live, time.Now(), pool.SharedChange{Add: []pool.AddedAgent{{ID: "cx-first"}}}); err != nil {
		t.Fatal(err)
	}
	if got := pool.AddedIDs(l.home)(); len(got) != 1 || got[0] != "cx-first" {
		t.Fatalf("a hand-added session: added %v", got)
	}
}

// A session taken off before this command began is not a choice made while it ran: claiming it must
// neither be refused nor stop the launcher sharing what comes after.
func TestAServerHeldAgentStillClaimsASessionTakenOffBeforeItBegan(t *testing.T) {
	ctx := context.Background()
	l, env := serverHeld(t, "/work/app")
	live := func(string) bool { return true }
	if err := pool.SaveShared(l.home, live, l.at.Add(-time.Hour), pool.SharedChange{Remove: []string{"cx-first"}}); err != nil {
		t.Fatal(err)
	}
	table, _ := env.Procs(ctx)
	if id := l.claim(ctx, env, threads("/work/app", "cx-old", "cx-first"), table); id != "cx-first" {
		t.Fatalf("claimed %q, want cx-first", id)
	}
	if l.takenOff() {
		t.Fatal("a removal from before the launch stopped it sharing")
	}
	if id := l.claim(ctx, env, threads("/work/app", "cx-old", "cx-first", "cx-second"), table); id != "cx-second" {
		t.Fatalf("claimed %q, want cx-second", id)
	}
}

// The first conversation was found by its process (it was the one session the client could hold).
// A /new then leaves two open beside each other, and neither is told by its process any more. The new
// one is claimed; the first is not counted as a second new session.
func TestAServerHeldAgentClaimsANewConversationBesideOneItFoundByProcess(t *testing.T) {
	ctx := context.Background()
	l, env := serverHeld(t, "/work/app")
	table, _ := env.Procs(ctx)
	l.saw("cx-first")
	if id := l.claim(ctx, env, threads("/work/app", "cx-old", "cx-first", "cx-second"), table); id != "cx-second" {
		t.Fatalf("claimed %q, want cx-second", id)
	}
	if got := pool.AddedIDs(l.home)(); len(got) != 1 || got[0] != "cx-second" {
		t.Fatalf("added %v, want only cx-second", got)
	}
}

// Taking off a session the agent has left says nothing about the one it is on: this command goes on
// sharing. Taking off the one it is on stops it.
func TestAServerHeldAgentGoesOnSharingWhenASessionItLeftIsTakenOff(t *testing.T) {
	ctx := context.Background()
	l, env := serverHeld(t, "/work/app")
	table, _ := env.Procs(ctx)
	live := func(string) bool { return true }
	if got := l.claim(ctx, env, threads("/work/app", "cx-old", "cx-first"), table); got != "cx-first" {
		t.Fatalf("claimed %q, want cx-first", got)
	}
	if got := l.claim(ctx, env, threads("/work/app", "cx-old", "cx-first", "cx-second"), table); got != "cx-second" {
		t.Fatalf("claimed %q, want cx-second", got)
	}
	if err := pool.SaveShared(l.home, live, time.Now(), pool.SharedChange{Remove: []string{"cx-first"}}); err != nil {
		t.Fatal(err)
	}
	if l.takenOff() {
		t.Fatal("stopped sharing after a session it had left was taken off")
	}
	if id := l.claim(ctx, env, threads("/work/app", "cx-old", "cx-first", "cx-second", "cx-third"), table); id != "cx-third" {
		t.Fatalf("claimed %q, want cx-third", id)
	}
	if got := pool.AddedIDs(l.home)(); !slices.Equal(got, []string{"cx-second", "cx-third"}) {
		t.Fatalf("added %v, want cx-second and cx-third", got)
	}
	if err := pool.SaveShared(l.home, live, time.Now(), pool.SharedChange{Remove: []string{"cx-third"}}); err != nil {
		t.Fatal(err)
	}
	if !l.takenOff() {
		t.Fatal("still sharing after the session it is on was taken off")
	}
}

// A session that appears as the agent exits is its own when its interface was seen here and nothing
// else is open: the last look has no client left to see.
func TestAServerHeldAgentClaimsWhatAppearsAsItExits(t *testing.T) {
	ctx := context.Background()
	l, env := serverHeld(t, "/work/app")
	table, _ := env.Procs(ctx)
	if id := l.claim(ctx, env, threads("/work/app", "cx-old"), table); id != "" {
		t.Fatalf("claimed %q with nothing new", id)
	}
	cwds := map[int]string{}
	env.Cwds = func(context.Context, []int) (map[int]string, error) { return cwds, nil }
	// A look that misses the interface while the agent still runs is not its exit: another Codex's
	// session could be the new one.
	if id := l.claim(ctx, env, threads("/work/app", "cx-old", "cx-last"), table); id != "" {
		t.Fatalf("claimed %q on a look that missed a running interface", id)
	}
	delete(table, 901)
	if !l.exit() {
		t.Fatal("exit says no claim is left to make")
	}
	if id := l.claim(ctx, env, threads("/work/app", "cx-old", "cx-last"), table); id != "cx-last" {
		t.Fatalf("claimed %q, want cx-last", id)
	}
	// Never seen, its absence says nothing: the session is left alone.
	l, env = serverHeld(t, "/work/app")
	table, _ = env.Procs(ctx)
	delete(table, 901)
	env.Cwds = func(context.Context, []int) (map[int]string, error) { return cwds, nil }
	l.exit()
	if id := l.claim(ctx, env, threads("/work/app", "cx-old", "cx-last"), table); id != "" {
		t.Fatalf("claimed %q without ever seeing its own interface", id)
	}
}

// With another interface of the same harness open in the folder, a new session could be that one's.
// Sharing it would put work on the network that nobody asked to share, so nothing is claimed.
func TestAServerHeldAgentClaimsNothingItCannotTellIsItsOwn(t *testing.T) {
	ctx := context.Background()
	other := agents.Process{PID: 77, PPID: 1, TTY: "/dev/ttys002", Command: "codex"}
	l, env := serverHeld(t, "/work/app", other)
	table, _ := env.Procs(ctx)
	if id := l.claim(ctx, env, threads("/work/app", "cx-new"), table); id != "" {
		t.Fatalf("claimed %q beside another Codex in the folder", id)
	}
	if got := pool.AddedIDs(l.home)(); len(got) != 0 {
		t.Fatalf("added %v", got)
	}
	if why := l.whyNot(); !strings.Contains(why, "another Codex is open in this folder") || !strings.Contains(why, "cdrop share") {
		t.Fatalf("whyNot = %q", why)
	}
	// The other Codex closes. The session it may have made is still not this agent's: a later look
	// must not share it. A session that appears after that, alone, is.
	delete(table, 77)
	if id := l.claim(ctx, env, threads("/work/app", "cx-new"), table); id != "" {
		t.Fatalf("claimed %q once the other Codex had closed", id)
	}
	if id := l.claim(ctx, env, threads("/work/app", "cx-new", "cx-later"), table); id != "cx-later" {
		t.Fatalf("claimed %q, want cx-later", id)
	}
	if got := pool.AddedIDs(l.home)(); len(got) != 1 || got[0] != "cx-later" {
		t.Fatalf("added %v, want only cx-later", got)
	}

	// Another Codex is in the folder before this command's own is seen there: the new session is
	// passed over at once, not left to claim once the other has closed.
	l, env = serverHeld(t, "/work/app", other)
	table, _ = env.Procs(ctx)
	cwds := map[int]string{77: "/work/app"}
	seenNow := env.Cwds
	env.Cwds = func(context.Context, []int) (map[int]string, error) { return cwds, nil }
	if id := l.claim(ctx, env, threads("/work/app", "cx-theirs"), table); id != "" {
		t.Fatalf("claimed %q beside another Codex", id)
	}
	if why := l.whyNot(); !strings.Contains(why, "another Codex is open") {
		t.Fatalf("whyNot = %q", why)
	}
	env.Cwds = seenNow
	delete(table, 77)
	if id := l.claim(ctx, env, threads("/work/app", "cx-theirs"), table); id != "" {
		t.Fatalf("claimed %q once the other Codex had closed", id)
	}

	// Two new sessions at once are no better, even alone in the folder.
	l, env = serverHeld(t, "/work/app")
	table, _ = env.Procs(ctx)
	if id := l.claim(ctx, env, threads("/work/app", "cx-a", "cx-b"), table); id != "" {
		t.Fatalf("claimed %q out of two new sessions", id)
	}
	if why := l.whyNot(); !strings.Contains(why, "more than one new Codex session appeared") || strings.Contains(why, "another Codex is open") {
		t.Fatalf("whyNot for two new sessions = %q", why)
	}
	// Nor is either claimed later, when one has gone.
	if id := l.claim(ctx, env, threads("/work/app", "cx-a"), table); id != "" {
		t.Fatalf("claimed %q, one of two that could not be told apart", id)
	}

	// Its own interface not yet seen in the folder: said as that, and the session is claimed on the
	// look that does see it.
	l, env = serverHeld(t, "/work/app")
	table, _ = env.Procs(ctx)
	seen := env.Cwds
	env.Cwds = func(context.Context, []int) (map[int]string, error) { return map[int]string{}, nil }
	if id := l.claim(ctx, env, threads("/work/app", "cx-mine"), table); id != "" {
		t.Fatalf("claimed %q without seeing its own Codex", id)
	}
	if why := l.whyNot(); !strings.Contains(why, "could not find its own Codex") {
		t.Fatalf("whyNot with its own Codex unseen = %q", why)
	}
	env.Cwds = seen
	if id := l.claim(ctx, env, threads("/work/app", "cx-mine"), table); id != "cx-mine" {
		t.Fatalf("claimed %q, want cx-mine once its own Codex was seen", id)
	}

	// A session that began before the launch, and only now shows, is not new.
	l, env = serverHeld(t, "/work/app")
	table, _ = env.Procs(ctx)
	old := threads("/work/app", "cx-resumed")
	old.Sessions[0].StartedAt = time.Now().Add(-time.Hour)
	if id := l.claim(ctx, env, old, table); id != "" {
		t.Fatalf("claimed %q, a session older than the launch", id)
	}
}

// The line that ends a run says what happened: the session's ID, or why there is none to name.
func TestTheLastLineSaysWhenNothingWasShared(t *testing.T) {
	var out strings.Builder
	(&saidID{out: &out, machine: "laptop"}).finish("no session of this agent was found while it ran.", false, "")
	if out.String() != "Not shared: no session of this agent was found while it ran.\n" {
		t.Fatalf("with nothing found: %q", out.String())
	}
	out.Reset()
	(&saidID{out: &out, machine: "laptop"}).finish("", false, "")
	if out.String() != "" {
		t.Fatalf("with nothing to say: %q", out.String())
	}
	out.Reset()
	said := &saidID{out: &out, machine: "laptop"}
	said.found("cx-first")
	said.finish("ignored once a session was found", false, "")
	if out.String() != "Shared as laptop/cx-first\n" {
		t.Fatalf("with a session: %q", out.String())
	}
	// Taken off while it ran: the last line says so, whatever was printed while it was shared.
	out.Reset()
	said = &saidID{out: &out, machine: "laptop", now: true}
	said.found("cc-first")
	said.finish("", true, "")
	if out.String() != "Shared as laptop/cc-first\nNot shared: laptop/cc-first was taken off the network while it ran.\n" {
		t.Fatalf("taken off: %q", out.String())
	}
	// Taken off before this command saw it: the session named is the one taken off, or none.
	out.Reset()
	(&saidID{out: &out, machine: "laptop"}).finish("", true, "cc-unseen")
	if out.String() != "Not shared: laptop/cc-unseen was taken off the network while it ran.\n" {
		t.Fatalf("taken off unseen: %q", out.String())
	}
	out.Reset()
	(&saidID{out: &out, machine: "laptop"}).finish("", true, "")
	if out.String() != "Not shared: this agent's session was taken off the network while it ran.\n" {
		t.Fatalf("taken off, unknown: %q", out.String())
	}

	// An agent that was gone at once (it printed its help) had no session to miss.
	l := &launch{kind: agents.Claude, at: time.Now()}
	if why := l.whyNot(); why != "" {
		t.Fatalf("whyNot right after launch = %q", why)
	}
	l.at = time.Now().Add(-time.Minute)
	if why := l.whyNot(); why != "no session of this agent was found while it ran." {
		t.Fatalf("whyNot after a minute = %q", why)
	}
}

// OpenCode is started like the rest, and its process is noted: with `--standalone` its session does
// run under this command.
func TestOpenCodeStartedHereIsFollowedLikeTheRest(t *testing.T) {
	f := newFakeMachine(t, "darwin", "opencode")
	server, token := orgToJoin(t)
	if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes", "--no-agents", "--no-daemon"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	selfPID = func() int { return 900 }
	f.mu.Lock()
	f.procs[900] = agents.Process{PID: 900, PPID: 1, Command: "context-drop opencode", Start: time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)}
	f.mu.Unlock()
	argv := agentRuns(t, 0, nil)
	_, errOut, err := executeRoot(t, "opencode")
	if err != nil || len(*argv) != 1 || !strings.Contains(errOut, "This session will be shared with acme as laptop.") || strings.Contains(errOut, "Not shared") {
		t.Fatalf("opencode: ran %q, stderr %q, %v", *argv, errOut, err)
	}
	if procs, _ := pool.LoadProcesses(filepath.Join(f.home, ".context-drop")); len(procs) != 1 || procs[0].PID != 900 {
		t.Fatalf("following %+v, want this command's process", procs)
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
	f.procs[900] = agents.Process{PID: 900, PPID: 1, Command: "cdrop claude", Start: time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)}
	f.mu.Unlock()
	argv := agentRuns(t, 0, nil)
	_, errOut, err := executeRoot(t, "claude")
	if err != nil || len(*argv) != 1 || !strings.Contains(errOut, "This session will be shared with acme as laptop.") || !strings.Contains(errOut, "The daemon is not installed here") {
		t.Fatalf("claude with no daemon: ran %q, stderr %q, %v", *argv, errOut, err)
	}
}

func TestACommandLineThatCannotStartAnAgentThroughAProgramSaysHowTo(t *testing.T) {
	newFakeMachine(t, "darwin", "claude", "dari")
	root := NewRootCommand(BuildInfo{})
	unknown := errors.New(`unknown command "wrap"`)
	// The program is not on PATH: `alias cdrop='cdrop '` with `alias claude='wrap claude'` leaves this.
	err := WithAliasHint(root, []string{"wrap", "claude", "--continue"}, unknown)
	if !errors.Is(err, unknown) || !strings.Contains(err.Error(), "through a program named `wrap`, and there is none on your PATH") ||
		!strings.Contains(err.Error(), "it was expanded here to `wrap claude --continue`") || !strings.Contains(err.Error(), `add claude = "wrap claude" under [launch_commands]`) {
		t.Fatalf("hint = %v", err)
	}
	// The agent's name is not right after the program: the setting takes the whole command line.
	err = WithAliasHint(root, []string{"dari", "--profile", "work", "claude", "--continue"}, unknown)
	if !errors.Is(err, unknown) || !strings.Contains(err.Error(), "only when `claude` comes right after the program's name") ||
		!strings.Contains(err.Error(), `add claude = "dari --profile work claude" under [launch_commands] in ~/.context-drop/config.toml`) {
		t.Fatalf("hint = %v", err)
	}
	// Not for a known command that failed, an unknown one with no harness after it, an agent that was
	// started through the program and failed by itself, another kind of error, or no error.
	failed := errors.New("exit status 2")
	for _, c := range []struct {
		args []string
		err  error
	}{
		{[]string{"send", "claude", "hello"}, unknown},
		{[]string{"dari", "status"}, unknown},
		{[]string{"dari"}, unknown},
		{[]string{"dari", "claude", "--continue"}, unknown},
		{[]string{"wrap", "claude"}, failed},
	} {
		if got := WithAliasHint(root, c.args, c.err); got != c.err {
			t.Errorf("WithAliasHint(%v) = %v, want the error as it was", c.args, got)
		}
	}
	if WithAliasHint(root, []string{"wrap", "claude"}, nil) != nil {
		t.Error("a hint without an error")
	}
}

// `cdrop PROGRAM AGENT ...` starts the agent through that program, as it was typed, and shares it as
// `cdrop AGENT` does.
func TestAHarnessIsStartedThroughAnotherProgram(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude", "codex", "dari")
	root := NewRootCommand(BuildInfo{})
	through := func(args ...string) []string { return CommandArgs(root, args) }

	argv := agentRuns(t, 0, nil)
	if _, _, err := executeRoot(t, through("dari", "claude", "--continue", "--model", "codex")...); err != nil {
		t.Fatal(err)
	}
	if want := []string{"/opt/bin/dari", "claude", "--continue", "--model", "codex"}; !slices.Equal(*argv, want) {
		t.Fatalf("ran %q, want %q", *argv, want)
	}
	// What was typed is run: a launch command in the config is not put in front of it as well.
	t.Setenv("CONTEXT_DROP_LAUNCH_COMMAND", "dari {agent}")
	*argv = nil
	if _, _, err := executeRoot(t, through("dari", "codex", "resume", "--last")...); err != nil {
		t.Fatal(err)
	}
	if want := []string{"/opt/bin/dari", "codex", "resume", "--last"}; !slices.Equal(*argv, want) {
		t.Fatalf("ran %q, want %q", *argv, want)
	}
	t.Setenv("CONTEXT_DROP_LAUNCH_COMMAND", "")

	// Left as they are: this CLI's own commands, a program that is not on PATH, an agent's name that
	// is not right after the program, and a harness started by its own name.
	for _, args := range [][]string{
		{"send", "claude", "hello"}, {"start", "claude"}, {"help", "claude"}, {"wrap", "claude"},
		{"dari", "--profile", "work", "claude"}, {"dari"}, {"dari", "status"}, {"--json", "claude"},
	} {
		if got := LaunchThroughArgs(root, args); !slices.Equal(got, args) {
			t.Errorf("LaunchThroughArgs(%v) = %v, want it as it was", args, got)
		}
	}
	if got := through("claude", "--continue"); !slices.Equal(got, []string{"claude", "--continue"}) {
		t.Errorf("CommandArgs(claude --continue) = %v", got)
	}

	// It is on the org's network like any agent started here.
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
	f.procs[900] = agents.Process{PID: 900, PPID: 1, Command: "cdrop dari claude", Start: time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)}
	f.procs[901] = agents.Process{PID: 901, PPID: 900, Command: "dari claude", Start: time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)}
	f.mu.Unlock()
	var session string
	agentRuns(t, 0, func() {
		session = f.claude(t, 51, "11111111-aaaa", "/work/app")
		f.mu.Lock()
		p := f.procs[51]
		p.PPID = 901
		f.procs[51] = p
		f.mu.Unlock()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if slices.Contains(pool.AddedIDs(home)(), session) {
				return
			}
		}
		t.Errorf("the session was not added: %v", pool.AddedIDs(home)())
	})
	_, errOut, err := executeRoot(t, through("dari", "claude")...)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errOut, "This session will be shared with acme as laptop.") || !strings.Contains(errOut, "Shared as laptop/"+session) {
		t.Fatalf("stderr = %q, want %s shared and named", errOut, session)
	}
	if !isLauncher("cdrop dari claude --continue") || !isLauncher("/opt/bin/cdrop dari codex") || isLauncher("cdrop send claude hello") || isLauncher("cdrop dari status") {
		t.Fatal("isLauncher does not tell a launch through a program from another command")
	}
}

// An agent's entry in [launch_commands] is the command line for it, before the one for every kind.
func TestAHarnessStartedHereUsesItsOwnLaunchCommand(t *testing.T) {
	newFakeMachine(t, "darwin", "dari", "codex", "claude")
	path := useTempCLIConfig(t)
	if err := os.WriteFile(path, []byte("launch_command = \"dari {agent}\"\n\n[launch_commands]\ncodex = \"codex --yolo\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	argv := agentRuns(t, 0, nil)
	if _, _, err := executeRoot(t, "codex", "resume", "--last"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"/opt/bin/codex", "--yolo", "resume", "--last"}; !slices.Equal(*argv, want) {
		t.Fatalf("codex ran %q, want %q", *argv, want)
	}
	if _, _, err := executeRoot(t, "claude"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"/opt/bin/dari", "claude"}; !slices.Equal(*argv, want) {
		t.Fatalf("claude ran %q, want %q", *argv, want)
	}
}

// A config file that is not valid TOML stops `cdrop AGENT` and `cdrop start`, naming the line, rather
// than starting the agent some other way than it says.
func TestAnInvalidConfigStopsALaunch(t *testing.T) {
	newFakeMachine(t, "darwin", "claude", "tmux")
	path := useTempCLIConfig(t)
	if err := os.WriteFile(path, []byte("launch_in = tmux\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	argv := agentRuns(t, 0, nil)
	for _, args := range [][]string{{"claude"}, {"start", "claude", "--in", "tmux"}} {
		_, _, err := executeRoot(t, args...)
		if err == nil || !strings.Contains(err.Error(), "is not valid TOML") || !strings.Contains(err.Error(), "line 1") || *argv != nil {
			t.Fatalf("%v: err = %v, ran %q", args, err, *argv)
		}
	}
}

// Every command of this CLI is in agents.CLICommands, which is how a process's command line is told
// from one that starts an agent through a program of that name.
func TestTheAgentsPackageKnowsEveryCommand(t *testing.T) {
	root := NewRootCommand(BuildInfo{})
	for _, c := range root.Commands() {
		for _, name := range append([]string{c.Name()}, c.Aliases...) {
			if slices.Contains(agents.Kinds, name) || name == launchThrough {
				continue
			}
			if !slices.Contains(agents.CLICommands, name) {
				t.Errorf("agents.CLICommands has no %q", name)
			}
		}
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
	f.procs[900] = agents.Process{PID: 900, PPID: 1, Command: "cdrop claude -p hi", Start: time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)}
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

// A person who takes the agent's session off the network while it runs has decided: its next
// conversation is not put back on, though this command writes its own entry again at each look.
func TestAHarnessStartedHereSharesNothingMoreOnceItsSessionIsTakenOff(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude")
	server, token := orgToJoin(t)
	if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes", "--no-agents", "--no-daemon"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	home := filepath.Join(f.home, ".context-drop")
	oldSoon, oldLater := hereFollowSoon, hereFollowLater
	hereFollowSoon, hereFollowLater = 5*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { hereFollowSoon, hereFollowLater = oldSoon, oldLater })

	selfPID = func() int { return 900 }
	f.mu.Lock()
	f.procs[900] = agents.Process{PID: 900, PPID: 1, Command: "context-drop claude", Start: time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)}
	f.mu.Unlock()
	var first, next string
	agentRuns(t, 0, func() {
		first = f.claude(t, 51, "11111111-aaaa", "/work/app")
		f.mu.Lock()
		p := f.procs[51]
		p.PPID = 900
		f.procs[51] = p
		f.mu.Unlock()
		waitFor := func(id string) bool {
			for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
				if slices.Contains(pool.AddedIDs(home)(), id) {
					return true
				}
			}
			return false
		}
		if !waitFor(first) {
			t.Errorf("first session not added: %v", pool.AddedIDs(home)())
			return
		}
		// `unshare`: the session goes, and every process above it is stopped following, as it records.
		gone := func(pool.SharedProcess) bool { return true }
		f.mu.Lock()
		stop := []pool.SharedProcess{{PID: 51, Started: f.procs[51].Start, Session: first}, {PID: 900, Started: f.procs[900].Start, Session: first}}
		f.mu.Unlock()
		if err := pool.SaveShared(home, func(string) bool { return true }, time.Now(), pool.SharedChange{Remove: []string{first}, Unfollow: gone, Stop: stop}); err != nil {
			t.Error(err)
		}
		// Then a /clear: the same agent, a new session.
		next = f.claude(t, 51, "22222222-bbbb", "/work/app")
		f.mu.Lock()
		p = f.procs[51]
		p.PPID = 900
		f.procs[51] = p
		f.mu.Unlock()
		if waitFor(next) {
			t.Errorf("%s was shared after %s was taken off", next, first)
		}
	})
	_, errOut, err := executeRoot(t, "claude")
	if err != nil {
		t.Fatal(err)
	}
	if got := pool.AddedIDs(home)(); slices.Contains(got, next) || slices.Contains(got, first) {
		t.Fatalf("added %v after the run", got)
	}
	if !strings.HasSuffix(errOut, "Not shared: laptop/"+first+" was taken off the network while it ran.\n") {
		t.Fatalf("stderr = %q", errOut)
	}
}

// launchedClaude sets up a joined machine where this command is process 900 and looks for its
// session every gap, and returns a function that runs Claude Code session native as its child.
func launchedClaude(t *testing.T, gap time.Duration) (f *fakeMachine, home string, run func(native string) string) {
	t.Helper()
	f = newFakeMachine(t, "darwin", "claude")
	server, token := orgToJoin(t)
	if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes", "--no-agents", "--no-daemon"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	home = filepath.Join(f.home, ".context-drop")
	oldSoon, oldLater := hereFollowSoon, hereFollowLater
	hereFollowSoon, hereFollowLater = gap, gap
	t.Cleanup(func() { hereFollowSoon, hereFollowLater = oldSoon, oldLater })
	selfPID = func() int { return 900 }
	f.mu.Lock()
	f.procs[900] = agents.Process{PID: 900, PPID: 1, Command: "context-drop claude", Start: time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)}
	f.mu.Unlock()
	return f, home, func(native string) string {
		id := f.claude(t, 51, native, "/work/app")
		f.mu.Lock()
		p := f.procs[51]
		p.PPID = 900
		f.procs[51] = p
		f.mu.Unlock()
		return id
	}
}

// The daemon can add the agent's session, and a person take it off, between two of this command's
// looks: it never saw the session as its own. That is still the person's decision about this agent.
func TestAHarnessStartedHereSharesNothingMoreWhenItsSessionIsTakenOffBetweenLooks(t *testing.T) {
	f, home, run := launchedClaude(t, 300*time.Millisecond)
	var first, next string
	agentRuns(t, 0, func() {
		time.Sleep(50 * time.Millisecond) // the first look has been, and found nothing
		first = run("11111111-aaaa")
		live := func(string) bool { return true }
		if err := pool.SaveShared(home, live, time.Now(), pool.SharedChange{Add: []pool.AddedAgent{{ID: first}}}); err != nil { // the daemon
			t.Error(err)
		}
		gone := func(pool.SharedProcess) bool { return true }
		f.mu.Lock()
		stop := []pool.SharedProcess{{PID: 51, Started: f.procs[51].Start, Session: first}, {PID: 900, Started: f.procs[900].Start, Session: first}}
		f.mu.Unlock()
		if err := pool.SaveShared(home, live, time.Now(), pool.SharedChange{Remove: []string{first}, Unfollow: gone, Stop: stop}); err != nil { // unshare
			t.Error(err)
		}
		next = run("22222222-bbbb") // a /clear
		time.Sleep(time.Second)
	})
	_, errOut, err := executeRoot(t, "claude")
	if err != nil {
		t.Fatal(err)
	}
	if got := pool.AddedIDs(home)(); slices.Contains(got, next) {
		t.Fatalf("%s shared after %s was taken off: added %v", next, first, got)
	}
	if strings.Contains(errOut, "Shared as") || !strings.Contains(errOut, "Not shared: laptop/"+first+" was taken off the network while it ran.") {
		t.Fatalf("stderr = %q", errOut)
	}
}

// Resuming, with this command, a session taken off before is not taking it off while it ran: the
// agent's next conversation is shared as with any other launch.
func TestAHarnessStartedHereSharesAgainAfterAnEarlierUnshare(t *testing.T) {
	f, home, run := launchedClaude(t, 5*time.Millisecond)
	earlier := agents.MakeID(agents.Claude, "11111111-aaaa")
	live := func(string) bool { return true }
	if err := pool.SaveShared(home, live, time.Now().Add(-time.Hour), pool.SharedChange{Add: []pool.AddedAgent{{ID: earlier}}}); err != nil {
		t.Fatal(err)
	}
	if err := pool.SaveShared(home, live, time.Now().Add(-time.Hour), pool.SharedChange{Remove: []string{earlier}}); err != nil {
		t.Fatal(err)
	}
	_ = f
	var next string
	agentRuns(t, 0, func() {
		run("11111111-aaaa") // claude --resume
		time.Sleep(50 * time.Millisecond)
		next = run("22222222-bbbb") // then a /clear
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if slices.Contains(pool.AddedIDs(home)(), next) {
				return
			}
		}
		t.Errorf("%s not shared: added %v", next, pool.AddedIDs(home)())
	})
	_, errOut, err := executeRoot(t, "claude")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(errOut, "taken off") || !strings.Contains(errOut, "Shared as laptop/"+next) {
		t.Fatalf("stderr = %q", errOut)
	}
}

// A daemon from v0.19.0 removes a launcher's entry written while it scans, taking the launcher for a
// process that has ended. The launcher writes it back before each look, so its agent is still shared.
func TestAHarnessStartedHereIsSharedWhenADaemonDropsItsEntry(t *testing.T) {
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
	f.procs[900] = agents.Process{PID: 900, PPID: 1, Command: "context-drop claude", Start: time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)}
	f.mu.Unlock()
	var session string
	agentRuns(t, 0, func() {
		// The old daemon's scan takes the entry away before the agent has a session.
		dropped := func(p pool.SharedProcess) bool { return p.Launcher }
		if err := pool.SaveShared(home, func(string) bool { return true }, time.Now(), pool.SharedChange{Unfollow: dropped}); err != nil {
			t.Error(err)
		}
		// No check that the entry is gone: the launcher writes it back at its next look, which can come
		// before any check here.
		session = f.claude(t, 51, "11111111-aaaa", "/work/app")
		f.mu.Lock()
		p := f.procs[51]
		p.PPID = 900
		f.procs[51] = p
		f.mu.Unlock()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if slices.Contains(pool.AddedIDs(home)(), session) {
				return
			}
		}
		t.Errorf("the session was not added after the entry was dropped: added %v", pool.AddedIDs(home)())
	})
	_, errOut, err := executeRoot(t, "claude")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(pool.AddedIDs(home)(), session) || !strings.Contains(errOut, "Shared as laptop/"+session) {
		t.Fatalf("added %v, stderr %q; want %s shared and named", pool.AddedIDs(home)(), errOut, session)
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
	f.procs[900] = agents.Process{PID: 900, PPID: 1, Command: "cdrop claude -p hi", Start: time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)}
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
	f.procs[900] = agents.Process{PID: 900, PPID: 1, Command: "cdrop claude"} // no start time
	f.mu.Unlock()
	argv := agentRuns(t, 0, nil)
	_, errOut, err := executeRoot(t, "claude")
	if err != nil || len(*argv) != 1 {
		t.Fatalf("the agent still starts: ran %q, %v", *argv, err)
	}
	if !strings.Contains(errOut, "Not shared: could not read when this command started") || strings.Contains(errOut, "will be shared") {
		t.Fatalf("stderr = %q", errOut)
	}
	if procs, _ := pool.LoadProcesses(filepath.Join(f.home, ".context-drop")); len(procs) != 0 {
		t.Fatalf("following %+v with no start time to know the process by", procs)
	}
}

// Resuming an idle Codex thread hosted by the shared managed daemon with `cdrop codex --yolo resume <id>`
// passes every flag through and puts the thread on the org's network.
func TestCodexResumedHereOnTheManagedDaemonIsShared(t *testing.T) {
	f := newFakeMachine(t, "darwin", "codex")
	server, token := orgToJoin(t)
	if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes", "--no-agents"); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	runDaemon(t)
	org := joinTeammate(t, server, token)

	threadID := "01a23863-7edc-77c1-b234-c025e464361e"
	sessionID := agents.MakeID(agents.Codex, threadID)
	old := time.Now().Add(-time.Hour)
	rollout := f.path(filepath.Join(".codex", "sessions", "2026", "12", "02", "rollout-2026-12-02T11-00-00-"+threadID+".jsonl"))
	if err := os.MkdirAll(filepath.Dir(rollout), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rollout, []byte(`{"type":"session_meta","payload":{"id":"`+threadID+`","cwd":"/work/app","timestamp":"`+old.UTC().Format(time.RFC3339)+`"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(rollout, old, old); err != nil {
		t.Fatal(err)
	}
	lock := f.path(filepath.Join(".codex", "thread-writer-locks", threadID+".lock"))
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Now().Truncate(time.Second)
	selfPID = func() int { return 900 }
	f.mu.Lock()
	f.procs[300] = agents.Process{PID: 300, PPID: 1, Command: "/Users/u/.codex/bin/codex app-server --listen unix:// --managed-daemon", Start: old}
	f.procs[900] = agents.Process{PID: 900, PPID: 1, TTY: "/dev/ttys002", Command: "cdrop codex --yolo resume " + threadID, Start: now}
	f.open[lock] = []int{300}
	f.mu.Unlock()

	argv := agentRuns(t, 0, func() {
		f.mu.Lock()
		f.procs[901] = agents.Process{PID: 901, PPID: 900, TTY: "/dev/ttys002", Command: "/opt/bin/codex --yolo resume " + threadID, Start: now}
		f.cwds[901] = "/work/app"
		f.mu.Unlock()
		org.lists("laptop", "laptop/"+sessionID)
	})

	_, errOut, err := executeRoot(t, "codex", "--yolo", "resume", threadID)
	if err != nil {
		t.Fatalf("codex: %v\n%s", err, errOut)
	}
	if want := []string{"/opt/bin/codex", "--yolo", "resume", threadID}; !slices.Equal(*argv, want) {
		t.Fatalf("ran %q, want %q", *argv, want)
	}
}

// runHereWithClear starts `cdrop claude` with no daemon, gives its agent a session, then a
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

// A Pi that exits before its first message never saved a session: the last line says so, rather than
// that no session was found.
func TestAHarnessStartedHereSaysAnUnsavedSessionHadNothingToShare(t *testing.T) {
	f := newFakeMachine(t, "darwin", "pi")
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
	f.procs[900] = agents.Process{PID: 900, PPID: 1, Command: "cdrop pi", Start: time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)}
	f.mu.Unlock()
	placeholder := f.agent(51, "/work/app")
	f.mu.Lock()
	p := f.procs[51]
	p.PPID = 900
	f.procs[51] = p
	f.mu.Unlock()
	agentRuns(t, 0, func() {
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if slices.Contains(pool.AddedIDs(home)(), placeholder) {
				time.Sleep(50 * time.Millisecond)
				return
			}
		}
		t.Error("the placeholder was never added")
	})
	_, stderr, err := executeRoot(t, "pi")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stderr, placeholder) || !strings.Contains(stderr, "Not shared: Pi exited before it saved its session") {
		t.Fatalf("stderr = %q", stderr)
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

// `unshare` of the agent's session stops following the command that started it, for as long as it
// runs, so that command does not put itself back.
func TestUnshareStopsFollowingTheCommandThatStartedTheAgent(t *testing.T) {
	f, home, run := launchedClaude(t, 5*time.Millisecond)
	id := run("11111111-aaaa")
	if _, errOut, err := executeRoot(t, "share", id); err != nil {
		t.Fatalf("share: %v\n%s", err, errOut)
	}
	if _, errOut, err := executeRoot(t, "unshare", id); err != nil {
		t.Fatalf("unshare: %v\n%s", err, errOut)
	}
	f.mu.Lock()
	launcher := pool.SharedProcess{PID: 900, Started: f.procs[900].Start, Added: time.Now().UTC()}
	f.mu.Unlock()
	var stopped *pool.StoppedError
	if err := pool.FollowProcess(home, launcher); !errors.As(err, &stopped) || stopped.Session != id {
		t.Fatalf("FollowProcess of the launcher after unshare = %v, want it stopped by %s", err, id)
	}
	// Only the agent and the command that started it are recorded, not the shell or terminal above.
	raw, _ := os.ReadFile(pool.AddedPath(home))
	var file struct {
		Stopped []pool.SharedProcess `json:"stopped"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	var pids []int
	for _, p := range file.Stopped {
		pids = append(pids, p.PID)
	}
	slices.Sort(pids)
	if !slices.Equal(pids, []int{51, 900}) {
		t.Fatalf("stopped %v, want the agent and the launcher", pids)
	}
}

func TestALauncherIsKnownByItsCommand(t *testing.T) {
	for command, want := range map[string]bool{
		"context-drop claude --resume x":       true,
		"/Users/me/.local/bin/cdrop agy":       true,
		"/opt/bin/context-drop codex":          true,
		"context-drop list":                    false,
		"cdrop":                                false,
		"/bin/zsh -l":                          false,
		"/Applications/Rex.app/Contents/MacOS": false,
	} {
		if got := isLauncher(command); got != want {
			t.Errorf("isLauncher(%q) = %v, want %v", command, got, want)
		}
	}
}

// quietHere sets up a joined machine where this command is process 900, looks quickly, and takes the
// daemon to be running while follows says so. It returns the machine, the Context Drop home, a function
// that runs Claude Code session native as the command's child, and one that scans as the daemon does.
func quietHere(t *testing.T, follows func() bool) (home string, run func(native string) string, daemonScan func()) {
	t.Helper()
	f, home, run := launchedClaude(t, 5*time.Millisecond)
	oldQuiet, oldEvery, oldFollows, oldTerminal := hereQuietEvery, hereDaemonEvery, hereDaemonFollows, errIsTerminal
	hereQuietEvery, hereDaemonEvery, hereDaemonFollows = 5*time.Millisecond, 20*time.Millisecond, follows
	errIsTerminal = func(*cobra.Command) bool { return false }
	t.Cleanup(func() {
		hereQuietEvery, hereDaemonEvery, hereDaemonFollows, errIsTerminal = oldQuiet, oldEvery, oldFollows, oldTerminal
	})
	_ = f
	daemonScan = func() {
		ctx := context.Background()
		env, err := newEnv()
		if err != nil {
			t.Error(err)
			return
		}
		providers := allProviders()
		if err := pool.Follow(ctx, env, providers, agents.Discover(ctx, env, providers), home, time.Now()); err != nil {
			t.Error(err)
		}
	}
	return home, run, daemonScan
}

func waitAddedIn(home, id string, within time.Duration) bool {
	for deadline := time.Now().Add(within); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if slices.Contains(pool.AddedIDs(home)(), id) {
			return true
		}
	}
	return false
}

// With the daemon running, the command stops scanning once its agent's session is added: the daemon
// follows the agent to its next conversation, and the command names the one it ended on from what the
// daemon recorded.
func TestAHarnessStartedHereLeavesFollowingToARunningDaemon(t *testing.T) {
	home, run, daemonScan := quietHere(t, func() bool { return true })
	var first, second string
	agentRuns(t, 0, func() {
		first = run("11111111-aaaa")
		if !waitAddedIn(home, first, 5*time.Second) {
			t.Errorf("%s was not added: %v", first, pool.AddedIDs(home)())
			return
		}
		daemonScan()                  // the daemon notes the agent's own process
		second = run("22222222-bbbb") // /clear
		if waitAddedIn(home, second, 300*time.Millisecond) {
			t.Errorf("the command added %s itself while the daemon was running", second)
		}
		daemonScan()
		if !waitAddedIn(home, second, time.Second) {
			t.Errorf("the daemon did not add %s: %v", second, pool.AddedIDs(home)())
		}
		time.Sleep(50 * time.Millisecond) // a quiet look reads what the daemon recorded
	})
	_, stderr, err := executeRoot(t, "claude")
	if err != nil {
		t.Fatal(err)
	}
	i, j := strings.Index(stderr, "Shared as laptop/"+first+"\n"), strings.Index(stderr, "Shared as laptop/"+second+"\n")
	if i < 0 || j < i {
		t.Fatalf("stderr = %q, want %s, then %s", stderr, first, second)
	}
}

// When the daemon stops while the agent runs, the command looks for itself again, so a /clear after
// that is still shared.
func TestAHarnessStartedHereLooksAgainWhenTheDaemonStops(t *testing.T) {
	var running atomic.Bool
	running.Store(true)
	home, run, daemonScan := quietHere(t, running.Load)
	var second string
	agentRuns(t, 0, func() {
		first := run("11111111-aaaa")
		if !waitAddedIn(home, first, 5*time.Second) {
			t.Errorf("%s was not added: %v", first, pool.AddedIDs(home)())
			return
		}
		daemonScan()
		running.Store(false)
		second = run("22222222-bbbb") // /clear
		if !waitAddedIn(home, second, 5*time.Second) {
			t.Errorf("%s was not added after the daemon stopped: %v", second, pool.AddedIDs(home)())
		}
	})
	if _, _, err := executeRoot(t, "claude"); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(pool.AddedIDs(home)(), second) {
		t.Fatalf("added %v, want %s", pool.AddedIDs(home)(), second)
	}
}

// The daemon records the session a quiet command's agent moved on to on the agent's own process, or,
// when it cannot tie that process to one session (an app's, or one running two), on the command's own
// launcher entry, and either may lag behind the other. A quiet look takes the one added last, and never
// goes back to a session added before the one the agent is on.
func TestAQuietLookReadsTheSessionTheDaemonRecorded(t *testing.T) {
	started := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	at := func(minute int) time.Time { return time.Date(2026, 12, 1, 10, minute, 0, 0, time.UTC) }
	cases := []struct {
		name            string
		agent, launcher string // the session recorded on each entry; "" for no entry
		cur             string // the session the command last named
		want            string
	}{
		{name: "on the agent's process", agent: "cc-2", launcher: "cc-1", cur: "cc-1", want: "cc-2"},
		{name: "on the launcher only", launcher: "cc-2", cur: "cc-1", want: "cc-2"},
		{name: "on the launcher, agent entry behind", agent: "cc-1", launcher: "cc-2", cur: "cc-1", want: "cc-2"},
		{name: "two moves between looks, agent entry behind", agent: "cc-2", launcher: "cc-3", cur: "cc-1", want: "cc-3"},
		{name: "two moves between looks, launcher behind", agent: "cc-3", launcher: "cc-2", cur: "cc-1", want: "cc-3"},
		{name: "never back to an earlier session", agent: "cc-3", launcher: "cc-2", cur: "cc-3", want: ""},
		{name: "nothing new", agent: "cc-1", launcher: "cc-1", cur: "cc-1", want: ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			var procs []pool.SharedProcess
			if c.agent != "" {
				procs = append(procs, pool.SharedProcess{PID: 51, Started: started, Session: c.agent})
			}
			if c.launcher != "" {
				procs = append(procs, pool.SharedProcess{PID: 900, Started: started, Session: c.launcher, Launcher: true})
			}
			data, err := json.Marshal(map[string]any{
				"agents":    []pool.AddedAgent{{ID: "cc-1", Added: at(1)}, {ID: "cc-2", Added: at(2)}, {ID: "cc-3", Added: at(3)}},
				"processes": procs,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(pool.AddedPath(home), data, 0o600); err != nil {
				t.Fatal(err)
			}
			l := &launch{kind: agents.Claude, home: home, at: time.Now(), before: map[string]bool{}, agentPID: 51,
				self: pool.SharedProcess{PID: 900, Started: started}}
			l.saw(c.cur)
			if got := l.quietLook(); got != c.want {
				t.Fatalf("quietLook = %q, want %q", got, c.want)
			}
			if got := l.quietLook(); got != "" {
				t.Fatalf("a second look = %q, want nothing new", got)
			}
		})
	}
}

// countingProvider is a Codex whose sessions are list, and which counts the scans that read them.
type countingProvider struct {
	mu    sync.Mutex
	list  []agents.Session
	scans int
}

func (p *countingProvider) Kind() string { return agents.Codex }
func (p *countingProvider) Discover(context.Context, *agents.Env) ([]agents.Session, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.scans++
	return slices.Clone(p.list), nil
}
func (p *countingProvider) Transcript(context.Context, *agents.Env, agents.Session) ([]agents.Message, error) {
	return nil, nil
}
func (p *countingProvider) Send(context.Context, *agents.Env, agents.Session, string, agents.SendOptions) error {
	return nil
}

// A command that started a server-held agent looks for its sessions for as long as the agent runs.
// When the daemon has just scanned, it claims from that scan instead of scanning the machine again;
// with no recent scan, or one that could not read this harness, it scans for itself.
func TestAServerHeldAgentClaimsFromTheDaemonsScan(t *testing.T) {
	ctx := context.Background()
	l, env := serverHeld(t, "/work/app")
	codex := &countingProvider{}
	oldEnv, oldProviders := newEnv, allProviders
	newEnv = func() (*agents.Env, error) { return env, nil }
	allProviders = func() []agents.Provider { return []agents.Provider{codex} }
	t.Cleanup(func() { newEnv, allProviders = oldEnv, oldProviders })
	writeScan := func(at time.Time, failed []string, idx agents.Index) {
		t.Helper()
		data, err := json.Marshal(map[string]any{"at": at, "sessions": idx.Sessions, "failed": failed})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pool.ScanPath(l.home), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeScan(time.Now(), nil, threads("/work/app", "cx-old", "cx-first"))
	if id := followHereOnce(ctx, l); id != "cx-first" || codex.scans != 0 {
		t.Fatalf("from a recent scan: claimed %q with %d scans of its own, want cx-first and none", id, codex.scans)
	}
	codex.list = threads("/work/app", "cx-old", "cx-first", "cx-second").Sessions
	writeScan(time.Now().Add(-time.Minute), nil, threads("/work/app", "cx-old", "cx-first"))
	if id := followHereOnce(ctx, l); id != "cx-second" || codex.scans != 1 {
		t.Fatalf("from an old scan: claimed %q with %d scans of its own, want cx-second and one", id, codex.scans)
	}
	codex.list = threads("/work/app", "cx-old", "cx-first", "cx-second", "cx-third").Sessions
	writeScan(time.Now(), []string{agents.Codex}, threads("/work/app", "cx-old", "cx-first", "cx-second"))
	if id := followHereOnce(ctx, l); id != "cx-third" || codex.scans != 2 {
		t.Fatalf("from a scan that could not read Codex: claimed %q with %d scans of its own, want cx-third and two", id, codex.scans)
	}
}
