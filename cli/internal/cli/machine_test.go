package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/orgserver"
	"contextdrop.dev/context-drop/internal/orgserver/logintest"
	"contextdrop.dev/context-drop/internal/pool"
	"github.com/spf13/cobra"
)

// fakeMachine stands in for the OS and the harness CLIs: a temp home, the service manager and harness
// commands recorded instead of run, and the agents the test says run on it.
type fakeMachine struct {
	home  string
	mu    sync.Mutex
	ran   []string
	procs map[int]agents.Process
	cwds  map[int]string
	open  map[string][]int
}

func newFakeMachine(t *testing.T, os_ string, harnesses ...string) *fakeMachine {
	t.Helper()
	f := &fakeMachine{home: t.TempDir(), procs: map[int]agents.Process{}, cwds: map[int]string{}, open: map[string][]int{}}
	t.Setenv("CONTEXT_DROP_HOME", filepath.Join(f.home, ".context-drop"))
	oldGoos, oldHome, oldExe, oldRun, oldLook, oldGet, oldTerminal, oldRetry, oldEnv, oldProviders, oldSelf := goos, userHome, selfExe, runCombined, lookPath, getenv, hasTerminal, serviceRetry, newEnv, allProviders, selfPID
	t.Cleanup(func() {
		goos, userHome, selfExe, runCombined, lookPath, getenv, hasTerminal, serviceRetry, newEnv, allProviders, selfPID = oldGoos, oldHome, oldExe, oldRun, oldLook, oldGet, oldTerminal, oldRetry, oldEnv, oldProviders, oldSelf
	})
	goos = os_
	userHome = func() (string, error) { return f.home, nil }
	selfExe = func() (string, error) { return "/opt/bin/cdrop", nil }
	serviceRetry = 0
	runCombined = func(name string, args ...string) ([]byte, error) {
		f.mu.Lock()
		f.ran = append(f.ran, strings.Join(append([]string{filepath.Base(name)}, args...), " "))
		f.mu.Unlock()
		if name == "launchctl" && args[0] == "print" {
			return []byte("\tstate = running\n\tpid = 4242\n\tendpoints = {\n\t\tstate = active\n\t}\n"), nil
		}
		// `codex mcp add` writes the server's table into config.toml, as the real one does; the steps
		// after it edit that table.
		if filepath.Base(name) == "codex" && len(args) > 2 && args[0] == "mcp" && args[1] == "add" {
			config := filepath.Join(f.home, ".codex", "config.toml")
			os.MkdirAll(filepath.Dir(config), 0o755)
			data, _ := os.ReadFile(config)
			if !strings.Contains(string(data), "[mcp_servers."+args[2]+"]") {
				os.WriteFile(config, append(data, []byte("\n[mcp_servers."+args[2]+"]\ncommand = \""+args[len(args)-2]+"\"\nargs = [\"mcp\"]\n")...), 0o600)
			}
		}
		return nil, nil
	}
	lookPath = func(name string) (string, error) {
		for _, h := range harnesses {
			if h == name {
				return "/opt/bin/" + name, nil
			}
		}
		return "", errors.New("not found")
	}
	env := map[string]string{"PATH": "/opt/bin:/usr/bin", "CLAUDE_CONFIG_DIR": "", "CODEX_HOME": "", "XDG_CONFIG_HOME": "", "CONTEXT_DROP_CONFIG": "", "PI_CODING_AGENT_DIR": ""}
	getenv = func(k string) string {
		if v, ok := env[k]; ok {
			return v
		}
		return os.Getenv(k)
	}
	// Pi's extension lands under the fake home too, never the developer's own ~/.pi, and the only
	// agents here are the ones the test started: each in its own tmux pane, which records what it is sent.
	allProviders = func() []agents.Provider { return agents.Providers() }
	newEnv = func() (*agents.Env, error) {
		return &agents.Env{
			Home: f.home,
			Getenv: func(k string) string {
				if k == "CONTEXT_DROP_HOME" {
					return filepath.Join(f.home, ".context-drop")
				}
				return getenv(k)
			},
			Run: func(_ context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
				f.mu.Lock()
				defer f.mu.Unlock()
				cmd := strings.Join(append([]string{name}, args...), " ")
				if len(stdin) > 0 {
					cmd += " <<< " + string(stdin)
				}
				switch {
				case strings.HasPrefix(cmd, "tmux list-panes"):
					var panes string
					for pid, p := range f.procs {
						if p.TTY != "" {
							panes += fmt.Sprintf("%%%d\t%s\twork\t%d\t@%d\tagent\t0\n", pid, p.TTY, pid, pid)
						}
					}
					return []byte(panes), nil
				case strings.HasPrefix(cmd, "tmux send-keys"), strings.HasPrefix(cmd, "tmux load-buffer"), strings.HasPrefix(cmd, "tmux paste-buffer"):
					f.ran = append(f.ran, cmd)
					return nil, nil
				case strings.HasPrefix(cmd, "tmux new-window"):
					// `start` opens a window, and the agent it runs there comes up as process 77.
					start := time.Now()
					f.procs[77] = agents.Process{PID: 77, PPID: 1, TTY: "/dev/ttys077", Command: "pi", Start: start}
					f.cwds[77] = args[slices.Index(args, "-c")+1]
					return []byte("%77\tcontext-drop\t1"), nil
				case strings.HasPrefix(cmd, "tmux capture-pane"):
					return []byte("> "), nil
				case name == "open":
					f.ran = append(f.ran, cmd)
					return nil, nil
				case name == "t3":
					// T3 Code takes the thread, and on this machine never gets as far as running its agent.
					f.ran = append(f.ran, cmd)
					return []byte(`{"threadId":"t-1"}`), nil
				}
				return nil, os.ErrNotExist
			},
			Processes: func(context.Context) (map[int]agents.Process, error) {
				f.mu.Lock()
				defer f.mu.Unlock()
				return maps.Clone(f.procs), nil
			},
			OpenFiles: func(context.Context, []string) (map[string][]int, error) {
				f.mu.Lock()
				defer f.mu.Unlock()
				return maps.Clone(f.open), nil
			},
			Cwds: func(context.Context, []int) (map[int]string, error) {
				f.mu.Lock()
				defer f.mu.Unlock()
				return maps.Clone(f.cwds), nil
			},
		}, nil
	}
	return f
}

