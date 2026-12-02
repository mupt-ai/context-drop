package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/agents"
)

func TestBriefingNamesTheOtherSessionsWithThisDirectoryFirstAndNotTheOneItBriefs(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	me, elsewhere, here := f.agent(11, "/work/app"), f.agent(12, "/work/other"), f.agent(13, "/work/app/api")
	f.inside(11)

	out, _, err := executeRoot(t, "briefing", "--cwd", "/work/app")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, briefingAbout+"\n") {
		t.Errorf("the briefing does not open by saying what Context Drop is for:\n%s", out)
	}
	if strings.Contains(out, me) {
		t.Errorf("the briefing lists the session it briefs:\n%s", out)
	}
	if h, e := strings.Index(out, here), strings.Index(out, elsewhere); h < 0 || e < 0 || h > e {
		t.Errorf("want %s (in this directory) listed before %s:\n%s", here, elsewhere, out)
	}
	if !strings.Contains(out, "(2; the first 1 in this directory)") {
		t.Errorf("the briefing does not say how many sessions there are:\n%s", out)
	}
}

func TestBriefingAsAHookTakesTheSessionsDirectoryFromTheHarness(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	elsewhere, here := f.agent(12, "/work/other"), f.agent(13, "/work/app")

	run := func(stdin string) string {
		t.Helper()
		var out bytes.Buffer
		cmd := NewRootCommand(BuildInfo{Version: "test"})
		cmd.SetOut(&out)
		cmd.SetIn(strings.NewReader(stdin))
		cmd.SetArgs([]string{"briefing", "--hook"})
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	out := run(`{"session_id":"abc","cwd":"/work/app","hook_event_name":"SessionStart","source":"startup"}`)
	if h, e := strings.Index(out, here), strings.Index(out, elsewhere); h < 0 || e < 0 || h > e {
		t.Errorf("want %s (in the hook's directory) listed before %s:\n%s", here, elsewhere, out)
	}
	// A harness that gives the hook nothing it understands still gets a briefing.
	if out := run("not json"); !strings.HasPrefix(out, briefingAbout) || !strings.Contains(out, here) {
		t.Errorf("the briefing without the harness's JSON:\n%s", out)
	}
}

func TestBriefingOnAMachineWithNoOtherSessionSaysSo(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	f.agent(11, "/work/app")
	f.inside(11)
	out, _, err := executeRoot(t, "briefing")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, briefingAbout) || !strings.Contains(out, "No other agent session was running on this machine") {
		t.Errorf("briefing:\n%s", out)
	}
}

