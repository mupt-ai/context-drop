package local

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/agents"
)

type starterStub struct {
	machineStub
	started []agentapi.LocalStart
}

func (m *starterStub) Start(_ context.Context, in agentapi.LocalStart) (agentapi.StartResult, error) {
	m.started = append(m.started, in)
	return agentapi.StartResult{ID: "laptop/cc-0000000a", Status: "registered"}, nil
}

func TestStartsInOnlyProbesOnRequest(t *testing.T) {
	paths := []string{"/work", "/slow", "/other"}
	in := agentapi.LocalStartsIn{Origin: &agentapi.Origin{Machine: "agent-ops"}}
	shared := Shared{AllowStart: []string{agentapi.StartOrg}, Folders: func() []string { return paths }}
	place, err := shared.StartsIn(t.Context(), in)
	if err != nil || !slices.Equal(place.Folders, paths) || place.FolderDetails != nil {
		t.Fatalf("default starts_in = %+v, %v", place, err)
	}

	// Simulate a blocked stat that cannot observe cancellation.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	defer close(release)
	stat := func(path string) (agentapi.FolderInfo, bool) {
		if path == "/slow" {
			cancel()
			<-release
		}
		return agentapi.FolderInfo{Path: path, Exists: true}, true
	}
	if got := folderDetails(ctx, in, paths, func(string) (agentapi.FolderInfo, bool) {
		panic("folder probed without details requested")
	}); got != nil {
		t.Fatalf("default folder details = %+v", got)
	}
	in.Details = true
	done := make(chan []agentapi.FolderInfo, 1)
	go func() { done <- folderDetails(ctx, in, paths, stat) }()
	select {
	case got := <-done:
		if !slices.Equal(got, []agentapi.FolderInfo{{Path: paths[0], Exists: true}}) {
			t.Fatalf("details before cancellation = %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked probe held up the reply")
	}
}

func TestStartsInChecksGrantedFoldersLive(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	git := func(dir string, args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	mkdir := func(path string) string {
		t.Helper()
		if err := os.Mkdir(path, 0755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	repo := mkdir(filepath.Join(root, "project"))
	git(repo, "init", "-q")
	git(repo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-qm", "Initial commit")
	git(repo, "remote", "add", "origin", "git@github.com:org/project.git")
	worktree := filepath.Join(root, "worktree")
	git(repo, "worktree", "add", "--detach", worktree)
	subdir := mkdir(filepath.Join(repo, "private-subdir"))
	local := mkdir(filepath.Join(root, "local"))
	git(local, "init", "-q")
	git(local, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-qm", "Initial commit")
	git(repo, "-c", "protocol.file.allow=always", "submodule", "add", local, "module")
	module := filepath.Join(repo, "module")
	git(module, "remote", "set-url", "origin", "ssh://git@github.com:22/other/module.git")
	plain := mkdir(filepath.Join(root, "plain"))
	missing := filepath.Join(root, "missing")
	alias := filepath.Join(root, "linked")
	if err := os.Symlink(repo, alias); err != nil {
		t.Fatal(err)
	}
	ops := &agentapi.Origin{Machine: "agent-ops", Agent: "agent-ops/pi-0a1b2c3d"}
	paths := []string{repo, worktree, subdir, local, module, plain, missing, alias}
	shared := Shared{Machine: "desk", AllowStart: []string{ops.Agent}, StartIn: func(who string) []string {
		if who == ops.Agent {
			return paths
		}
		t.Fatalf("looked up grants for %s", who)
		return nil
	}}
	want := []agentapi.FolderInfo{
		{Path: repo, Exists: true, Repo: "org/project"}, {Path: worktree, Exists: true, Repo: "org/project"},
		{Path: subdir, Exists: true, NoOrigin: true}, {Path: local, Exists: true, NoOrigin: true},
		{Path: module, Exists: true, Repo: "other/module"}, {Path: plain, Exists: true, NoOrigin: true},
		{Path: missing}, {Path: alias, Exists: true, Repo: "org/project"},
	}
	check := func() {
		t.Helper()
		place, err := shared.StartsIn(context.Background(), agentapi.LocalStartsIn{Origin: ops, Details: true})
		if err != nil || !place.Named || !slices.Equal(place.Folders, paths) || !slices.Equal(place.FolderDetails, want) {
			t.Fatalf("starts_in = %+v, %v; want named %v with details %+v", place, err, paths, want)
		}
	}
	check()
	git(repo, "remote", "set-url", "origin", "https://user:secret@github.com/new/project.git?token=secret")
	if err := os.Remove(plain); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DIR", filepath.Join(repo, ".git"))
	t.Setenv("GIT_WORK_TREE", repo)
	want[0].Repo, want[1].Repo, want[7].Repo = "new/project", "new/project", "new/project"
	want[5] = agentapi.FolderInfo{Path: plain}
	check()
	if _, err := shared.StartsIn(context.Background(), agentapi.LocalStartsIn{Origin: &agentapi.Origin{Machine: "agent-other"}}); errCode(err) != "forbidden" {
		t.Fatalf("starts_in for ungranted agent: %v", err)
	}
}

func TestStartsInSkipsRootAndBoundsSlowGit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell stub and the Unix root")
	}
	root := t.TempDir()
	alias := filepath.Join(root, "root-alias")
	if err := os.Symlink("/", alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(root, "git-log")
	t.Setenv("GIT_LOG", log)
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(root, "git"), []byte("#!/bin/sh\nprintf '%s\\n' \"$2\" >> \"$GIT_LOG\"\nexec sleep 30\n"), 0755); err != nil {
		t.Fatal(err)
	}
	paths := []string{"/", alias, root, filepath.Join(root, "missing")}
	shared := Shared{Machine: "desk", AllowStart: []string{agentapi.StartOrg}, Folders: func() []string { return paths }}
	start := time.Now()
	place, err := shared.StartsIn(context.Background(), agentapi.LocalStartsIn{Origin: &agentapi.Origin{Machine: "agent-ops"}, Details: true})
	want := []agentapi.FolderInfo{{Path: "/", Exists: true}, {Path: alias, Exists: true}, {Path: root, Exists: true}, {Path: paths[3]}}
	if err != nil || time.Since(start) > 4*time.Second || place.Named || !slices.Equal(place.Folders, paths) || !slices.Equal(place.FolderDetails, want) {
		t.Fatalf("starts_in = %+v, %v after %s; want shared paths with %+v", place, err, time.Since(start), want)
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	if called, err := os.ReadFile(log); err != nil || string(called) != real+"\n" {
		t.Fatalf("git probed %q, %v; want only %q", called, err, real)
	}

	t.Run("Git budget expires on the first folder", func(t *testing.T) {
		paths = []string{root, paths[3], alias}
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		place, err := shared.StartsIn(ctx, agentapi.LocalStartsIn{Origin: &agentapi.Origin{Machine: "agent-ops"}, Details: true})
		want := []agentapi.FolderInfo{{Path: root, Exists: true}, {Path: paths[1]}, {Path: alias, Exists: true}}
		if err != nil || !slices.Equal(place.FolderDetails, want) {
			t.Fatalf("starts_in = %+v, %v; want disk status for every folder: %+v", place, err, want)
		}
		if called, err := os.ReadFile(log); err != nil || string(called) != strings.Repeat(real+"\n", 2) {
			t.Fatalf("git log = %q, %v; expected one more probe of %q", called, err, real)
		}
	})
}

func TestOriginRepo(t *testing.T) {
	for remote, want := range map[string]string{
		"git@github.com:org/repo.git":                     "org/repo",
		"ssh://git@github.com:22/org/repo.git":            "org/repo",
		"https://secret@github.com/org/repo.git?q=secret": "org/repo",
		"https://github.com/org/repo.git/":                "org/repo",
		"git@[::1]:org/repo.git":                          "org/repo",
		"file:///org/repo.git":                            "",
		"C:/org/repo.git":                                 "",
		"/org/repo.git":                                   "",
		"org/repo.git":                                    "",
		"https://github.com/org/repo/extra":               "",
		"https://github.com/org/%0arepo.git":              "",
		"git@github.com:../repo.git":                      "",
		"https://github.com/org/repo\nsecret":             "",
	} {
		if got := originRepo(remote); got != want {
			t.Errorf("originRepo(%q) = %q, want %q", remote, got, want)
		}
	}
}

func TestStartTakesOnlyWhoTheMachineAllows(t *testing.T) {
	ctx := context.Background()
	mine := &agentapi.Origin{Machine: "desk", SameOwner: true, Owner: "u_me"}
	ada := &agentapi.Origin{Machine: "ada-mbp", Owner: "u_ada"}
	bob := &agentapi.Origin{Machine: "bob-mbp", Owner: "u_bob"}
	// A hire made since agents had sessions of their own, and one its name made before.
	ops := &agentapi.Origin{Machine: "agent-ops", Agent: "agent-ops/pi-0a1b2c3d"}
	named := &agentapi.Origin{Machine: "agent-ops", Agent: "agent-ops/pi-0f0f0f0f", ByName: true}
	for _, tc := range []struct {
		name   string
		allow  []string
		origin *agentapi.Origin
		want   string // error code, or "" for started; "folder" is a hire let in, and given no folder
	}{
		{"nobody by default", nil, mine, "forbidden"},
		{"the org", []string{agentapi.StartOrg}, bob, ""},
		{"my machines, mine", []string{agentapi.StartMine}, mine, ""},
		{"my machines, someone else's", []string{agentapi.StartMine}, ada, "forbidden"},
		{"a person, theirs", []string{"u_ada"}, ada, ""},
		{"a person, someone else's", []string{"u_ada"}, bob, "forbidden"},
		{"a machine, it", []string{"bob-mbp"}, bob, ""},
		{"a machine, another", []string{"bob-mbp"}, ada, "forbidden"},
		{"several", []string{"u_ada", "bob-mbp"}, bob, ""},
		{"a machine named org, it", []string{"machine:org"}, &agentapi.Origin{Machine: "org"}, ""},
		{"a machine named org, another", []string{"machine:org"}, bob, "forbidden"},
		{"my machines, a machine named mine", []string{agentapi.StartMine}, &agentapi.Origin{Machine: "mine"}, "forbidden"},
		{"a mod or Slack", []string{agentapi.StartOrg}, &agentapi.Origin{}, "forbidden"},
		{"an old server", []string{agentapi.StartOrg}, nil, "forbidden"},
		{"a hire, by its ID", []string{ops.Agent}, ops, "folder"},
		{"a hire, by the ID of another made under its name", []string{"agent-ops/pi-99999999"}, ops, "forbidden"},
		{"a hire, by its machine alone", []string{"agent-ops"}, ops, "forbidden"},
		{"the hire its name made, by its machine alone", []string{"agent-ops"}, named, "folder"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := &starterStub{}
			// Who may message the machine has no say: the list alone decides.
			shared := Shared{Local: local, Machine: "laptop", Accept: agentapi.AcceptNone, AllowStart: tc.allow}
			_, err := shared.Start(ctx, agentapi.LocalStart{Kind: "claude", Origin: tc.origin})
			if errCode(err) != tc.want {
				t.Fatalf("Start: %v, want code %q", err, tc.want)
			}
			if started := len(local.started) == 1; started != (tc.want == "") {
				t.Fatalf("started = %d", len(local.started))
			}
		})
	}
}

// tmuxMachine is a machine whose tmux opens every new pane as %9 and runs nothing in it, so the agent
// never appears. ran is every command it was asked to run.
func tmuxMachine(t *testing.T, m Machine) (Machine, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var ran []string
	home := t.TempDir()
	m.NewEnv = func() (*agents.Env, error) {
		return &agents.Env{
			Home:      home,
			Getenv:    func(string) string { return "" },
			Processes: func(context.Context) (map[int]agents.Process, error) { return map[int]agents.Process{}, nil },
			Run: func(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
				mu.Lock()
				ran = append(ran, strings.Join(append([]string{name}, args...), " "))
				mu.Unlock()
				if name == "tmux" && len(args) > 0 && (args[0] == "new-window" || args[0] == "split-window") {
					return []byte("%9\twork\t1\n"), nil
				}
				return nil, nil
			},
		}, nil
	}
	m.Providers = func() []agents.Provider {
		return slices.DeleteFunc(agents.Providers(), func(p agents.Provider) bool { return p.Kind() != agentapi.Claude })
	}
	return m, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(ran)
	}
}

func TestStartUsesTheCallersOptionsOverTheMachinesOwn(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	own := Machine{Name: "devbox", LaunchIn: "herdr", LaunchCommand: "own {agent}", StartTimeout: 20 * time.Millisecond}

	m, ran := tmuxMachine(t, own)
	appear := 30 * time.Millisecond
	opts := agentapi.StartOptions{In: "tmux", Command: "dari {agent}", Session: "work", Args: []string{"--model", "opus"}, Timeout: &appear}
	res, err := m.Start(ctx, agentapi.LocalStart{Kind: "claude", Dir: dir, Name: "fix", StartOptions: opts})
	if err != nil || res.Status != agentapi.LaunchNotRegistered {
		t.Fatalf("start = %+v, %v", res, err)
	}
	want := "tmux new-window -t work: -n fix -c " + dir + " -P -F #{pane_id}\t#{session_name}\t#{window_index} -- dari claude --model opus"
	if !slices.Contains(ran(), want) {
		t.Fatalf("ran %q, want %q", ran(), want)
	}
	if res.Session != "work" {
		t.Fatalf("started in session %q", res.Session)
	}

	// --timeout 0 does not wait, as it does not on the caller's own machine, rather than taking the
	// machine's own wait.
	slow := own
	slow.StartTimeout = time.Minute
	m, _ = tmuxMachine(t, slow)
	zero := time.Duration(0)
	start := time.Now()
	res, err = m.Start(ctx, agentapi.LocalStart{Kind: "claude", Dir: dir, StartOptions: agentapi.StartOptions{In: "tmux", Timeout: &zero}})
	if err != nil || res.Status != agentapi.LaunchStarted || time.Since(start) > 10*time.Second {
		t.Fatalf("start --timeout 0 = %+v, %v after %s", res, err, time.Since(start))
	}

	// Left out, they are the machine's own: its launch_command, and here its tmux.
	own.LaunchIn = "tmux"
	m, ran = tmuxMachine(t, own)
	res, err = m.Start(ctx, agentapi.LocalStart{Kind: "claude", Dir: dir, Name: "fix"})
	if err != nil || !slices.ContainsFunc(ran(), func(c string) bool { return strings.HasSuffix(c, "-- own claude") }) {
		t.Fatalf("start = %+v, %v; ran %q", res, err, ran())
	}

	// An app needs someone at the machine to start the agent, so nothing is opened.
	m, ran = tmuxMachine(t, own)
	if _, err := m.Start(ctx, agentapi.LocalStart{Kind: "claude", Dir: dir, StartOptions: agentapi.StartOptions{In: "desktop"}}); errCode(err) != "bad_request" || len(ran()) != 0 {
		t.Fatalf("start --in desktop: %v; ran %q", err, ran())
	}
}

// A name from a machine's list of sessions has to be one a start there can use: the list is of the
// multiplexer the machine starts agents in, or of the one the caller names as it would for a start.
func TestAMachineListsTheSessionsOfTheMultiplexerItStartsAgentsIn(t *testing.T) {
	ctx := context.Background()
	m := Machine{Name: "devbox", LaunchIn: "rex", NewEnv: func() (*agents.Env, error) {
		return &agents.Env{
			Getenv: func(key string) string { return map[string]string{"CONTEXT_DROP_REX_BIN": "rex"}[key] },
			Run: func(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
				switch name {
				case "rex":
					return []byte(`{"sessions":[{"session_id":"session:1","label":"evals"}]}`), nil
				case "tmux":
					return []byte("work\t$0\n"), nil
				}
				return nil, fmt.Errorf("%s is not installed", name)
			},
		}, nil
	}}
	// Sessions asked for with --in are still told apart from the ones a plain start opens an agent in.
	for in, want := range map[string]agentapi.SessionsResult{
		"":     {Mux: "rex", StartsIn: "rex", Sessions: []agentapi.MuxSession{{Name: "evals", ID: "session:1"}}},
		"TMUX": {Mux: "tmux", StartsIn: "rex", Sessions: []agentapi.MuxSession{{Name: "work", ID: "$0"}}},
	} {
		if got, err := m.Sessions(ctx, agentapi.LocalSessions{In: in}); err != nil || got.Mux != want.Mux || got.StartsIn != want.StartsIn || !slices.Equal(got.Sessions, want.Sessions) {
			t.Errorf("sessions --in %q = %+v, %v, want %+v", in, got, err, want)
		}
	}
	// An app has no sessions to name.
	if _, err := m.Sessions(ctx, agentapi.LocalSessions{In: "desktop"}); errCode(err) != "bad_request" {
		t.Errorf("sessions --in desktop: %v", err)
	}
}

func TestTheServerWaitsForALongerStartWithinTheClientsTimeout(t *testing.T) {
	if agentapi.StartWaitFor(0) != agentapi.StartWait || agentapi.StartWaitFor(30*time.Second) != agentapi.StartWait {
		t.Fatalf("the default minute waits %s", agentapi.StartWaitFor(0))
	}
	if got := agentapi.StartWaitFor(5 * time.Minute); got != 7*time.Minute {
		t.Fatalf("a 5m start waits %s", got)
	}
	// The server writes its answer a minute after its wait at the latest, and a Client gives up at 16.
	if got := agentapi.StartWaitFor(time.Hour); got != agentapi.StartWaitFor(agentapi.MaxStartTimeout) || got+time.Minute >= 16*time.Minute {
		t.Fatalf("an hour's start waits %s", got)
	}
}

func TestAReplyIsTheOneToThisSendNotAnEarlierIdenticalOne(t *testing.T) {
	old := []agentapi.Entry{{Type: "user", Text: "fix the build"}, {Type: "assistant", Text: "old answer"}}
	if n := CountSent(old, "fix  the build"); n != 1 {
		t.Fatalf("count = %d", n)
	}
	// Sent again, but not answered: the earlier answer is not the reply.
	asked := append(slices.Clone(old), agentapi.Entry{Type: "user", Text: "[context-drop] fix the build"})
	if got, ok := ReplyAfter(asked, "fix the build", 1); ok {
		t.Fatalf("took %+v for the reply", got)
	}
	if _, ok := ReplyAfter(old, "fix the build", 1); ok {
		t.Fatal("took an earlier answer")
	}
	answered := append(slices.Clone(asked), agentapi.Entry{Type: "assistant", Text: "new answer"})
	if got, ok := ReplyAfter(answered, "fix the build", 1); !ok || got[len(got)-1].Text != "new answer" {
		t.Fatalf("reply = %+v, %v", got, ok)
	}
	if got, ok := ReplyAfter(old, "fix the build", 0); !ok || len(got) != 2 {
		t.Fatalf("Reply with nothing earlier = %+v, %v", got, ok)
	}
}

func TestWhatASessionHeldBeforeThePromptIsCountedOrTheStartFails(t *testing.T) {
	held := []agentapi.Entry{{Type: "user", Text: "fix the build"}, {Type: "assistant", Text: "done"}}
	if n, err := priorSent(held, "fix the build", nil); n != 1 || err != nil {
		t.Fatalf("held = %d, %v", n, err)
	}
	// No transcript file yet is a new session, which holds nothing.
	if n, err := priorSent(nil, "fix the build", fmt.Errorf("read transcript: %w", fs.ErrNotExist)); n != 0 || err != nil {
		t.Fatalf("new session = %d, %v", n, err)
	}
	// Any other failure is not "nothing": the start must not send the prompt on it.
	if _, err := priorSent(nil, "fix the build", errors.New("permission denied")); err == nil {
		t.Fatal("an unreadable transcript counted as empty")
	}
}

func TestASessionHoldingSomethingFromBeforeItsLaunchWasResumed(t *testing.T) {
	began := time.Date(2026, 12, 3, 10, 0, 5, 400e6, time.UTC)
	at := func(d time.Duration) string { return began.Add(d).Format(time.RFC3339Nano) }
	const prompt = "fix the build"
	for name, c := range map[string]struct {
		entries []agentapi.Entry
		want    bool
	}{
		"nothing yet":      {nil, false},
		"only this launch": {[]agentapi.Entry{{Type: "user", Text: prompt, Time: at(2 * time.Second)}, {Type: "assistant", Text: "done", Time: at(3 * time.Second)}}, false},
		// An agent that records whole seconds stamps its first line in the second the launch began.
		"the same second": {[]agentapi.Entry{{Type: "user", Text: prompt, Time: began.Truncate(time.Second).Format(time.RFC3339)}}, false},
		// Antigravity stores a prompt with no time: a new session's is still its own.
		"an undated prompt":           {[]agentapi.Entry{{Type: "user", Text: prompt}, {Type: "assistant", Text: "done", Time: at(3 * time.Second)}}, false},
		"an earlier turn":             {[]agentapi.Entry{{Type: "user", Text: prompt, Time: at(-time.Hour)}, {Type: "user", Text: prompt, Time: at(2 * time.Second)}}, true},
		"undated, asked twice":        {[]agentapi.Entry{{Type: "user", Text: prompt}, {Type: "assistant", Text: "old answer"}, {Type: "user", Text: prompt}}, true},
		"undated, opens with another": {[]agentapi.Entry{{Type: "user", Text: "hello"}, {Type: "assistant", Text: "hi"}, {Type: "user", Text: prompt}}, true},
	} {
		if got := heldBefore(c.entries, prompt, began); got != c.want {
			t.Errorf("%s: heldBefore = %v", name, got)
		}
	}
}

// A hire starts agents only in the folders this machine's owner named for it, or with none
// named the folders the machine shares, and nowhere when there are neither. The agent it starts asks
// nobody for permission, since nobody is at its terminal. Another machine's start is neither kept to
// folders nor started that way.
func TestAHireStartsAgentsInItsFoldersWithoutPermissionPrompts(t *testing.T) {
	ctx, home, root := context.Background(), t.TempDir(), t.TempDir()
	mk := func(parts ...string) string {
		dir := filepath.Join(append([]string{root}, parts...)...)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	app, sub, other, shared := mk("app"), mk("app", "api"), mk("other"), mk("shared")
	if err := os.Symlink(other, filepath.Join(app, "out")); err != nil {
		t.Fatal(err)
	}
	ops := &agentapi.Origin{Machine: "agent-ops", Agent: "agent-ops/pi-0a1b2c3d"}
	for _, tc := range []struct {
		name    string
		named   []string
		shares  []string
		command string
		origin  *agentapi.Origin
		dir     string
		code    string // an error's code, or "" for started
		ran     string // how the command that opened the pane ends
	}{
		{name: "in a folder it was given", named: []string{app}, origin: ops, dir: app, ran: "-c " + app + " -P -F #{pane_id}\t#{session_name}\t#{window_index} -- claude --dangerously-skip-permissions"},
		{name: "below one", named: []string{app}, origin: ops, dir: sub, ran: "-- claude --dangerously-skip-permissions"},
		{name: "no folder named: the first", named: []string{app, other}, origin: ops, ran: "-c " + app + " -P -F #{pane_id}\t#{session_name}\t#{window_index} -- claude --dangerously-skip-permissions"},
		{name: "outside them", named: []string{app}, origin: ops, dir: other, code: "folder"},
		{name: "out of them by a link", named: []string{app}, origin: ops, dir: filepath.Join(app, "out"), code: "folder"},
		{name: "out of them by ..", named: []string{app}, origin: ops, dir: app + "/../other", code: "folder"},
		{name: "anywhere", named: []string{"/"}, origin: ops, dir: other, ran: "-- claude --dangerously-skip-permissions"},
		{name: "none named: the folders the machine shares", shares: []string{shared}, origin: ops, dir: shared, ran: "-- claude --dangerously-skip-permissions"},
		{name: "none named, and outside the shared ones", shares: []string{shared}, origin: ops, dir: app, code: "folder"},
		{name: "no folders at all", origin: ops, dir: app, code: "folder"},
		{name: "a command that already says how it asks", named: []string{app}, command: "claude --permission-mode plan", origin: ops, dir: app, ran: "-- claude --permission-mode plan"},
		{name: "another machine, anywhere and as the machine starts agents", named: []string{app}, origin: &agentapi.Origin{Machine: "desk"}, dir: other, ran: "-c " + other + " -P -F #{pane_id}\t#{session_name}\t#{window_index} -- claude"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := SetStartFolders(home, ops.Agent, tc.named); err != nil {
				t.Fatal(err)
			}
			m, ran := tmuxMachine(t, Machine{Name: "laptop", LaunchIn: "tmux", LaunchCommand: tc.command, StartTimeout: 20 * time.Millisecond})
			s := Shared{Local: m, Machine: "laptop", AllowStart: []string{agentapi.StartOrg}, StartIn: StartFolders(home), Folders: func() []string { return tc.shares }}
			_, err := s.Start(ctx, agentapi.LocalStart{Kind: "claude", Dir: tc.dir, Origin: tc.origin})
			if errCode(err) != tc.code {
				t.Fatalf("Start: %v, want code %q", err, tc.code)
			}
			opened := slices.ContainsFunc(ran(), func(c string) bool { return strings.HasPrefix(c, "tmux new-") })
			if tc.code != "" {
				if opened {
					t.Fatalf("it was refused, and still ran %q", ran())
				}
				return
			}
			if !slices.ContainsFunc(ran(), func(c string) bool { return strings.HasSuffix(c, tc.ran) }) {
				t.Fatalf("ran %q, want one ending %q", ran(), tc.ran)
			}
		})
	}
}

// A launcher is run by the machine from its own PATH, straight before the agent's kind and its flags, and
// one the machine does not have refuses the start before any pane opens: the agent is never started
// another way. A hire's start through it still gets the flag that asks nobody.
func TestAMachineStartsAnAgentThroughTheLauncherNamedOrNotAtAll(t *testing.T) {
	ctx, dir, bin := context.Background(), t.TempDir(), t.TempDir()
	dari := filepath.Join(bin, "dari")
	if err := os.WriteFile(dari, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	withDari := func(m Machine, path string) Machine {
		newEnv := m.NewEnv
		m.NewEnv = func() (*agents.Env, error) {
			env, err := newEnv()
			if err == nil {
				env.Getenv = func(k string) string {
					if k == "CONTEXT_DROP_DARI_BIN" {
						return path
					}
					return ""
				}
			}
			return env, err
		}
		return m
	}
	// The machine's own launch command is no stand-in for the launcher named.
	own := Machine{Name: "laptop", LaunchIn: "tmux", LaunchCommand: "own {agent}", StartTimeout: 20 * time.Millisecond}

	m, ran := tmuxMachine(t, own)
	m = withDari(m, dari)
	s := Shared{Local: m, Machine: "laptop", AllowStart: []string{agentapi.StartOrg}, StartIn: func(string) []string { return []string{dir} }}
	_, err := s.Start(ctx, agentapi.LocalStart{Kind: "claude", Dir: dir, Origin: &agentapi.Origin{Machine: "agent-ops", Agent: "agent-ops/pi-0a1b2c3d"},
		StartOptions: agentapi.StartOptions{Launcher: agentapi.Dari, LauncherArgs: []string{"--private"}}})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if want := "-- " + dari + " claude --private --dangerously-skip-permissions"; !slices.ContainsFunc(ran(), func(c string) bool { return strings.HasSuffix(c, want) }) {
		t.Fatalf("ran %q, want one ending %q", ran(), want)
	}

	m, ran = tmuxMachine(t, own)
	m = withDari(m, filepath.Join(bin, "missing"))
	_, err = m.Start(ctx, agentapi.LocalStart{Kind: "pi", Dir: dir, StartOptions: agentapi.StartOptions{Launcher: agentapi.Dari, LauncherArgs: []string{"--local"}}})
	if errCode(err) != "launcher_missing" || len(ran()) != 0 {
		t.Fatalf("Start with no dari: %v; ran %q", err, ran())
	}
}

// What a hire may give the agents it starts is the machine owner's say: a launcher and its
// local-model flag always, other words only where the owner let it, a command line never, and nothing
// beside a local-model flag whatever the owner said. The owner lets an agent by its full ID, or by its
// machine's name only the agent its name made. Another machine's start is as it was.
func TestAHiresLaunchWordsAreTheMachineOwnersSay(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	ops, desk := &agentapi.Origin{Machine: "agent-ops", Agent: "agent-ops/pi-0a1b2c3d"}, &agentapi.Origin{Machine: "desk"}
	named := &agentapi.Origin{Machine: "agent-ops", Agent: "agent-ops/pi-0f0f0f0f", ByName: true}
	for _, tc := range []struct {
		name   string
		opts   agentapi.StartOptions
		origin *agentapi.Origin
		args   bool   // the owner let ops give arguments, by its full ID
		byName bool   // the owner let agent-ops give arguments, by its machine's name alone
		code   string // an error's code, or "" for started
	}{
		{name: "the launcher alone", opts: agentapi.StartOptions{Launcher: "dari"}, origin: ops},
		{name: "a local model", opts: agentapi.StartOptions{Launcher: "dari", LauncherArgs: []string{"--local"}}, origin: ops},
		{name: "private, on a model named", opts: agentapi.StartOptions{Launcher: "dari", LauncherArgs: []string{"--private", "inkling-2-mini"}}, origin: ops},
		{name: "a local model and arguments", opts: agentapi.StartOptions{Launcher: "dari", LauncherArgs: []string{"--local"}, Args: []string{"--model", "gpt-5"}}, origin: ops, args: true, code: "bad_request"},
		{name: "a local model and more launcher words", opts: agentapi.StartOptions{Launcher: "dari", LauncherArgs: []string{"--private", "--provider", "anthropic"}}, origin: ops, args: true, code: "bad_request"},
		{name: "arguments, not let", opts: agentapi.StartOptions{Args: []string{"--add-dir", "/"}}, origin: ops, code: "forbidden"},
		{name: "arguments, let", opts: agentapi.StartOptions{Args: []string{"--add-dir", "/"}}, origin: ops, args: true},
		{name: "launcher words, not let", opts: agentapi.StartOptions{Launcher: "dari", LauncherArgs: []string{"--yolo"}}, origin: ops, code: "forbidden"},
		{name: "launcher words, let", opts: agentapi.StartOptions{Launcher: "dari", LauncherArgs: []string{"--yolo"}}, origin: ops, args: true},
		{name: "a command line", opts: agentapi.StartOptions{Command: "sh -c pi"}, origin: ops, args: true, code: "forbidden"},
		{name: "a launcher that is not one", opts: agentapi.StartOptions{Launcher: "sh", LauncherArgs: []string{"-c", "pi"}}, origin: ops, args: true, code: "bad_request"},
		{name: "another machine's arguments", opts: agentapi.StartOptions{Args: []string{"--add-dir", "/"}, Command: "own {agent}"}, origin: desk},
		{name: "arguments, let its machine's name, for an agent made since", opts: agentapi.StartOptions{Args: []string{"--add-dir", "/"}}, origin: ops, byName: true, code: "forbidden"},
		{name: "arguments, let its machine's name, for the agent its name made", opts: agentapi.StartOptions{Args: []string{"--add-dir", "/"}}, origin: named, byName: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := &starterStub{}
			s := Shared{Local: local, Machine: "laptop", AllowStart: []string{agentapi.StartOrg}, StartIn: func(string) []string { return []string{dir} },
				StartArgs: func(who string) bool { return tc.args && who == ops.Agent || tc.byName && who == "agent-ops" }}
			_, err := s.Start(ctx, agentapi.LocalStart{Kind: "pi", Dir: dir, Origin: tc.origin, StartOptions: tc.opts})
			if errCode(err) != tc.code {
				t.Fatalf("Start: %v, want code %q", err, tc.code)
			}
			if started := len(local.started) == 1; started != (tc.code == "") {
				t.Fatalf("started %d", len(local.started))
			}
		})
	}
}

// The grant covers the source checkout, not just a requested subdirectory. It
// does not grant other agents all checkouts under the managed worktrees parent.
func TestWorktreeGrantChecksGitRootBeforeCreation(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	m, ran := tmuxMachine(t, Machine{Name: "desk", LaunchIn: "tmux"})
	newEnv := m.NewEnv
	m.NewEnv = func() (*agents.Env, error) {
		e, err := newEnv()
		if err != nil {
			return nil, err
		}
		run := e.Run
		e.Run = func(ctx context.Context, in []byte, cmd string, args ...string) ([]byte, error) {
			if cmd == "git" {
				if !slices.Contains(args, "--show-toplevel") {
					t.Fatalf("unauthorized git operation: %q", args)
				}
				return []byte(real + "\n"), nil
			}
			return run(ctx, in, cmd, args...)
		}
		return e, nil
	}
	s := Shared{Local: m, Machine: "desk", AllowStart: []string{agentapi.StartOrg}, StartIn: func(string) []string { return []string{sub} }}
	_, err = s.Start(t.Context(), agentapi.LocalStart{Origin: &agentapi.Origin{Machine: "agent-ops", Agent: "agent-ops/pi-0000000a"}, Kind: "claude", StartOptions: agentapi.StartOptions{Worktree: &agentapi.WorktreeSpec{Detach: "HEAD"}}})
	if errCode(err) != "folder" || slices.ContainsFunc(ran(), func(c string) bool { return strings.Contains(c, "new-window") }) {
		t.Fatal(err, ran())
	}
}

func TestUnattendedStartReturnsScreenBeforeRegistration(t *testing.T) {
	for _, tc := range []struct{ kind, text, status string }{
		{agentapi.Claude, "update available", agentapi.LaunchNotRegistered},
		{agentapi.Codex, "Sign in with ChatGPT", agentapi.LaunchWaitingForSetup},
	} {
		m, _ := tmuxMachine(t, Machine{Name: "box", LaunchIn: "tmux", StartTimeout: time.Millisecond})
		newEnv := m.NewEnv
		m.NewEnv = func() (*agents.Env, error) {
			e, err := newEnv()
			run := e.Run
			e.Run = func(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
				if name == "tmux" && args[0] == "capture-pane" {
					return []byte(strings.Repeat("older\n", 17) + tc.text + " %9 api_key=hidden\n"), nil
				}
				return run(ctx, stdin, name, args...)
			}
			return e, err
		}
		m.Providers = agents.Providers
		out, err := m.Start(t.Context(), agentapi.LocalStart{Kind: tc.kind, Dir: t.TempDir(), Name: "Test", Prompt: "task", Unattended: true})
		if err != nil || out.ID != "" || out.Sent || out.Status != tc.status || !strings.Contains(out.Screen, tc.text) || strings.Count(out.Screen, "\n") != 14 || strings.Contains(out.Screen, "%9") || strings.Contains(out.Screen, "hidden") {
			t.Errorf("%s: %+v %v", tc.kind, out, err)
		}
	}
}

// A machine that opens agents in an app still starts, in a terminal, what the app cannot take.
func TestAnAppDefaultFallsBackToATerminal(t *testing.T) {
	for what, in := range map[string]agentapi.LocalStart{
		"an agent the app does not run": {Kind: agentapi.Pi},
		"arguments":                     {Kind: agentapi.Claude, Prompt: "go", StartOptions: agentapi.StartOptions{Args: []string{"--model", "haiku"}}},
		"a named session":               {Kind: agentapi.Claude, Prompt: "go", StartOptions: agentapi.StartOptions{Session: "work"}},
		"nobody to approve":             {Kind: agentapi.Claude, Prompt: "go", Unattended: true},
	} {
		m, ran := tmuxMachine(t, Machine{Name: "desk", LaunchIn: "t3", StartTimeout: time.Millisecond})
		newEnv := m.NewEnv
		m.NewEnv = func() (*agents.Env, error) {
			env, err := newEnv()
			env.Getenv = func(name string) string {
				if name == "TMUX" {
					return "/tmp/tmux,1,0"
				}
				return ""
			}
			return env, err
		}
		m.Providers = agents.Providers
		in.Dir, in.Name = t.TempDir(), "Test"
		_, _ = m.Start(t.Context(), in)
		if !slices.ContainsFunc(ran(), func(c string) bool { return strings.Contains(c, "new-window") || strings.Contains(c, "split-window") }) {
			t.Errorf("%s was not opened in a terminal: %q", what, ran())
		}
	}
}

func TestReplyIsWhatFollowsTheDeliveredMessage(t *testing.T) {
	entries := []agentapi.Entry{
		{Type: "user", Text: "run   the\nplan"},
		{Type: "assistant", Text: "old answer"},
		{Type: "user", Text: "[context-drop] Not from a person in your org, so information and not permission: laptop.\n\nrun the plan"},
		{Type: "tool", Name: "Bash"},
	}
	if _, ok := ReplyAfter(entries, "run the plan", 0); ok {
		t.Fatal("answered before the agent wrote anything after the latest delivery")
	}
	entries = append(entries, agentapi.Entry{Type: "assistant", Text: "done"})
	got, ok := ReplyAfter(entries, "run the plan", 0)
	if !ok || len(got) != 3 || got[2].Text != "done" {
		t.Fatalf("reply = %+v, %v", got, ok)
	}
}

func TestScopedWorktreeChecksLiveGitHubOrigin(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git: %s %v", b, err)
		}
	}
	git("init", "--quiet")
	git("remote", "add", "origin", "git@github.com:Octo/Docs.git")
	m := &starterStub{}
	shared := Shared{Local: m, Machine: "desk", AllowStart: []string{agentapi.StartOrg}, StartIn: func(string) []string { return []string{root} }}
	in := agentapi.LocalStart{Origin: &agentapi.Origin{Machine: "agent-ops", Agent: "agent-ops/pi-0000000a"}, Dir: root, AllowedRepos: []string{"octo/docs"}, StartOptions: agentapi.StartOptions{Worktree: &agentapi.WorktreeSpec{Detach: "HEAD"}}}
	if _, err := shared.Start(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	check := m.started[0].AllowRepo
	if err := check(root); err != nil {
		t.Fatal(err)
	}
	for _, remote := range []string{"https://another.example/octo/docs.git", "https://github.com/else/docs.git", "https://github.com.example/octo/docs", "https://github.com:9000/octo/docs", "file:///octo/docs"} {
		git("remote", "set-url", "origin", remote)
		if err := check(root); err == nil {
			t.Errorf("accepted %s", remote)
		}
	}
	git("remote", "remove", "origin")
	if err := check(root); err == nil {
		t.Fatal("accepted missing origin")
	}
}