// agent starts a Pi session on the machine, as process pid working in cwd, and returns its ID.
func (f *fakeMachine) agent(pid int, cwd string) string {
	start := time.Date(2026, 11, 11, 9, 0, 0, 0, time.Local)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.procs[pid] = agents.Process{PID: pid, PPID: 1, TTY: fmt.Sprintf("/dev/ttys%03d", pid), Command: "pi", Start: start}
	f.cwds[pid] = cwd
	return agents.MakeID(agents.Pi, fmt.Sprintf("pid-%d-%d", pid, start.Unix()))
}

// inside makes this command run in a shell under the agent that is process pid, as when an agent runs it.
func (f *fakeMachine) inside(pid int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.procs[pid*10] = agents.Process{PID: pid * 10, PPID: pid, Command: "zsh"}
	f.procs[pid*10+1] = agents.Process{PID: pid*10 + 1, PPID: pid * 10, Command: "cdrop"}
	selfPID = func() int { return pid*10 + 1 }
}

// press is what a person does at one page of setup: once the page shows on, they press keys.
type press struct{ on, keys string }

// atTerminal runs a command as a person at a terminal does: setup draws its pages, and the person
// answers each as it shows. After the last answer the terminal goes away, so a command that asks for
// more than the test answers ends instead of waiting. screen is everything drawn, and what is left on
// the terminal afterwards.
func atTerminal(t *testing.T, steps []press, args ...string) (stdout, screen string, err error) {
	t.Helper()
	old := hasTerminal
	defer func() { hasTerminal = old }()
	hasTerminal = func(*cobra.Command) bool { return true }
	var out bytes.Buffer
	drawn := &terminalScreen{}
	keys, keyboard := io.Pipe()
	cmd := NewRootCommand(BuildInfo{Version: "test"})
	cmd.SetOut(&out)
	cmd.SetErr(drawn)
	cmd.SetIn(keys)
	cmd.SetArgs(args)
	missed := make(chan string, 1)
	go func() {
		defer close(missed)
		defer keyboard.Close()
		seen := 0
		for _, step := range steps {
			deadline := time.Now().Add(10 * time.Second)
			for !strings.Contains(drawn.text()[seen:], step.on) {
				if time.Now().After(deadline) {
					missed <- step.on
					return
				}
				time.Sleep(time.Millisecond)
			}
			seen = len(drawn.text())
			io.WriteString(keyboard, step.keys)
		}
	}()
	err = cmd.Execute()
	keys.Close()
	if on, ok := <-missed; ok {
		t.Errorf("the page %q never showed; the screen:\n%s", on, drawn.text())
	}
	return out.String(), drawn.text(), err
}

