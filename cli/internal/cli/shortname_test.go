package cli

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// An install from before the CLI was named cdrop leaves a context-drop link, and a service or harness
// set up through it is rewritten to name cdrop.
func TestDaemonExeNamesCdropNotTheOldLink(t *testing.T) {
	old := selfExe
	t.Cleanup(func() { selfExe = old })
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	bin, link := filepath.Join(dir, "cdrop"), filepath.Join(dir, "context-drop")
	if err := os.WriteFile(bin, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("cdrop", link); err != nil {
		t.Fatal(err)
	}
	selfExe = func() (string, error) { return link, nil }
	if exe, err := daemonExe(); err != nil || exe != bin {
		t.Fatalf("daemonExe() = %q (%v), want %q", exe, err, bin)
	}

	// A context-drop that is some other file than cdrop keeps its own path.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(link, []byte("a different build"), 0o755); err != nil {
		t.Fatal(err)
	}
	if exe, err := daemonExe(); err != nil || exe != link {
		t.Fatalf("daemonExe() = %q (%v), want %q", exe, err, link)
	}
}

// uninstall removes this binary, and with it the context-drop link an older install left beside it,
// whichever name it was run by. A context-drop that is some other program is not Context Drop's to remove.
func TestUninstallRemovesTheOldLinkWithTheBinary(t *testing.T) {
	f, _, _ := joinedMachine(t)
	if err := os.Symlink("cdrop", f.path("bin/context-drop")); err != nil {
		t.Fatal(err)
	}
	if out, stderr, err := executeRoot(t, "uninstall", "--yes"); err != nil {
		t.Fatalf("uninstall: %v\n%s%s", err, out, stderr)
	}
	for _, file := range []string{"bin/cdrop", "bin/context-drop"} {
		if _, err := os.Lstat(f.path(file)); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", file, err)
		}
	}

	// Run through the old link, the same: the link and what it points at.
	f, _, _ = joinedMachine(t)
	if err := os.Symlink("cdrop", f.path("bin/context-drop")); err != nil {
		t.Fatal(err)
	}
	selfExe = func() (string, error) { return f.path("bin/context-drop"), nil }
	if out, stderr, err := executeRoot(t, "uninstall", "--yes"); err != nil {
		t.Fatalf("uninstall through the old link: %v\n%s%s", err, out, stderr)
	}
	for _, file := range []string{"bin/cdrop", "bin/context-drop"} {
		if _, err := os.Lstat(f.path(file)); !os.IsNotExist(err) {
			t.Errorf("through the old link, %s is still there: %v", file, err)
		}
	}

	// Another program named context-drop stays.
	f, _, _ = joinedMachine(t)
	if err := os.WriteFile(f.path("bin/context-drop"), []byte("someone else's"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, stderr, err := executeRoot(t, "uninstall", "--yes"); err != nil {
		t.Fatalf("uninstall beside another context-drop: %v\n%s%s", err, out, stderr)
	}
	if got, err := os.ReadFile(f.path("bin/context-drop")); err != nil || string(got) != "someone else's" {
		t.Fatalf("the other program was removed or changed: %q, %v", got, err)
	}
}

// A binary from before this migration updates itself to one that has it, as context-drop, and restarts
// the daemon onto it. The daemon migrates, so one update is enough: cdrop is the binary, context-drop a
// link to it.
func TestTheDaemonGivesAnUpdatedBinaryItsCdropName(t *testing.T) {
	old := selfExe
	t.Cleanup(func() { selfExe = old })
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	legacy := filepath.Join(dir, "context-drop")
	if err := os.WriteFile(legacy, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	selfExe = func() (string, error) { return legacy, nil }
	var logged bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logged, nil))
	migrateOnStart(log)
	if data, err := os.ReadFile(filepath.Join(dir, "cdrop")); err != nil || string(data) != "binary" {
		t.Fatalf("cdrop = %q (%v), want the binary", data, err)
	}
	if dest, err := os.Readlink(legacy); err != nil || dest != "cdrop" {
		t.Fatalf("context-drop -> %q (%v), want a link to cdrop", dest, err)
	}
	if !strings.Contains(logged.String(), "installed this binary as cdrop") || !strings.Contains(logged.String(), "cdrop setup") {
		t.Fatalf("log = %q", logged.String())
	}
	// At the next login the daemon runs through the link, and nothing is said.
	logged.Reset()
	migrateOnStart(log)
	if logged.Len() != 0 {
		t.Fatalf("log = %q, want nothing", logged.String())
	}

	// Another program named cdrop stays, with one line in the log.
	dir, _ = filepath.EvalSymlinks(t.TempDir())
	legacy = filepath.Join(dir, "context-drop")
	os.WriteFile(legacy, []byte("binary"), 0o755)
	os.WriteFile(filepath.Join(dir, "cdrop"), []byte("someone else's"), 0o755)
	migrateOnStart(log)
	if got, _ := os.ReadFile(filepath.Join(dir, "cdrop")); string(got) != "someone else's" {
		t.Fatalf("the other program became %q", got)
	}
	if info, err := os.Lstat(legacy); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("context-drop changed: %v %v", info, err)
	}
	if strings.Count(logged.String(), "\n") != 1 || !strings.Contains(logged.String(), "another program") {
		t.Fatalf("log = %q, want one line saying cdrop is another program", logged.String())
	}
}

