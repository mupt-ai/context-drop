package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmbeddedSkillMatchesStandalone(t *testing.T) {
	if !fileHas("../../skills/context-drop/SKILL.md", cliSkill) {
		t.Fatal("refresh the embedded skill with go generate ./client/cli")
	}
}

func TestSetupAgentsDefaultsToCLISkill(t *testing.T) {
	f := newFakeMachine(t, "darwin", harnessKinds...)
	for run := 0; run < 2; run++ {
		out, stderr, err := executeRoot(t, "setup", "agents", "--yes")
		if err != nil || (run == 1 && !strings.Contains(out, "Nothing to change")) {
			t.Fatalf("run %d: %v\n%s%s", run, err, out, stderr)
		}
	}
	if ran := f.commands(); ran != "" {
		t.Errorf("unexpected harness commands: %s", ran)
	}
	for _, kind := range harnessKinds {
		if hasMCP(kind, f.home) {
			t.Errorf("registered MCP for %s", kind)
		}
	}
	for _, dir := range []string{".claude", ".codex", ".config/opencode", ".pi/agent", ".gemini/config"} {
		if got := f.read(t, filepath.Join(dir, "skills/context-drop/SKILL.md")); got != markedSkill(cliSkill) {
			t.Errorf("wrong skill in %s", dir)
		}
	}
	if settings := f.read(t, ".claude/settings.json"); strings.Contains(settings, "SessionStart") || !strings.Contains(settings, claudeRules[1]) {
		t.Errorf("unexpected settings: %s", settings)
	}
	for _, path := range []string{".codex/hooks.json", ".config/opencode/AGENTS.md", ".pi/agent/extensions", ".context-drop/plugins"} {
		if _, err := os.Stat(f.path(path)); !os.IsNotExist(err) {
			t.Errorf("unexpected %s: %v", path, err)
		}
	}
}

func TestSetupPreservesSkillEditsAndExistingIntegrations(t *testing.T) {
	f := newFakeMachine(t, "darwin", "opencode", "claude", "codex")
	const skill = ".claude/skills/context-drop/SKILL.md"
	if err := writeFile(f.path(skill), []byte(cliSkill), 0644); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		if out, stderr, err := executeRoot(t, args...); err != nil {
			t.Fatalf("%v: %v\n%s%s", args, err, out, stderr)
		}
	}
	run("setup", "agents", "--agents", "opencode", "--mcp")
	if _, err := os.Stat(f.path(".config/opencode/AGENTS.md")); !os.IsNotExist(err) {
		t.Fatal("MCP enabled briefing")
	}
	run("setup", "agents", "--agents", "opencode", "--briefing")
	const edited = ".config/opencode/skills/context-drop/SKILL.md"
	files := map[string]string{skill: cliSkill, edited: f.read(t, edited) + "my notes\n"}
	if err := os.WriteFile(f.path(edited), []byte(files[edited]), 0644); err != nil {
		t.Fatal(err)
	}
	mcp, note := ".config/opencode/opencode.json", ".config/opencode/AGENTS.md"
	server, rules := f.read(t, mcp), f.read(t, note)
	run("setup", "agents", "--yes")
	if f.read(t, mcp) != server || f.read(t, note) != rules {
		t.Fatal("rerun changed optional integrations")
	}
	run("uninstall", "--agents-only", "--yes")
	for path, want := range files {
		if f.read(t, path) != want {
			t.Errorf("changed %s", path)
		}
	}
	if _, err := os.Stat(skillPath("codex", f.home)); !os.IsNotExist(err) {
		t.Error("uninstall left its own skill behind")
	}
}

func TestAnUpdateRefreshesOnlyTheSkillSetupInstalled(t *testing.T) {
	newFakeMachine(t, "linux")
	home, err := userHome()
	if err != nil {
		t.Fatal(err)
	}
	old, own, none := skillPath("claude", home), skillPath("codex", home), skillPath("pi", home)
	for path, content := range map[string]string{old: markedSkill("an older skill"), own: "my own skill"} {
		if err := writeFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := executeRoot(t, "update", "--refresh-skill"); err != nil {
		t.Fatal(err)
	}
	if !fileHas(old, markedSkill(cliSkill)) || !fileHas(own, "my own skill") {
		t.Fatal("want the installed skill refreshed and the person's own left alone")
	}
	if _, err := os.Stat(none); !os.IsNotExist(err) {
		t.Fatalf("a skill was installed where there was none: %v", err)
	}
}
