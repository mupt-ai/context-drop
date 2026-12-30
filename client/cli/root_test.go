package cli

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core/config"
)

func executeRoot(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := NewRootCommand(BuildInfo{Version: "test", Commit: "abc", Date: "2026-05-23"})
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

func useTempCLIConfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("CONTEXT_DROP_HOME", t.TempDir())
	t.Setenv("CONTEXT_DROP_CONFIG", path)
	return path
}

func TestPublicCommandSurface(t *testing.T) {
	cmd := NewRootCommand(BuildInfo{})
	var names []string
	for _, child := range cmd.Commands() {
		names = append(names, child.Name())
	}
	sort.Strings(names)
	want := []string{"_through", "agy", "approvals", "ask", "briefing", "call", "claude", "codex", "daemon", "deploy", "extension", "group", "hire", "inbox", "init", "invite", "join", "keys", "leave", "link", "list", "machines", "mcp", "mods", "opencode", "pi", "plugin", "read", "reply", "send", "setup", "share", "start", "stop", "style", "uninstall", "unshare", "update", "upload", "version", "web", "whoami"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("commands = %v, want %v", names, want)
	}
}

func TestHelpListsOnlyTheCommandsPeopleRun(t *testing.T) {
	cmd := NewRootCommand(BuildInfo{})
	var names []string
	for _, child := range cmd.Commands() {
		if !child.Hidden {
			names = append(names, child.Name())
		}
	}
	sort.Strings(names)
	// Not listed, and still run: harnesses run mcp and briefing, the service runs daemon, `cdrop
	// MOD` runs call, init is `setup --new-org`, and the five that start a harness here are named in one
	// line of the root's help.
	want := []string{"approvals", "ask", "extension", "group", "hire", "inbox", "link", "list", "machines", "mods", "plugin", "read", "reply", "send", "setup", "share", "start", "stop", "style", "uninstall", "unshare", "update", "upload", "web", "whoami"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("listed commands = %v, want %v", names, want)
	}
}

func TestHiddenCommandsStillRunAndHaveTheirNewNames(t *testing.T) {
	root, _, err := executeRoot(t, "--help")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"help", "keys", "join", "leave", "invite", "deploy", "version"} {
		if strings.Contains(root, "\n  "+name+" ") {
			t.Errorf("help lists %s:\n%s", name, root)
		}
		if out, _, err := executeRoot(t, name, "--help"); err != nil || !strings.Contains(out, "cdrop "+name) {
			t.Errorf("%s --help: %v\n%s", name, err, out)
		}
	}
	for _, path := range [][]string{{"machines", "invite"}, {"mods", "deploy"}, {"style"}, {"group", "list"}} {
		if out, _, err := executeRoot(t, append(path, "--help")...); err != nil || !strings.Contains(out, "cdrop "+strings.Join(path, " ")) {
			t.Errorf("%v --help: %v\n%s", path, err, out)
		}
	}
}

func TestVersionFlagPrintsWhatTheVersionCommandDoes(t *testing.T) {
	flag, _, err := executeRoot(t, "--version")
	if err != nil {
		t.Fatal(err)
	}
	if command, _, _ := executeRoot(t, "version"); flag != command || flag != "cdrop test (abc, 2026-05-23)\n" {
		t.Fatalf("--version = %q, version = %q", flag, command)
	}
}

func TestCallHelpIsHelpForCallNotAModNamedHelp(t *testing.T) {
	out, _, err := executeRoot(t, "call", "--help")
	if err != nil || !strings.Contains(out, "Run a mod and print what it returns") {
		t.Fatalf("call --help: %v\n%s", err, out)
	}
}

func TestRootShowsHelpAndUploadIsExplicit(t *testing.T) {
	useTempCLIConfig(t)
	stdout, _, err := executeRoot(t)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "Agents:") || !strings.Contains(stdout, "upload") {
		t.Fatalf("root help = %q", stdout)
	}
	// A command without a section lands under cobra's "Additional Commands", out of place. Hidden
	// commands are in no section and are not listed: harnesses run mcp, people don't.
	if strings.Contains(stdout, "Additional Commands") {
		t.Fatalf("a command has no help section:\n%s", stdout)
	}
	if strings.Contains(stdout, "\n  mcp ") {
		t.Fatalf("help lists mcp:\n%s", stdout)
	}
	file := filepath.Join(t.TempDir(), "hello.txt")
	if err := os.WriteFile(file, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeRoot(t, file); err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("root shorthand error = %v", err)
	}
}

func TestUploadAndVersionCommands(t *testing.T) {
	useTempCLIConfig(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/files" || r.Method != http.MethodPost {
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer secret" {
			t.Fatalf("authorization = %q", got)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprint(w, `{"id":"file-1","url":"http://example.test/f/file-1","expires_at":"2026-05-23T12:00:00Z","content_type":"text/plain","size":5}`)
	}))
	defer server.Close()
	if err := config.SaveCLIConfig(config.CLIConfig{Endpoint: server.URL, UploadToken: "secret", DefaultTTL: time.Hour}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "hello.txt")
	if err := os.WriteFile(file, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, _, err := executeRoot(t, "upload", file)
	if err != nil || !strings.Contains(stdout, "http://example.test/f/file-1") {
		t.Fatalf("upload = %q, %v", stdout, err)
	}
	stdout, _, err = executeRoot(t, "version")
	if err != nil || !strings.Contains(stdout, "cdrop test") {
		t.Fatalf("version = %q, %v", stdout, err)
	}
}

func TestUploadRequiresEndpoint(t *testing.T) {
	useTempCLIConfig(t)
	file := filepath.Join(t.TempDir(), "hello.txt")
	if err := os.WriteFile(file, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := executeRoot(t, "upload", file)
	if err == nil || !strings.Contains(err.Error(), "endpoint is required") {
		t.Fatalf("error = %v", err)
	}
}

func TestUploadDoesNotMoveSecrets(t *testing.T) {
	useTempCLIConfig(t)
	if err := config.SaveCLIConfig(config.CLIConfig{Endpoint: "https://original.test", UploadToken: "private"}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "hello.txt")
	if err := os.WriteFile(file, []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("upload body replayed") }))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("token reached a different endpoint")
		}
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	for _, args := range [][]string{{"upload", file, "--endpoint", server.URL}, {"upload", file}} {
		if len(args) == 2 {
			t.Setenv("CONTEXT_DROP_ENDPOINT", server.URL)
		}
		if _, _, err := executeRoot(t, args...); err == nil || !strings.Contains(err.Error(), "307") {
			t.Fatalf("redirect: %v", err)
		}
	}
}