// terminalScreen is everything a command drew on the terminal, without its colors.
type terminalScreen struct {
	mu  sync.Mutex
	raw bytes.Buffer
}

func (s *terminalScreen) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.raw.Write(p)
}

func (s *terminalScreen) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return stripANSI(s.raw.String())
}

func (f *fakeMachine) path(rel string) string { return filepath.Join(f.home, rel) }

func (f *fakeMachine) read(t *testing.T, rel string) string {
	t.Helper()
	data, err := os.ReadFile(f.path(rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (f *fakeMachine) commands() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.ran, "\n")
}

func orgToJoin(t *testing.T) (server, token string) {
	t.Helper()
	srv, _, token := orgServer(t)
	return srv.URL, token
}

// orgServer runs a server with one org, acme, and returns it with its store and an invite to the org.
func orgServer(t *testing.T) (srv *httptest.Server, store *orgserver.Store, token string) {
	t.Helper()
	store, err := orgserver.OpenStore(filepath.Join(t.TempDir(), "orgs.json"))
	if err != nil {
		t.Fatal(err)
	}
	token, err = store.CreateOrg("acme")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	orgserver.New(store, "", nil).Register(mux)
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, store, token
}

func TestJoinSetsUpTheDaemonAndEveryHarness(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude", "codex", "pi", "muse", "agy")
	code := f.path("code")
	os.MkdirAll(code, 0o755)
	// A person's own settings, which must come through untouched apart from the one rule.
	// kept in a dotfiles checkout and linked in, as dotfile managers do.
	os.MkdirAll(f.path(".claude"), 0o755)
	os.MkdirAll(f.path("dotfiles"), 0o755)
	before := `{"model": "opus", "permissions": {"allow": ["Read"], "deny": ["Bash(rm:*)"]}, "theme": "dark"}`
	os.WriteFile(f.path("dotfiles/settings.json"), []byte(before), 0o600)
	os.Symlink(f.path("dotfiles/settings.json"), f.path(".claude/settings.json"))

	server, token := orgToJoin(t)
	out, stderr, err := executeRoot(t, "join", "--server", server, "--name", "laptop", "--share", code, "--mcp", "--yes", token)
	if err != nil {
		t.Fatalf("join: %v\n%s%s", err, out, stderr)
	}

	plist := f.read(t, "Library/LaunchAgents/dev.contextdrop.daemon.plist")
	for _, want := range []string{"<string>/opt/bin/cdrop</string>", "<string>daemon</string>", "<string>/opt/bin:/usr/bin</string>", "<key>KeepAlive</key>"} {
		if !strings.Contains(plist, want) {
			t.Errorf("plist lacks %s:\n%s", want, plist)
		}
	}
	// The shared folder is kept with the added agents, not in the service.
	if folders := foldersIn(t, f); len(folders) != 1 || folders[0] != code || strings.Contains(plist, "--share") {
		t.Errorf("the machine shares the folders %v, and the plist:\n%s", folders, plist)
	}
	ran := f.commands()
	for _, want := range []string{
		"launchctl bootstrap gui/",
		"claude mcp add --scope user context-drop -- /opt/bin/cdrop mcp",
		"codex mcp add context-drop -- /opt/bin/cdrop mcp",
		"muse mcp add context-drop -- /opt/bin/cdrop mcp",
		"agy mcp add context-drop /opt/bin/cdrop mcp",
		"pi mcp add context-drop -- /opt/bin/cdrop mcp",
	} {
		if !strings.Contains(ran, want) {
			t.Errorf("did not run %q; ran:\n%s", want, ran)
		}
	}

	var settings map[string]any
	raw := f.read(t, ".claude/settings.json")
	if err := json.Unmarshal([]byte(raw), &settings); err != nil {
		t.Fatal(err)
	}
	perms := settings["permissions"].(map[string]any)
	if got := perms["allow"].([]any); len(got) != 1+len(claudeRules) || got[0] != "Read" || got[1] != claudeRules[0] || got[len(got)-1] != claudeRules[len(claudeRules)-1] {
		t.Errorf("allow = %v", got)
	}
	if settings["model"] != "opus" || settings["theme"] != "dark" || len(perms["deny"].([]any)) != 1 {
		t.Errorf("other settings changed: %s", raw)
	}
	if strings.Index(raw, `"model"`) > strings.Index(raw, `"permissions"`) || strings.Index(raw, `"permissions"`) > strings.Index(raw, `"theme"`) {
		t.Errorf("keys reordered: %s", raw)
	}
	if info, _ := os.Stat(f.path(".claude/settings.json")); info.Mode().Perm() != 0o600 {
		t.Errorf("settings mode = %v", info.Mode().Perm())
	}
	if info, err := os.Lstat(f.path(".claude/settings.json")); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the settings link was replaced by a file: %v", err)
	}
	if rules := f.read(t, ".codex/rules/context-drop.rules"); !strings.Contains(rules, `prefix_rule(pattern = ["cdrop"], decision = "allow")`) {
		t.Errorf("codex rules:\n%s", rules)
	}

	if ext := f.read(t, ".pi/agent/extensions/context-drop.ts"); ext != string(agents.PiExtension) {
		t.Errorf("Pi did not get the extension")
	}

	// Again: nothing it already did is done twice.
	if _, _, err := executeRoot(t, "setup", "agents", "--yes"); err != nil {
		t.Fatal(err)
	}
	if again := f.read(t, ".claude/settings.json"); strings.Count(again, claudeRules[1]) != 1 {
		t.Errorf("rule added twice:\n%s", again)
	}

	out, _, err = executeRoot(t, "daemon", "status")
	if err != nil || !strings.Contains(out, "running (pid 4242)") {
		t.Errorf("status: %q, %v", out, err)
	}
	if _, _, err := executeRoot(t, "leave"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.path("Library/LaunchAgents/dev.contextdrop.daemon.plist")); !os.IsNotExist(err) {
		t.Errorf("leave kept the service: %v", err)
	}
	if !strings.Contains(f.commands(), "launchctl bootout gui/") {
		t.Errorf("leave did not stop the daemon:\n%s", f.commands())
	}
}

