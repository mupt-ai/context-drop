package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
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
	want := []string{"agy", "briefing", "call", "claude", "codex", "daemon", "delete-org", "deploy", "init", "invite", "join", "leave", "linear", "list", "machines", "mcp", "mods", "muse", "opencode", "pi", "read", "reply", "send", "setup", "share", "slack", "start", "stop", "uninstall", "unshare", "update", "version", "web"}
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
	// Not listed, and still run: harnesses run mcp and briefing, the service runs daemon, `context-drop
	// MOD` runs call, init is `setup --new-org`, and the six that start a harness here are named in one
	// line of the root's help.
	want := []string{"delete-org", "deploy", "invite", "join", "leave", "linear", "list", "machines", "mods", "read", "reply", "send", "setup", "share", "slack", "start", "stop", "uninstall", "unshare", "update", "version", "web"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("listed commands = %v, want %v", names, want)
	}
}

func TestVersionFlagPrintsWhatTheVersionCommandDoes(t *testing.T) {
	flag, _, err := executeRoot(t, "--version")
	if err != nil {
		t.Fatal(err)
	}
	if command, _, _ := executeRoot(t, "version"); flag != command || flag != "context-drop test (abc, 2026-05-23)\n" {
		t.Fatalf("--version = %q, version = %q", flag, command)
	}
}

func TestCallHelpIsHelpForCallNotAModNamedHelp(t *testing.T) {
	out, _, err := executeRoot(t, "call", "--help")
	if err != nil || !strings.Contains(out, "Run a mod and print what it returns") {
		t.Fatalf("call --help: %v\n%s", err, out)
	}
}

func TestRootShowsHelp(t *testing.T) {
	useTempCLIConfig(t)
	stdout, _, err := executeRoot(t)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "Agents:") {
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
