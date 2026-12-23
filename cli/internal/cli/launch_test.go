package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/orgserver"
	"contextdrop.dev/context-drop/internal/pool"
)

func TestStartOpensAnAgentTheChosenAppCannotStartInAMultiplexer(t *testing.T) {
	newFakeMachine(t, "darwin")
	t.Setenv("CONTEXT_DROP_LAUNCH_IN", "conductor") // what `setup launcher` saves for Conductor
	t.Setenv("TMUX", "/tmp/tmux-501/default,1,0")
	if _, said, err := executeRoot(t, "start", "pi", "--name", "Check Pi", "--cwd", t.TempDir()); err != nil || !strings.Contains(said, "in tmux session context-drop, pane %77") {
		t.Fatalf("start pi with Conductor as the default: %q, %v", said, err)
	}
	// Asked for by name, the app is not swapped for something else.
	if _, _, err := executeRoot(t, "start", "pi", "--in", "conductor", "--cwd", t.TempDir()); err == nil || !strings.Contains(err.Error(), "claude and codex") {
		t.Fatalf("start pi --in conductor: %v", err)
	}
}

// An agent opened in a multiplexer has a tab that says what it does: start opens none without a name, and
// a name of blanks or dashes is none. An app has no tab, so a start there needs none.
func TestStartInAMultiplexerNeedsAName(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	for _, args := range [][]string{
		{"start", "claude", "--in", "tmux"},
		{"start", "pi", "--in", "rex", "--session", "work"},
		{"start", "codex", "--in", "herdr", "--name", " -- "},
	} {
		_, _, err := executeRoot(t, append(args, "--cwd", t.TempDir())...)
		if err == nil || !strings.Contains(err.Error(), "--name is required: a short Title Case name for the task, shown as the tab's label") {
			t.Errorf("%q: %v, want --name asked for", args, err)
		}
	}
	if ran := f.commands(); strings.Contains(ran, "new-window") || strings.Contains(ran, "rex run") || strings.Contains(ran, "tab create") {
		t.Errorf("opened a tab with no name:\n%s", ran)
	}
}