func TestNoMCPLeavesTheToolsOutEvenWithYes(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude", "opencode", "pi")
	server, token := orgToJoin(t)
	if out, stderr, err := executeRoot(t, "join", "--server", server, "--name", "laptop", "--no-daemon", "--yes", "--no-mcp", token); err != nil {
		t.Fatalf("join: %v\n%s%s", err, out, stderr)
	}
	if strings.Contains(f.commands(), "mcp add") {
		t.Errorf("added the MCP server to Claude Code:\n%s", f.commands())
	}
	if _, err := os.Stat(f.path(".config/opencode/opencode.json")); !os.IsNotExist(err) {
		t.Errorf("added the MCP server to OpenCode: %v", err)
	}
	if _, err := os.Stat(f.path(".pi/agent/extensions/context-drop.ts")); !os.IsNotExist(err) {
		t.Errorf("added Pi's extension: %v", err)
	}
	if !strings.Contains(f.read(t, ".claude/settings.json"), claudeRules[0]) {
		t.Errorf("Claude Code does not allow reply")
	}
}

func TestDaemonInstallOnLinuxIsASystemdUserService(t *testing.T) {
	f := newFakeMachine(t, "linux")
	server, token := orgToJoin(t)
	if _, _, err := executeRoot(t, "join", "--server", server, "--name", "box", "--no-daemon", "--no-agents", token); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeRoot(t, "daemon", "install", "--share-all", "--accept", "mine"); err != nil {
		t.Fatal(err)
	}
	unit := f.read(t, ".config/systemd/user/context-drop.service")
	for _, want := range []string{`ExecStart="/opt/bin/cdrop" "daemon" "--share-all" "--accept" "mine"`, `Environment="PATH=/opt/bin:/usr/bin"`, "Restart=always", "WantedBy=default.target"} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit lacks %s:\n%s", want, unit)
		}
	}
	if ran := f.commands(); !strings.Contains(ran, "systemctl --user enable context-drop.service") || !strings.Contains(ran, "systemctl --user restart context-drop.service") {
		t.Errorf("ran:\n%s", ran)
	}
}