// sessionStartCommands are the commands a harness's hooks file runs as a session starts.
func sessionStartCommands(t *testing.T, raw string) []string {
	t.Helper()
	var file struct {
		Hooks struct {
			SessionStart []hookGroup `json:"SessionStart"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(raw), &file); err != nil {
		t.Fatalf("%v:\n%s", err, raw)
	}
	var commands []string
	for _, g := range file.Hooks.SessionStart {
		for _, h := range g.Hooks {
			commands = append(commands, h.Command)
		}
	}
	return commands
}

func TestSetupAgentsAddsTheBriefingToEveryHarnessThatRunsSomethingAtSessionStart(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude", "codex", "pi", "opencode")
	// A person's own session-start hook stays; a briefing hook from a binary that has since moved goes.
	os.MkdirAll(f.path(".claude"), 0o755)
	os.WriteFile(f.path(".claude/settings.json"), []byte(`{"model": "opus", "hooks": {"Stop": [{"hooks": [{"type": "command", "command": "say done"}]}], `+
		`"SessionStart": [{"matcher": "startup", "hooks": [{"type": "command", "command": "~/notes.sh"}]}, `+
		`{"hooks": [{"type": "command", "command": "/old/place/context-drop briefing --hook", "timeout": 10}]}]}}`), 0o600)
	// A person's own rules for OpenCode stay too, around a note from an earlier version.
	os.MkdirAll(f.path(".config/opencode"), 0o755)
	os.WriteFile(f.path(".config/opencode/AGENTS.md"), []byte("Use tabs.\n\n"+block("An older note.")+"\nNever force-push.\n"), 0o600)

	for range 2 { // the second run finds everything in place
		if out, stderr, err := executeRoot(t, "setup", "agents", "--yes"); err != nil {
			t.Fatalf("setup agents: %v\n%s%s", err, out, stderr)
		}
	}
	settings := f.read(t, ".claude/settings.json")
	if got := strings.Join(sessionStartCommands(t, settings), " | "); got != "~/notes.sh | /opt/bin/context-drop briefing --hook" {
		t.Errorf("Claude Code's session-start hooks = %s", got)
	}
	if !strings.Contains(settings, `"say done"`) || !strings.Contains(settings, `"model": "opus"`) || !strings.Contains(settings, `"matcher": "startup"`) {
		t.Errorf("the rest of the settings changed:\n%s", settings)
	}
	if got := strings.Join(sessionStartCommands(t, f.read(t, ".codex/hooks.json")), " | "); got != "/opt/bin/context-drop briefing --hook" {
		t.Errorf("Codex's session-start hooks = %s", got)
	}
	if ext := f.read(t, ".pi/agent/extensions/context-drop-briefing.ts"); ext != string(agents.PiBriefing) {
		t.Errorf("Pi did not get the briefing extension")
	}
	// OpenCode runs nothing at session start, so its rules file says what Context Drop is for.
	if got, want := f.read(t, ".config/opencode/AGENTS.md"), "Use tabs.\n\n"+block(briefingAbout)+"\nNever force-push.\n"; got != want {
		t.Errorf("OpenCode's rules:\n%s\nwant:\n%s", got, want)
	}
}

func TestSetupAgentsTellsWhoeverRunsItThatCodexMustBeToldToTrustTheHook(t *testing.T) {
	newFakeMachine(t, "darwin", "codex")
	out, _, err := executeRoot(t, "setup", "agents", "--yes")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "✓ Codex: session-start hook in ~/.codex/hooks.json (then trust it: run /hooks in Codex)") {
		t.Errorf("setup agents said:\n%s", out)
	}
}

func TestNoBriefingLeavesTheSessionStartHooksOut(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude", "codex", "pi", "opencode")
	if out, stderr, err := executeRoot(t, "setup", "agents", "--yes", "--no-briefing"); err != nil {
		t.Fatalf("setup agents: %v\n%s%s", err, out, stderr)
	}
	if strings.Contains(f.read(t, ".claude/settings.json"), "briefing") {
		t.Errorf("Claude Code got the hook:\n%s", f.read(t, ".claude/settings.json"))
	}
	for _, file := range []string{".codex/hooks.json", ".pi/agent/extensions/context-drop-briefing.ts", ".config/opencode/AGENTS.md"} {
		if _, err := os.Stat(f.path(file)); !os.IsNotExist(err) {
			t.Errorf("wrote %s: %v", file, err)
		}
	}
}

func TestSetupLeavesACodexConfigThatDeclaresHooksInlineAloneAndSaysWhatToAdd(t *testing.T) {
	f := newFakeMachine(t, "darwin", "codex")
	os.MkdirAll(f.path(".codex"), 0o755)
	config := "model = \"gpt\"\n\n[[hooks.Stop]]\n\n[[hooks.Stop.hooks]]\ntype = \"command\"\ncommand = \"say done\"\n"
	os.WriteFile(f.path(".codex/config.toml"), []byte(config), 0o600)

	out, stderr, err := executeRoot(t, "setup", "agents", "--yes", "--no-mcp", "--no-reply")
	if err == nil || !strings.Contains(out+stderr, "/opt/bin/context-drop briefing --hook") {
		t.Errorf("want a failure that names the command to add; got %v:\n%s%s", err, out, stderr)
	}
	if _, err := os.Stat(f.path(".codex/hooks.json")); !os.IsNotExist(err) {
		t.Errorf("wrote hooks.json beside inline hooks: %v", err)
	}
	if got := f.read(t, ".codex/config.toml"); got != config {
		t.Errorf("config.toml changed:\n%s", got)
	}

	// Once the person has added it there, setup finds it and has nothing left to do.
	added := config + "\n[[hooks.SessionStart]]\n\n[[hooks.SessionStart.hooks]]\ntype = \"command\"\ncommand = \"/opt/bin/context-drop briefing --hook\"\n"
	os.WriteFile(f.path(".codex/config.toml"), []byte(added), 0o600)
	out, stderr, err = executeRoot(t, "setup", "agents", "--yes", "--no-mcp", "--no-reply")
	if err != nil || !strings.Contains(out, "Nothing to change") {
		t.Errorf("setup after the hook was added inline: %v\n%s%s", err, out, stderr)
	}
}

func TestBriefingCommandQuotesABinaryPathAShellWouldSplit(t *testing.T) {
	for exe, want := range map[string]string{
		"/opt/bin/context-drop":          "/opt/bin/context-drop briefing --hook",
		"/Users/a b/bin/context-drop":    "'/Users/a b/bin/context-drop' briefing --hook",
		"/Users/o'neil/bin/context-drop": `'/Users/o'\''neil/bin/context-drop' briefing --hook`,
	} {
		if got := briefingCommand(exe); got != want || !isBriefingHook(got) {
			t.Errorf("briefingCommand(%q) = %q, want %q", exe, got, want)
		}
	}
}

func TestTheNoteInARulesFileStartsAFileThatIsNotThereAndEndsOneThatIs(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	if err := writeBlock(f.path("new/AGENTS.md"), "A note."); err != nil {
		t.Fatal(err)
	}
	if got := f.read(t, "new/AGENTS.md"); got != block("A note.") {
		t.Errorf("a new rules file:\n%s", got)
	}
	os.WriteFile(f.path("AGENTS.md"), []byte("Use tabs."), 0o644)
	if err := writeBlock(f.path("AGENTS.md"), "A note."); err != nil {
		t.Fatal(err)
	}
	if got := f.read(t, "AGENTS.md"); got != "Use tabs.\n\n"+block("A note.") || !fileHasBlock(f.path("AGENTS.md"), "A note.") {
		t.Errorf("a rules file with rules in it:\n%s", got)
	}
}

func TestMuseCodeAndAntigravityGetTheBriefingAsAPluginEachInstallsItself(t *testing.T) {
	f := newFakeMachine(t, "darwin", "muse", "agy")
	if out, stderr, err := executeRoot(t, "setup", "agents", "--yes", "--no-mcp"); err != nil {
		t.Fatalf("setup agents: %v\n%s%s", err, out, stderr)
	}
	// Each harness is handed a folder to install, the way it installs any plugin.
	muse, agy := f.path(".context-drop/plugins/muse/context-drop"), f.path(".context-drop/plugins/agy/context-drop")
	for _, want := range []string{"muse plugins install " + muse + " --scope user", "agy plugin install " + agy} {
		if !strings.Contains(f.commands(), want) {
			t.Errorf("did not run %q; ran:\n%s", want, f.commands())
		}
	}
	if got := strings.Join(sessionStartCommands(t, f.read(t, ".context-drop/plugins/muse/context-drop/hooks/hooks.json")), " | "); got != "/opt/bin/context-drop briefing --hook" {
		t.Errorf("Muse Code's plugin runs %q at session start", got)
	}
	if got := f.read(t, ".context-drop/plugins/agy/context-drop/hooks.json"); got != `{"briefing":{"SessionStart":[{"command":"/opt/bin/context-drop briefing --as antigravity --hook","timeout":10,"type":"command"}]}}`+"\n" {
		t.Errorf("Antigravity's plugin hooks:\n%s", got)
	}
	for _, manifest := range []string{".context-drop/plugins/muse/context-drop/.claude-plugin/plugin.json", ".context-drop/plugins/agy/context-drop/plugin.json"} {
		if got := f.read(t, manifest); !strings.Contains(got, `"name":"context-drop"`) || !strings.Contains(got, `"version":"1.0.0"`) {
			t.Errorf("%s:\n%s", manifest, got)
		}
	}

	// Once each harness has its copy (Antigravity in its plugins folder, Muse Code in the cache its
	// record of installed plugins names), there is nothing left to do.
	os.CopyFS(f.path(".gemini/config/plugins/context-drop"), os.DirFS(agy))
	os.CopyFS(f.path(".local/share/muse/plugins/cache/local/context-drop/abc/package"), os.DirFS(muse))
	os.WriteFile(f.path(".local/share/muse/plugins/installed.json"), []byte(`{"version":1,"plugins":{"context-drop":{"cache_path":"plugins/cache/local/context-drop/abc/package"}}}`), 0o644)
	out, _, err := executeRoot(t, "setup", "agents", "--yes", "--no-mcp")
	if err != nil || !strings.Contains(out, "Nothing to change") {
		t.Errorf("setup agents with both plugins installed: %v\n%s", err, out)
	}
}

func TestNoBriefingInstallsNoPlugin(t *testing.T) {
	f := newFakeMachine(t, "darwin", "muse", "agy")
	if out, stderr, err := executeRoot(t, "setup", "agents", "--yes", "--no-briefing"); err != nil {
		t.Fatalf("setup agents: %v\n%s%s", err, out, stderr)
	}
	if strings.Contains(f.commands(), "install") {
		t.Errorf("installed a plugin:\n%s", f.commands())
	}
	if _, err := os.Stat(f.path(".context-drop/plugins")); !os.IsNotExist(err) {
		t.Errorf("wrote a plugin: %v", err)
	}
}

func TestBriefingForAntigravityIsTheJSONItsHooksHandASession(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	other := f.agent(12, "/work/app")
	var out bytes.Buffer
	cmd := NewRootCommand(BuildInfo{Version: "test"})
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(`{"conversationId":"74dc","cwd":"/work/app","hookEventName":"SessionStart"}`))
	cmd.SetArgs([]string{"briefing", "--as", "antigravity", "--hook"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	var got struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || len(got.InjectSteps) != 1 {
		t.Fatalf("%v:\n%s", err, out.String())
	}
	if text := got.InjectSteps[0].SystemMessage.SystemMessage; !strings.HasPrefix(text, briefingAbout) || !strings.Contains(text, other) || !strings.Contains(text, "all in this directory") {
		t.Errorf("the text Antigravity gives the session:\n%s", text)
	}
}

// Antigravity asks before every call of a Context Drop tool, even in auto mode, until its settings allow
// them. Setup allows them, and `context-drop reply`, keeping what the person had.
func TestSetupAllowsContextDropsToolsInAntigravity(t *testing.T) {
	f := newFakeMachine(t, "darwin", "agy")
	path := ".gemini/antigravity-cli/settings.json"
	os.MkdirAll(f.path(".gemini/antigravity-cli"), 0o755)
	os.WriteFile(f.path(path), []byte(`{"colorScheme":"dark","permissions":{"allow":["command(git)"],"deny":["command(rm)"]}}`), 0o600)

	if out, stderr, err := executeRoot(t, "setup", "agents", "--yes"); err != nil {
		t.Fatalf("setup agents: %v\n%s%s", err, out, stderr)
	}
	var got struct {
		ColorScheme string
		Permissions struct{ Allow, Deny []string }
	}
	if err := json.Unmarshal([]byte(f.read(t, path)), &got); err != nil {
		t.Fatal(err)
	}
	want := []string{"command(git)", agyToolsRule, agyReplyRule, agyCdropReplyRule}
	if !slices.Equal(got.Permissions.Allow, want) || !slices.Equal(got.Permissions.Deny, []string{"command(rm)"}) || got.ColorScheme != "dark" {
		t.Fatalf("settings = %+v, want allow %v and the rest as it was", got, want)
	}

	// Run again, nothing is added twice.
	if _, _, err := executeRoot(t, "setup", "agents", "--yes"); err != nil {
		t.Fatal(err)
	}
	if again := f.read(t, path); strings.Count(again, agyToolsRule) != 1 || strings.Count(again, agyReplyRule) != 1 || strings.Count(again, agyCdropReplyRule) != 1 {
		t.Fatalf("after a second setup:\n%s", again)
	}

	// --no-reply leaves the reply rule out, and the tools are still allowed.
	g := newFakeMachine(t, "darwin", "agy")
	if _, _, err := executeRoot(t, "setup", "agents", "--yes", "--no-reply"); err != nil {
		t.Fatal(err)
	}
	if s := g.read(t, path); !strings.Contains(s, agyToolsRule) || strings.Contains(s, agyReplyRule) || strings.Contains(s, agyCdropReplyRule) {
		t.Fatalf("with --no-reply:\n%s", s)
	}
}
