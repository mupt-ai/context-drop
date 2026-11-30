package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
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
// commands recorded instead of run.
type fakeMachine struct {
	home string
	mu   sync.Mutex
	ran  []string
}

func newFakeMachine(t *testing.T, os_ string, harnesses ...string) *fakeMachine {
	t.Helper()
	f := &fakeMachine{home: t.TempDir()}
	t.Setenv("CONTEXT_DROP_HOME", filepath.Join(f.home, ".context-drop"))
	oldGoos, oldHome, oldExe, oldRun, oldLook, oldGet, oldInteractive, oldRetry, oldEnv := goos, userHome, selfExe, runCombined, lookPath, getenv, isInteractive, serviceRetry, newEnv
	t.Cleanup(func() {
		goos, userHome, selfExe, runCombined, lookPath, getenv, isInteractive, serviceRetry, newEnv = oldGoos, oldHome, oldExe, oldRun, oldLook, oldGet, oldInteractive, oldRetry, oldEnv
	})
	goos = os_
	userHome = func() (string, error) { return f.home, nil }
	selfExe = func() (string, error) { return "/opt/bin/context-drop", nil }
	serviceRetry = 0
	runCombined = func(name string, args ...string) ([]byte, error) {
		f.mu.Lock()
		f.ran = append(f.ran, strings.Join(append([]string{filepath.Base(name)}, args...), " "))
		f.mu.Unlock()
		if name == "launchctl" && args[0] == "print" {
			return []byte("\tstate = running\n\tpid = 4242\n\tendpoints = {\n\t\tstate = active\n\t}\n"), nil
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
	// Pi's extension lands under the fake home too, never the developer's own ~/.pi.
	newEnv = func() (*agents.Env, error) { return &agents.Env{Home: f.home, Getenv: getenv}, nil }
	return f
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
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL, token
}

func TestJoinSetsUpTheDaemonAndEveryHarness(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude", "codex", "pi")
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
	out, stderr, err := executeRoot(t, "join", "--server", server, "--name", "laptop", "--share", code, "--yes", token)
	if err != nil {
		t.Fatalf("join: %v\n%s%s", err, out, stderr)
	}

	plist := f.read(t, "Library/LaunchAgents/dev.contextdrop.daemon.plist")
	for _, want := range []string{"<string>/opt/bin/context-drop</string>", "<string>daemon</string>", "<string>--share</string>", "<string>" + code + "</string>", "<string>/opt/bin:/usr/bin</string>", "<key>KeepAlive</key>"} {
		if !strings.Contains(plist, want) {
			t.Errorf("plist lacks %s:\n%s", want, plist)
		}
	}
	ran := f.commands()
	for _, want := range []string{
		"launchctl bootstrap gui/",
		"claude mcp add --scope user context-drop -- /opt/bin/context-drop mcp",
		"codex mcp add context-drop -- /opt/bin/context-drop mcp",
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
	if got := perms["allow"]; len(got.([]any)) != 2 || got.([]any)[1] != replyRule {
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
	if rules := f.read(t, ".codex/rules/context-drop.rules"); !strings.Contains(rules, `prefix_rule(pattern = ["context-drop", "reply"], decision = "allow")`) {
		t.Errorf("codex rules:\n%s", rules)
	}

	if ext := f.read(t, ".pi/agent/extensions/context-drop.ts"); ext != string(agents.PiExtension) {
		t.Errorf("Pi did not get the extension")
	}

	// Again: nothing it already did is done twice.
	if _, _, err := executeRoot(t, "setup", "agents", "--yes"); err != nil {
		t.Fatal(err)
	}
	if again := f.read(t, ".claude/settings.json"); strings.Count(again, replyRule) != 1 {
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

func TestJoinAtATerminalAsksWhatToShareAndAboutToolsAndRepliesSeparately(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude", "codex", "pi")
	os.MkdirAll(f.path("code"), 0o755)
	isInteractive = func(*cobra.Command) bool { return true }
	server, token := orgToJoin(t)

	root := NewRootCommand(BuildInfo{})
	root.SetArgs([]string{"join", "--server", server, "--name", "laptop", "--read-only", token})
	root.SetIn(strings.NewReader("1\n\nn\ny\n")) // one folder, the default (~/code), no to the tools, yes to reply
	var out strings.Builder
	root.SetOut(&out)
	root.SetErr(&out)
	if err := root.Execute(); err != nil {
		t.Fatalf("join: %v\n%s", err, out.String())
	}
	plist := f.read(t, "Library/LaunchAgents/dev.contextdrop.daemon.plist")
	// --read-only is the older name for --accept none, and asks nothing more.
	if !strings.Contains(plist, "<string>"+f.path("code")+"</string>") || !strings.Contains(plist, "<string>--accept</string>\n\t\t<string>none</string>") {
		t.Errorf("plist does not share ~/code read-only:\n%s", plist)
	}
	// Each question lists its own changes, before anything is changed.
	asked := out.String()
	tools, reply := strings.Index(asked, "Add Context Drop's tools (MCP)"), strings.Index(asked, "Let agents answer people")
	if tools < 0 || reply < tools {
		t.Fatalf("did not ask about the tools and then about reply:\n%s", asked)
	}
	for _, change := range []string{"Codex: MCP server", "Pi: extension in"} {
		if at := strings.Index(asked, change); at < 0 || at > tools {
			t.Errorf("the tools question does not list %q:\n%s", change, asked)
		}
	}
	if allow := strings.Index(asked, "Codex: allow `context-drop reply`"); allow < tools || allow > reply {
		t.Errorf("the reply question does not list its changes:\n%s", asked)
	}
	if strings.Contains(f.commands(), "mcp add") {
		t.Errorf("added the MCP server after a no:\n%s", f.commands())
	}
	if _, err := os.Stat(f.path(".pi")); !os.IsNotExist(err) {
		t.Errorf("added Pi's extension after a no: %v", err)
	}
	if !strings.Contains(f.read(t, ".claude/settings.json"), replyRule) {
		t.Errorf("Claude Code does not allow reply after a yes")
	}
	if !strings.Contains(f.read(t, ".codex/rules/context-drop.rules"), `"context-drop", "reply"`) {
		t.Errorf("Codex does not allow reply after a yes")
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
	if _, err := os.Stat(f.path(".pi")); !os.IsNotExist(err) {
		t.Errorf("added Pi's extension: %v", err)
	}
	if !strings.Contains(f.read(t, ".claude/settings.json"), replyRule) {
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
	for _, want := range []string{`ExecStart="/opt/bin/context-drop" "daemon" "--share-all" "--accept" "mine"`, `Environment="PATH=/opt/bin:/usr/bin"`, "Restart=always", "WantedBy=default.target"} {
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
	if err != nil || !strings.HasPrefix(out, "context-drop join --server "+srv.URL+" cdi_") {
		t.Fatalf("invite: %q, %v", out, err)
	}
	args := strings.Fields(out)[2:] // the command, as the other machine runs it

	t.Setenv("CONTEXT_DROP_HOME", t.TempDir())
	out, _, err = executeRoot(t, append([]string{"join", "--name", "devbox", "--no-daemon", "--no-agents"}, args...)...)
	if err != nil || !strings.Contains(out, "Joined org acme as devbox") {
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
	if !strings.Contains(out, "Approve this machine in your browser: "+*opened+" (code ") || !strings.Contains(out, "Joined org lab as laptop.") {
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
	if err == nil || !strings.Contains(err.Error(), "context-drop invite") {
		t.Fatalf("join with no invite: %v", err)
	}
}