func TestReplyIsOnlyForPeople(t *testing.T) {
	_, _, err := executeRoot(t, "reply", "devbox/cc-1234", "hi")
	if err == nil || !strings.Contains(err.Error(), "reply is for people") {
		t.Fatalf("reply to an agent: %v", err)
	}
}

func TestInitThenInviteAnotherMachine(t *testing.T) {
	newFakeMachine(t, "darwin")
	store, err := orgserver.OpenStore(filepath.Join(t.TempDir(), "orgs.db"))
	if err != nil {
		t.Fatal(err)
	}
	s := orgserver.New(store, "", nil)
	s.OpenSignup = true
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	if out, _, err := executeRoot(t, "init", "acme", "--server", srv.URL, "--name", "laptop", "--no-daemon", "--no-agents"); err != nil || !strings.Contains(out, "Started org acme") {
		t.Fatalf("init: %q, %v", out, err)
	}
	out, _, err := executeRoot(t, "invite")
	if err != nil || !strings.HasPrefix(out, "cdrop join --server "+srv.URL+" cdi_") {
		t.Fatalf("invite: %q, %v", out, err)
	}
	args := strings.Fields(out)[2:] // the command, as the other machine runs it

	t.Setenv("CONTEXT_DROP_HOME", t.TempDir())
	out, _, err = executeRoot(t, append([]string{"join", "--name", "devbox", "--no-daemon", "--no-agents"}, args...)...)
	if err != nil || !strings.Contains(out, "Joined acme as devbox") {
		t.Fatalf("join: %q, %v", out, err)
	}
}

// With no invite, join asks a person: it prints a link and a code, and waits until someone signed in
// to the dashboard approves the machine into one of their orgs.
func TestJoinWithNoInviteWaitsForApprovalInTheBrowser(t *testing.T) {
	newFakeMachine(t, "darwin")
	srv, _, opened := labWithItsOwnersBrowser(t)
	out, _, err := executeRoot(t, "join", "--server", srv, "--name", "laptop", "--no-daemon", "--no-agents")
	if err != nil {
		t.Fatalf("join: %v\n%s", err, out)
	}
	code := strings.TrimPrefix(*opened, srv+"/device?code=")
	if !strings.Contains(out, "To approve this machine, open "+*opened+" and check that the page shows the code "+code+".") || !strings.Contains(out, "✓ Joined lab as laptop") {
		t.Fatalf("join said:\n%s", out)
	}
	// The machine is in the org: its saved credential makes an invite.
	if out, _, err := executeRoot(t, "invite"); err != nil || !strings.Contains(out, " cdi_") {
		t.Fatalf("invite from the approved machine: %q, %v", out, err)
	}
}