// An update where this user cannot write (a root-owned /usr/local/bin) changes nothing and gives the
// command that does it as root: the installer, or, where a cdrop beside context-drop is another program
// the installer would replace, the update itself.
func TestUpdateInAFolderItCannotWriteSaysHowToAsRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to any folder")
	}
	newFakeMachine(t, "linux")
	for _, otherCdrop := range []bool{false, true} {
		dir, _ := filepath.EvalSymlinks(t.TempDir())
		legacy := filepath.Join(dir, "context-drop")
		os.WriteFile(legacy, []byte("OLD"), 0o755)
		files := 1
		if otherCdrop {
			os.WriteFile(filepath.Join(dir, "cdrop"), []byte("someone else's"), 0o755)
			files = 2
		}
		os.Chmod(dir, 0o555)
		t.Cleanup(func() { os.Chmod(dir, 0o755) })
		selfExe = func() (string, error) { return legacy, nil }
		_, _, err := executeRoot(t, "update", "--version", "v0.4.0")
		want := "curl -fsSL https://contextdrop.dev/install.sh | sudo env CONTEXT_DROP_INSTALL_DIR=" + dir + " CONTEXT_DROP_VERSION=v0.4.0 bash"
		if otherCdrop {
			want = "sudo " + legacy + " update --version v0.4.0"
		}
		if err == nil || !strings.Contains(err.Error(), "nothing was changed") || !strings.HasSuffix(err.Error(), want) || !strings.Contains(err.Error(), " setup`") {
			t.Fatalf("other cdrop %v: err = %v, want it to end with %q", otherCdrop, err, want)
		}
		if otherCdrop && (strings.Contains(err.Error(), "install.sh") || !strings.Contains(err.Error(), "another program")) {
			t.Fatalf("other cdrop: err = %v, want no installer and a word about the other program", err)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != files {
			t.Fatalf("other cdrop %v: the folder holds %v", otherCdrop, entries)
		}
	}
}