func TestListFiltersByTheAppHostingASession(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	f.procs[700] = agents.Process{PID: 700, PPID: 1, Command: "/Applications/T3 Code (Beta).app/Contents/MacOS/T3 Code (Beta)"}
	f.procs[800] = agents.Process{PID: 800, PPID: 1, Command: "/Applications/Conductor.app/Contents/MacOS/Conductor"}
	ids := map[string]string{}
	for pid, parent := range map[int]int{701: 700, 801: 800} {
		native := fmt.Sprintf("session-%d", pid)
		f.procs[pid] = agents.Process{PID: pid, PPID: parent, Command: "claude --output-format stream-json"}
		path := filepath.Join(f.home, ".claude", "sessions", fmt.Sprintf("%d.json", pid))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"pid":%d,"sessionId":%q,"cwd":"/work","status":"idle"}`, pid, native)), 0o644); err != nil {
			t.Fatal(err)
		}
		ids[map[int]string{700: "t3", 800: "conductor"}[parent]] = agents.MakeID(agents.Claude, native)
	}
	for in, want := range map[string][]string{"t3": {ids["t3"]}, "conductor": {ids["conductor"]}, "desktop": {ids["t3"], ids["conductor"]}} {
		out, _, err := executeRoot(t, "list", "--all", "--local", "--in", in)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			if strings.Contains(out, id) != strings.Contains(strings.Join(want, " "), id) {
				t.Errorf("list --in %s:\n%s", in, out)
			}
		}
	}
}

// This machine's codex cannot be handed a thread (there is none here to talk to), so the app is opened
// for a person to send the prompt, and start says so.
func TestStartInTheCodexDesktopAppFallsBackToTheComposer(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	_, said, err := executeRoot(t, "start", "codex", "--in", "desktop", "--cwd", t.TempDir(), "--prompt", "fix the build", "--timeout", "20ms")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"codex desktop could not be started without you", "the prompt is filled in; press Enter there"} {
		if !strings.Contains(said, want) {
			t.Errorf("start did not say %q:\n%s", want, said)
		}
	}
	if ran := f.commands(); !strings.Contains(ran, "open codex://threads/new?") || !strings.Contains(ran, "prompt=fix+the+build") {
		t.Errorf("ran:\n%s", ran)
	}
	// With --wait there is no known message to wait on once a person may edit it.
	if _, _, err := executeRoot(t, "start", "codex", "--in", "desktop", "--cwd", t.TempDir(), "--prompt", "x", "--wait"); err == nil || !strings.Contains(err.Error(), "--wait does not work") {
		t.Errorf("--wait after falling back: %v", err)
	}
}

// T3 Code took the prompt, but no agent of it ever showed up: start has no session to print, and says so
// with a failing exit instead of passing for a start that worked.
func TestStartFailsWhenTheAppTakesThePromptButNoSessionAppears(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	t3Home := t.TempDir()
	t.Setenv("CONTEXT_DROP_T3_BIN", "t3")
	t.Setenv("T3CODE_HOME", t3Home)
	manifest := filepath.Join(t3Home, "userdata", "model-manifest.json")
	if err := os.MkdirAll(filepath.Dir(manifest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest, []byte(`{"manifest":{"currentModels":{"claudeAgent":["claude-opus-5-5"]}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	id, _, err := executeRoot(t, "start", "claude", "--in", "t3", "--cwd", t.TempDir(), "--prompt", "fix the build", "--wait", "--timeout", "20ms")
	if err == nil || !strings.Contains(err.Error(), "started t3 code thread t-1, but its claude session has not appeared") || strings.TrimSpace(id) != "" {
		t.Fatalf("start = %q, %v\n%s", id, err, f.commands())
	}
}

// startingRemote is a daemon that starts agents, whose new agent answers its first prompt a moment after it
// starts. ignores makes it start them its own way, as a machine behind an older server does.
type startingRemote struct {
	remoteMachine
	ignores bool
	// unknown has it say it cannot tell what a resumed session held.
	unknown bool
	started []pool.LocalStart
}

func (r *startingRemote) Start(_ context.Context, in pool.LocalStart) (pool.StartResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.started = append(r.started, in)
	// As the machine does, it counts what already holds the prompt before the prompt goes.
	prior := pool.CountSent(r.entries, in.Prompt)
	go func() {
		time.Sleep(100 * time.Millisecond)
		r.mu.Lock()
		defer r.mu.Unlock()
		// Stamped well behind this machine's clock: the wait does not go by time.
		now := time.Now().UTC().Add(-time.Minute)
		r.entries = append(r.entries,
			pool.Entry{Type: "user", Text: in.Prompt, Time: now.Format(time.RFC3339Nano)},
			pool.Entry{Type: "assistant", Text: "done: " + in.Prompt, Time: now.Add(time.Millisecond).Format(time.RFC3339Nano)})
	}()
	res := pool.StartResult{ID: "devbox/cx-00000003", Status: agents.LaunchRegistered, Mux: "tmux", Pane: "%4", Sent: in.Prompt != "", Prior: prior, PriorUnknown: r.unknown}
	if !r.ignores {
		res.Applied = in.Names()
		// With none named, the machine picks the session and says which.
		res.Session = firstNonEmptyString(in.Session, "context-drop")
	}
	return res, nil
}

func (r *startingRemote) Sessions(_ context.Context, in pool.LocalSessions) (pool.SessionsResult, error) {
	if in.In == "rex" {
		return pool.SessionsResult{Mux: "rex", StartsIn: "tmux", Sessions: []agents.MuxSession{{Name: "billing", ID: "session:1"}}}, nil
	}
	return pool.SessionsResult{Mux: "tmux", StartsIn: "tmux", Sessions: []agents.MuxSession{{Name: "context-drop", ID: "$0"}, {Name: "evals", ID: "$1"}}}, nil
}

func TestStartOnAnotherMachineTakesTheOptionsOfALocalStart(t *testing.T) {
	t.Setenv("CONTEXT_DROP_HOME", t.TempDir())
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
	// devbox starts agents; mini runs a daemon from before StartOptions, which cannot start them so.
	// devbox's agent resumes a session that was already asked the same thing and answered it.
	earlier := time.Now().UTC()
	devbox := &startingRemote{remoteMachine: remoteMachine{entries: []pool.Entry{
		{Type: "user", Text: "fix the build", Time: earlier.Format(time.RFC3339Nano)},
		{Type: "assistant", Text: "old answer", Time: earlier.Add(time.Second).Format(time.RFC3339Nano)},
	}}}
	for name, local := range map[string]pool.Local{"devbox": devbox, "mini": &remoteMachine{}} {
		m, err := pool.Join(ctx, nil, srv.URL, token, name)
		if err != nil {
			t.Fatal(err)
		}
		go pool.Daemon{Membership: m, Local: local, ScanEvery: 20 * time.Millisecond}.Run(ctx)
	}
	if _, _, err := executeRoot(t, "join", "--server", srv.URL, "--name", "laptop", "--no-daemon", "--no-agents", token); err != nil {
		t.Fatal(err)
	}
	old := orgWaitEvery
	t.Cleanup(func() { orgWaitEvery = old })
	orgWaitEvery = 10 * time.Millisecond

	args := []string{"start", "codex", "--name", "Fix The Build", "--machine", "devbox", "--worktree-branch", "fix", "--worktree-base", "main", "--command", "dari codex", "--session", "work", "--share",
		"--prompt", "fix the build", "--wait", "--wait-timeout", "5s", "--timeout", "2m", "--", "--model", "fast"}
	var id, said string
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if id, said, err = executeRoot(t, args...); err == nil || !strings.Contains(err.Error(), "not connected") || time.Now().After(deadline) {
			break
		}
	}
	// The reply is to this start's prompt, not the earlier answer to the same words.
	if err != nil || strings.TrimSpace(id) != "devbox/cx-00000003" || !strings.Contains(said, "done: fix the build") || strings.Contains(said, "old answer") {
		t.Fatalf("start = %q, %v\n%s", id, err, said)
	}
	appear := 2 * time.Minute
	want := pool.StartOptions{Worktree: &agents.WorktreeSpec{Branch: "fix", Base: "main"}, Command: "dari codex", Session: "work", Args: []string{"--model", "fast"}, Timeout: &appear}
	devbox.mu.Lock()
	started := devbox.started
	devbox.mu.Unlock()
	if len(started) != 1 || !reflect.DeepEqual(started[0].StartOptions, want) || started[0].Prompt != "fix the build" || started[0].Name != "Fix The Build" {
		t.Fatalf("devbox was asked to start %+v", started)
	}

	// Its tab there says what it does, so another machine is not asked for one that would not.
	if _, _, err := executeRoot(t, "start", "claude", "--machine", "devbox"); err == nil || !strings.Contains(err.Error(), "--name is required") {
		t.Fatalf("start --machine without --name: %v", err)
	}
	// An app needs someone at that machine, and the server waits only so long.
	if _, _, err := executeRoot(t, "start", "claude", "--machine", "devbox", "--in", "desktop"); err == nil || !strings.Contains(err.Error(), "opens an app") {
		t.Fatalf("--in desktop: %v", err)
	}
	if _, _, err := executeRoot(t, "start", "claude", "--name", "Long Wait", "--machine", "devbox", "--timeout", "1h"); err == nil || !strings.Contains(err.Error(), "at most 10m") {
		t.Fatalf("--timeout 1h: %v", err)
	}
	// --timeout 0 goes as asked (do not wait), not as the machine's own minute.
	if _, _, err := executeRoot(t, "start", "claude", "--name", "No Wait", "--machine", "devbox", "--timeout", "0"); err != nil {
		t.Fatalf("--timeout 0: %v", err)
	}
	devbox.mu.Lock()
	last := devbox.started[len(devbox.started)-1].Timeout
	devbox.mu.Unlock()
	if last == nil || *last != 0 {
		t.Fatalf("--timeout 0 reached devbox as %v", last)
	}

	// An agent asks a machine for its sessions and names one, through the tools it has; the machine says
	// where the agent opened, as it does when it picked the session itself.
	member, err := orgMembership()
	if err != nil {
		t.Fatal(err)
	}
	tools := &mcpServer{client: pool.Client{Membership: member}}
	listed, err := tools.call(ctx, "machines", toolArgs(t, map[string]any{"machine": "devbox"}))
	if err != nil || !strings.Contains(listed, "devbox starts agents in tmux") || !strings.Contains(listed, "evals") || !strings.Contains(listed, "With no --session") {
		t.Fatalf("machines for devbox = %q, %v, want its sessions and where an agent opens with none named", listed, err)
	}
	// Sessions of a multiplexer devbox does not start agents in are not passed off as where a start opens one.
	other, _, err := executeRoot(t, "machines", "sessions", "devbox", "--in", "rex")
	if err != nil || !strings.Contains(other, "devbox starts agents in tmux; with --in rex they open in rex") || !strings.Contains(other, "`cdrop start --in rex --session NAME`") {
		t.Fatalf("machines sessions devbox --in rex = %q, %v, want it to say a start needs --in rex to open there", other, err)
	}
	if _, err := tools.call(ctx, "machines", toolArgs(t, map[string]any{"machine": "mini"})); err == nil || !strings.Contains(err.Error(), "cannot list its sessions") {
		t.Fatalf("machines for a machine from before the call: %v", err)
	}
	out, err := tools.call(ctx, "start", toolArgs(t, map[string]any{"harness": "claude", "name": "Run Evals", "machine": "devbox", "session": "evals", "cwd": "/work", "trust": true}))
	devbox.mu.Lock()
	named := devbox.started[len(devbox.started)-1]
	devbox.mu.Unlock()
	if err != nil || !reflect.DeepEqual(named.StartOptions, pool.StartOptions{Session: "evals"}) || !named.Trust || named.Name != "Run Evals" || !strings.Contains(out, "in devbox tmux session evals, pane %4") {
		t.Fatalf("the start tool with a session = %q, %v; devbox was asked for %+v", out, err, named.StartOptions)
	}
	devbox.mu.Lock()
	asked := len(devbox.started)
	devbox.mu.Unlock()
	if _, err := tools.call(ctx, "start", toolArgs(t, map[string]any{"harness": "claude", "machine": "devbox", "name": " - "})); err == nil || !strings.Contains(err.Error(), "shown as the tab's label") {
		t.Fatalf("the start tool with no name left: %v", err)
	}
	devbox.mu.Lock()
	if len(devbox.started) != asked {
		t.Fatalf("devbox was asked to start an agent with no name: %+v", devbox.started[asked:])
	}
	devbox.mu.Unlock()
	if out, err := tools.call(ctx, "start", toolArgs(t, map[string]any{"harness": "claude", "name": "Anywhere", "machine": "devbox"})); err != nil || !strings.Contains(out, "tmux session context-drop") {
		t.Fatalf("the start tool with no session = %q, %v, want the session the machine picked", out, err)
	}

	devbox.mu.Lock()
	defaults := devbox.started[len(devbox.started)-1]
	devbox.mu.Unlock()
	if defaults.Trust || defaults.Command != "" {
		t.Fatalf("unexpected start overrides: %+v", defaults)
	}

	// A machine that cannot tell what a resumed session held says so, and the wait does not guess.
	devbox.mu.Lock()
	devbox.unknown = true
	devbox.mu.Unlock()
	_, _, err = executeRoot(t, "start", "codex", "--name", "Again", "--machine", "devbox", "--prompt", "again", "--wait", "--wait-timeout", "2s", "--", "--continue")
	if err == nil || !strings.Contains(err.Error(), "one its arguments resumed") {
		t.Fatalf("start --wait on a session that may be resumed: %v", err)
	}
	devbox.mu.Lock()
	devbox.unknown = false
	devbox.mu.Unlock()

	// Options that did not get there make no false success, whichever side is old.
	devbox.mu.Lock()
	devbox.ignores = true
	devbox.mu.Unlock()
	id, _, err = executeRoot(t, "start", "claude", "--name", "Dari Claude", "--machine", "devbox", "--command", "dari claude")
	if err == nil || !strings.Contains(err.Error(), "without --command") || !strings.Contains(err.Error(), "update cdrop on devbox") || strings.TrimSpace(id) != "devbox/cx-00000003" {
		t.Fatalf("start where --command was dropped = %q, %v", id, err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		_, _, err = executeRoot(t, "start", "claude", "--name", "Dari Claude", "--machine", "mini", "--command", "dari claude")
		if err == nil || !strings.Contains(err.Error(), "not connected") || time.Now().After(deadline) {
			break
		}
	}
	if err == nil || !strings.Contains(err.Error(), "update cdrop on mini") {
		t.Fatalf("start on an old daemon: %v", err)
	}
}

func TestWorktreeStartRejectsEffectiveApp(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	t.Setenv("CONTEXT_DROP_LAUNCH_IN", "conductor")
	for _, flag := range []string{"--worktree-detach", "--worktree-branch", "--worktree-base"} {
		if _, _, err := executeRoot(t, "start", "claude", "--cwd", t.TempDir(), flag, "topic"); err == nil || !strings.Contains(err.Error(), "require a multiplexer") {
			t.Fatal(err)
		}
	}
	if strings.Contains(f.commands(), "open ") {
		t.Fatal(f.commands())
	}
}

func TestStartCommandReplacesConfiguredFlags(t *testing.T) {
	fakeMuxHost(t, "")
	if err := os.WriteFile(useTempCLIConfig(t), []byte("[launch_commands]\nclaude = \"claude --dangerously-skip-permissions\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"start", "claude", "--name", "Check Config", "--cwd", t.TempDir(), "--in", "rex", "--session", "calm-prairie", "--timeout", "0", "--json"}
	for _, tc := range []struct{ override, want string }{{"", "claude --dangerously-skip-permissions"}, {"claude", "claude"}} {
		argv := args
		if tc.override != "" {
			argv = append(argv, "--command", tc.override)
		}
		out, _, err := executeRoot(t, argv...)
		var result agents.LaunchResult
		if err != nil || json.Unmarshal([]byte(out), &result) != nil || result.Command != tc.want {
			t.Fatalf("override %q: got %s, %v; want %q", tc.override, out, err, tc.want)
		}
	}
}