// labWithItsOwnersBrowser is a server where people sign in, with Ada signed in to the console and owner
// of org lab. Whatever link a command opens in the browser opens in hers, and she approves what it
// asks: a machine into lab, or a change to it. opened is the last link.
func labWithItsOwnersBrowser(t *testing.T) (srvURL string, store *orgserver.Store, opened *string) {
	t.Helper()
	github := logintest.New()
	t.Cleanup(github.Close)
	store, err := orgserver.OpenStore(filepath.Join(t.TempDir(), "orgs.db"))
	if err != nil {
		t.Fatal(err)
	}
	s := orgserver.New(store, "", nil)
	s.Logins = []*orgserver.Login{orgserver.GitHubLogin(github.ClientID, github.ClientSecret, github.URL, github.URL+"/api")}
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	jar, _ := cookiejar.New(nil)
	person := &http.Client{Jar: jar}
	dashboard := func(path string, in any) int {
		t.Helper()
		body, _ := json.Marshal(in)
		req, _ := http.NewRequest("POST", srv.URL+"/api/"+path, bytes.NewReader(body))
		req.Header.Set("X-Context-Drop", "web")
		resp, err := person.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	github.Seat(logintest.Person{ID: "1001", Email: "ada@example.com", Name: "Ada", Verified: true})
	if resp, err := person.Get(srv.URL + "/auth/github/start"); err != nil || resp.Request.URL.String() != srv.URL+"/" {
		t.Fatalf("sign-in: %v %v", resp, err)
	}
	if code := dashboard("orgs", map[string]string{"name": "lab"}); code != http.StatusCreated {
		t.Fatalf("create org: %d", code)
	}

	oldOpen := openBrowser
	t.Cleanup(func() { openBrowser = oldOpen })
	opened = new(string)
	openBrowser = func(link string) error {
		*opened = link
		page, code, _ := strings.Cut(strings.TrimPrefix(link, srv.URL+"/"), "?code=")
		var status int
		switch page {
		case "device":
			status = dashboard("device", map[string]any{"code": code, "org": "lab", "approve": true})
		case "approve":
			status = dashboard("approval", map[string]any{"code": code, "approve": true})
		}
		if status != http.StatusOK && status != http.StatusNoContent {
			t.Errorf("approve %s: %d", link, status)
		}
		return nil
	}
	return srv.URL, store, opened
}

// In an org with an owner, a change that needs one prints a link and a code, as join does, and goes
// ahead once the owner approves it in the console.
func TestAChangeThatNeedsAnOwnerWaitsForApprovalInTheBrowser(t *testing.T) {
	newFakeMachine(t, "darwin")
	srv, store, opened := labWithItsOwnersBrowser(t)
	if out, _, err := executeRoot(t, "join", "--server", srv, "--name", "laptop", "--no-daemon", "--no-agents"); err != nil {
		t.Fatalf("join: %v\n%s", err, out)
	}
	// ci is nobody's machine, and takes messages only from its owner's: laptop cannot remove it alone.
	token, err := store.RotateJoinToken("lab")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ci, err := pool.Join(ctx, nil, srv, token, "ci")
	if err != nil {
		t.Fatal(err)
	}
	stopped := make(chan error, 1)
	go func() {
		stopped <- pool.Daemon{Membership: ci, Local: &remoteMachine{}, Accept: pool.AcceptMine, ScanEvery: 20 * time.Millisecond}.Run(ctx)
	}()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		out, _, err := executeRoot(t, "machines")
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("machines: %v\n%s", err, out)
		}
		if strings.Contains(strings.Join(strings.Fields(out), " "), "ci online 0 mine") {
			break
		}
	}

	out, said, err := executeRoot(t, "machines", "rm", "ci", "--yes")
	if err != nil || out != "Removed ci from lab.\n" {
		t.Fatalf("machines rm: %q, %v", out, err)
	}
	code := strings.TrimPrefix(*opened, srv+"/approve?code=")
	if said != "Removing ci, which chose whose messages it takes, needs approval from an owner of lab.\nApprove on the console: "+*opened+" (code "+code+")\n" {
		t.Fatalf("machines rm said:\n%s", said)
	}
	select {
	case err := <-stopped:
		if !strings.Contains(err.Error(), "laptop removed it") {
			t.Errorf("ci's daemon stopped with: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("ci's daemon kept running")
	}
}

func TestJoinWithNoInviteOnAServerWithoutSignInSaysHowToJoin(t *testing.T) {
	newFakeMachine(t, "darwin")
	server, _ := orgToJoin(t)
	_, _, err := executeRoot(t, "join", "--server", server, "--name", "laptop", "--no-daemon", "--no-agents")
	if err == nil || !strings.Contains(err.Error(), "cdrop invite") {
		t.Fatalf("join with no invite: %v", err)
	}
}