// A service set up before the CLI was named cdrop runs the context-drop link. Setup run again writes it
// to run cdrop, as `cdrop update` says it will, though no choice changed.
func TestSetupMovesAServiceOffTheOldName(t *testing.T) {
	f, _, _ := joinedMachine(t)
	legacy := f.path("bin/context-drop")
	if err := os.WriteFile(legacy, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	selfExe = func() (string, error) { return legacy, nil }
	if _, err := installService(nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(legacy); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("cdrop", legacy); err != nil {
		t.Fatal(err)
	}
	selfExe = func() (string, error) { return f.path("bin/cdrop"), nil }

	out, stderr, err := executeRoot(t, "setup", "--yes", "--no-agents")
	if err != nil {
		t.Fatalf("setup: %v\n%s%s", err, out, stderr)
	}
	if argv, _, err := serviceArgv(); err != nil || len(argv) == 0 || argv[0] != f.path("bin/cdrop") {
		t.Fatalf("the service runs %q (%v), want %s\n%s", argv, err, f.path("bin/cdrop"), out)
	}
	if got := daemonArgsIn(t); got != "" {
		t.Errorf("the daemon's arguments changed to %q", got)
	}
}

// Where context-drop is the binary because cdrop is some other program, the service keeps running it,
// and setup has nothing to change.
func TestSetupLeavesAServiceOnTheOldNameWhenThatIsTheBinary(t *testing.T) {
	f, _, _ := joinedMachine(t)
	legacy := f.path("bin/context-drop")
	if err := os.WriteFile(legacy, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	selfExe = func() (string, error) { return legacy, nil }
	if _, err := installService(nil); err != nil {
		t.Fatal(err)
	}
	out, stderr, err := executeRoot(t, "setup", "--yes", "--no-agents")
	if err != nil {
		t.Fatalf("setup: %v\n%s%s", err, out, stderr)
	}
	if strings.Contains(out, "Daemon running") {
		t.Errorf("setup restarted the daemon:\n%s", out)
	}
	if argv, _, err := serviceArgv(); err != nil || len(argv) == 0 || argv[0] != legacy {
		t.Fatalf("the service runs %q (%v), want %s", argv, err, legacy)
	}
}

// A service that runs a context-drop elsewhere, some other binary than this cdrop, stays on it.
func TestSetupLeavesAServiceOnAnotherBinaryNamedContextDrop(t *testing.T) {
	f, _, _ := joinedMachine(t)
	other := f.path("elsewhere/context-drop")
	os.MkdirAll(filepath.Dir(other), 0o755)
	if err := os.WriteFile(other, []byte("another build"), 0o755); err != nil {
		t.Fatal(err)
	}
	selfExe = func() (string, error) { return other, nil }
	if _, err := installService(nil); err != nil {
		t.Fatal(err)
	}
	selfExe = func() (string, error) { return f.path("bin/cdrop"), nil }
	out, stderr, err := executeRoot(t, "setup", "--yes", "--no-agents")
	if err != nil {
		t.Fatalf("setup: %v\n%s%s", err, out, stderr)
	}
	if argv, _, err := serviceArgv(); err != nil || len(argv) == 0 || argv[0] != other {
		t.Fatalf("the service runs %q (%v), want %s", argv, err, other)
	}
}

// Harnesses set up before the CLI was named cdrop run its MCP server through the context-drop link.
// Setup points each at cdrop, changing nothing else in the entry.
func TestSetupPointsEachHarnessMCPServerAtCdrop(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude", "codex", "opencode", "muse", "agy", "pi")
	os.MkdirAll(f.path("bin"), 0o755)
	os.WriteFile(f.path("bin/cdrop"), []byte("binary"), 0o755)
	if err := os.Symlink("cdrop", f.path("bin/context-drop")); err != nil {
		t.Fatal(err)
	}
	selfExe = func() (string, error) { return f.path("bin/cdrop"), nil }
	old, exe := f.path("bin/context-drop"), f.path("bin/cdrop")
	q := strconv.Quote
	files := map[string]string{
		".claude.json":                          `{"numStartups": 3, "mcpServers": {"context-drop": {"type": "stdio", "command": ` + q(old) + `, "args": ["mcp"], "env": {}}}}`,
		".config/muse/settings.json":            `{"mcpServers": {"context-drop": {"command": ` + q(old) + `, "args": ["mcp"]}}}`,
		".gemini/config/mcp_config.json":        `{"mcpServers": {"context-drop": {"command": ` + q(old) + `, "args": ["mcp"]}}}`,
		".pi/agent/mcp.json":                    `{"mcpServers": {"context-drop": {"command": ` + q(old) + `, "args": ["mcp"]}}}`,
		".config/opencode/opencode.json":        `{"$schema": "https://opencode.ai/config.json", "mcp": {"context-drop": {"type": "local", "command": [` + q(old) + `, "mcp"], "enabled": true}}}`,
		".codex/config.toml":                    "model = \"gpt\"\n\n[mcp_servers.context-drop]\ndefault_tools_approval_mode = \"approve\"\ncommand = " + q(old) + "\nargs = [\"mcp\"]\n\n[projects.\"/x\"]\ntrust_level = \"trusted\"\n",
		".claude/settings.json":                 `{"permissions": {"allow": ["Bash(ls:*)", "mcp__context-drop__*", "Bash(context-drop:*)", "Bash(context-drop reply:*)", "Bash(cdrop:*)"]}}`,
		".gemini/antigravity-cli/settings.json": `{"permissions": {"allow": ["mcp(context-drop/*)", "command(context-drop)", "command(cdrop)"]}}`,
	}
	for rel, content := range files {
		os.MkdirAll(filepath.Dir(f.path(rel)), 0o755)
		os.WriteFile(f.path(rel), []byte(content), 0o600)
	}

	for range 2 { // the second run finds everything in place
		if out, stderr, err := executeRoot(t, "setup", "agents", "--yes", "--mcp", "--no-briefing"); err != nil {
			t.Fatalf("setup agents: %v\n%s%s", err, out, stderr)
		}
	}
	for _, kind := range []string{"claude", "codex", "opencode", "muse", "agy", "pi"} {
		if got := mcpCommand(kind, f.home); got != exe {
			t.Errorf("%s runs %q, want %s", kind, got, exe)
		}
	}
	if got := f.read(t, ".claude.json"); !strings.Contains(got, `"numStartups": 3`) || !strings.Contains(got, `"type": "stdio"`) || !strings.Contains(got, `"env": {}`) {
		t.Errorf("the rest of .claude.json changed:\n%s", got)
	}
	if got := f.read(t, ".config/opencode/opencode.json"); !strings.Contains(got, `"$schema"`) || !strings.Contains(got, `"enabled": true`) || !strings.Contains(got, `"mcp"
      ]`) {
		t.Errorf("opencode.json:\n%s", got)
	}
	want := strings.Replace(files[".codex/config.toml"], "command = "+q(old), "command = "+q(exe), 1)
	if got := f.read(t, ".codex/config.toml"); got != want {
		t.Errorf("config.toml:\n%s\nwant:\n%s", got, want)
	}
}

// An MCP server that runs some other binary named context-drop is left on it.
func TestSetupLeavesAnMCPServerOnAnotherContextDrop(t *testing.T) {
	f := newFakeMachine(t, "darwin", "pi")
	os.MkdirAll(f.path("bin"), 0o755)
	os.WriteFile(f.path("bin/cdrop"), []byte("binary"), 0o755)
	os.WriteFile(f.path("bin/context-drop"), []byte("another build"), 0o755)
	selfExe = func() (string, error) { return f.path("bin/cdrop"), nil }
	os.MkdirAll(f.path(".pi/agent"), 0o755)
	os.WriteFile(f.path(".pi/agent/mcp.json"), []byte(`{"mcpServers": {"context-drop": {"command": `+strconv.Quote(f.path("bin/context-drop"))+`, "args": ["mcp"]}}}`), 0o600)
	if out, stderr, err := executeRoot(t, "setup", "agents", "--yes"); err != nil {
		t.Fatalf("setup agents: %v\n%s%s", err, out, stderr)
	}
	if got := mcpCommand("pi", f.home); got != f.path("bin/context-drop") {
		t.Errorf("pi runs %q", got)
	}
}
