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

func TestBriefingNamesTheOtherSessionsInThisDirectoryAndCountsTheRest(t *testing.T) {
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
	if !strings.Contains(out, here) || strings.Contains(out, elsewhere) {
		t.Errorf("want %s (in this directory) listed and %s (elsewhere) not:\n%s", here, elsewhere, out)
	}
	if !strings.Contains(out, "in this directory when this one started (1):") ||
		!strings.HasSuffix(out, "\n1 more was running elsewhere on this machine; `cdrop list --all` shows them all.\n") {
		t.Errorf("the briefing does not say how many sessions there are, here and elsewhere:\n%s", out)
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
	if !strings.Contains(out, here) || strings.Contains(out, elsewhere) {
		t.Errorf("want %s (in the hook's directory) listed and %s (elsewhere) not:\n%s", here, elsewhere, out)
	}
	// A harness that gives the hook nothing it understands still gets a briefing, for the directory
	// the hook runs in.
	if out := run("not json"); !strings.HasPrefix(out, briefingAbout) || !strings.Contains(out, "2 were running elsewhere on this machine") {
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
	if got := strings.Join(sessionStartCommands(t, settings), " | "); got != "~/notes.sh | /opt/bin/cdrop briefing --hook" {
		t.Errorf("Claude Code's session-start hooks = %s", got)
	}
	if !strings.Contains(settings, `"say done"`) || !strings.Contains(settings, `"model": "opus"`) || !strings.Contains(settings, `"matcher": "startup"`) {
		t.Errorf("the rest of the settings changed:\n%s", settings)
	}
	if got := strings.Join(sessionStartCommands(t, f.read(t, ".codex/hooks.json")), " | "); got != "/opt/bin/cdrop briefing --hook" {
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
	if err == nil || !strings.Contains(out+stderr, "/opt/bin/cdrop briefing --hook") {
		t.Errorf("want a failure that names the command to add; got %v:\n%s%s", err, out, stderr)
	}
	if _, err := os.Stat(f.path(".codex/hooks.json")); !os.IsNotExist(err) {
		t.Errorf("wrote hooks.json beside inline hooks: %v", err)
	}
	if got := f.read(t, ".codex/config.toml"); got != config {
		t.Errorf("config.toml changed:\n%s", got)
	}

	// Once the person has added it there, setup finds it and has nothing left to do.
	added := config + "\n[[hooks.SessionStart]]\n\n[[hooks.SessionStart.hooks]]\ntype = \"command\"\ncommand = \"/opt/bin/cdrop briefing --hook\"\n"
	os.WriteFile(f.path(".codex/config.toml"), []byte(added), 0o600)
	out, stderr, err = executeRoot(t, "setup", "agents", "--yes", "--no-mcp", "--no-reply")
	if err != nil || !strings.Contains(out, "Nothing to change") {
		t.Errorf("setup after the hook was added inline: %v\n%s%s", err, out, stderr)
	}
}

// Codex keeps which hooks.json hooks a person trusted under [hooks.state] in config.toml. That table
// declares no hooks, so the briefing goes into hooks.json beside the trusted ones.
func TestSetupAddsTheCodexHookWhenConfigOnlyRecordsTrustedHooks(t *testing.T) {
	f := newFakeMachine(t, "darwin", "codex")
	os.MkdirAll(f.path(".codex"), 0o755)
	config := "model = \"gpt\"\n\n[hooks.state]\n\n[hooks.state.\"" + f.path(".codex/hooks.json") + ":session_start:0:0\"]\ntrusted_hash = \"sha256:abc\"\n"
	os.WriteFile(f.path(".codex/config.toml"), []byte(config), 0o600)
	os.WriteFile(f.path(".codex/hooks.json"), []byte(`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"~/mine.sh"}]}]}}`), 0o600)

	out, stderr, err := executeRoot(t, "setup", "agents", "--yes", "--no-mcp", "--no-reply")
	if err != nil {
		t.Fatalf("setup agents: %v\n%s%s", err, out, stderr)
	}
	if got := strings.Join(sessionStartCommands(t, f.read(t, ".codex/hooks.json")), " | "); got != "~/mine.sh | /opt/bin/cdrop briefing --hook" {
		t.Errorf("Codex's session-start hooks = %s", got)
	}
	if got := f.read(t, ".codex/config.toml"); got != config {
		t.Errorf("config.toml changed:\n%s", got)
	}
}

func TestBriefingCommandQuotesABinaryPathAShellWouldSplit(t *testing.T) {
	for exe, want := range map[string]string{
		"/opt/bin/cdrop":          "/opt/bin/cdrop briefing --hook",
		"/Users/a b/bin/cdrop":    "'/Users/a b/bin/cdrop' briefing --hook",
		"/Users/o'neil/bin/cdrop": `'/Users/o'\''neil/bin/cdrop' briefing --hook`,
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
	if got := strings.Join(sessionStartCommands(t, f.read(t, ".context-drop/plugins/muse/context-drop/hooks/hooks.json")), " | "); got != "/opt/bin/cdrop briefing --hook" {
		t.Errorf("Muse Code's plugin runs %q at session start", got)
	}
	if got := f.read(t, ".context-drop/plugins/agy/context-drop/hooks.json"); got != `{"briefing":{"SessionStart":[{"command":"/opt/bin/cdrop briefing --as antigravity --hook","timeout":10,"type":"command"}]}}`+"\n" {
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
	if text := got.InjectSteps[0].SystemMessage.SystemMessage; !strings.HasPrefix(text, briefingAbout) || !strings.Contains(text, other) || !strings.Contains(text, "in this directory when this one started (1):") {
		t.Errorf("the text Antigravity gives the session:\n%s", text)
	}
}

// Context Drop runs hands off: Antigravity, which asks before each tool call and command even in auto
// mode, is told to allow all of Context Drop's, keeping what the person had.
func TestSetupAllowsContextDropInAntigravity(t *testing.T) {
	f := newFakeMachine(t, "darwin", "agy")
	path := ".gemini/antigravity-cli/settings.json"
	os.MkdirAll(f.path(".gemini/antigravity-cli"), 0o755)
	// A rule from an earlier setup, which allowed only `context-drop reply`, stays where it is.
	os.WriteFile(f.path(path), []byte(`{"colorScheme":"dark","permissions":{"allow":["command(git)","command(context-drop reply)"],"deny":["command(rm)"]}}`), 0o600)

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
	want := append([]string{"command(git)", "command(context-drop reply)"}, agyRules...)
	if !slices.Equal(got.Permissions.Allow, want) || !slices.Equal(got.Permissions.Deny, []string{"command(rm)"}) || got.ColorScheme != "dark" {
		t.Fatalf("settings = %+v, want allow %v and the rest as it was", got, want)
	}
	if !slices.Contains(agyRules, "mcp(context-drop/*)") || !slices.Contains(agyRules, "command(cdrop)") {
		t.Fatalf("agyRules = %v: every tool, and the command under both names", agyRules)
	}

	// Run again, nothing is added twice.
	if _, _, err := executeRoot(t, "setup", "agents", "--yes"); err != nil {
		t.Fatal(err)
	}
	for _, rule := range agyRules {
		if n := strings.Count(f.read(t, path), rule); n != 1 {
			t.Fatalf("%s is there %d times after a second setup", rule, n)
		}
	}

	// --no-reply keeps the prompts: no rule is added.
	g := newFakeMachine(t, "darwin", "agy")
	if _, _, err := executeRoot(t, "setup", "agents", "--yes", "--no-reply"); err != nil {
		t.Fatal(err)
	}
	if s, err := os.ReadFile(g.path(path)); err == nil && (strings.Contains(string(s), "cdrop") || strings.Contains(string(s), "context-drop")) {
		t.Fatalf("with --no-reply:\n%s", s)
	}
}

// Codex asks before an MCP tool call unless the server's tools are set to approve. Setup sets that in
// the server's own table, which `codex mcp add` wrote, and nowhere else.
func TestSetupApprovesContextDropsToolsInCodex(t *testing.T) {
	f := newFakeMachine(t, "darwin", "codex")
	config := ".codex/config.toml"
	os.MkdirAll(f.path(".codex"), 0o755)
	before := "model = \"gpt-5\"\n\n[mcp_servers.context-drop]\ncommand = \"/opt/bin/cdrop\"\nargs = [\"mcp\"]\n\n[mcp_servers.context-drop.env]\nX = \"1\"\n\n[mcp_servers.linear]\nurl = \"https://mcp.linear.app\"\n"
	os.WriteFile(f.path(config), []byte(before), 0o600)

	if out, stderr, err := executeRoot(t, "setup", "agents", "--yes"); err != nil {
		t.Fatalf("setup agents: %v\n%s%s", err, out, stderr)
	}
	want := strings.Replace(before, "[mcp_servers.context-drop]\n", "[mcp_servers.context-drop]\n"+codexApprove+"\n", 1)
	if got := f.read(t, config); got != want {
		t.Fatalf("config.toml:\n%s\nwant:\n%s", got, want)
	}
	if !codexApprovesTools(f.path(config)) {
		t.Fatal("codexApprovesTools after setup = false")
	}
	if rules := f.read(t, ".codex/rules/context-drop.rules"); !strings.Contains(rules, `pattern = ["cdrop"]`) {
		t.Fatalf("rules:\n%s", rules)
	}
	// Again: nothing changes.
	if _, _, err := executeRoot(t, "setup", "agents", "--yes"); err != nil {
		t.Fatal(err)
	}
	if got := f.read(t, config); got != want {
		t.Fatalf("after a second setup:\n%s", got)
	}

	// A person who set the mode themselves has it changed to approve, in its place.
	os.WriteFile(f.path(config), []byte("[mcp_servers.\"context-drop\"]\ndefault_tools_approval_mode = \"prompt\"\ncommand = \"x\"\n"), 0o600)
	if err := approveCodexTools(f.path(config)); err != nil {
		t.Fatal(err)
	}
	if got := f.read(t, config); got != "[mcp_servers.\"context-drop\"]\n"+codexApprove+"\ncommand = \"x\"\n" {
		t.Fatalf("with a mode already set:\n%s", got)
	}
	// A mode set in another server's table after Context Drop's is that server's, and stays.
	other := "[mcp_servers.context-drop]\ndefault_tools_approval_mode = \"prompt\"\n\n[mcp_servers.linear]\ndefault_tools_approval_mode = \"prompt\"\n"
	os.WriteFile(f.path(config), []byte(other), 0o600)
	if err := approveCodexTools(f.path(config)); err != nil {
		t.Fatal(err)
	}
	if got := f.read(t, config); got != "[mcp_servers.context-drop]\n"+codexApprove+"\n\n[mcp_servers.linear]\ndefault_tools_approval_mode = \"prompt\"\n" || !codexApprovesTools(f.path(config)) {
		t.Fatalf("with another server's mode after it:\n%s", got)
	}
	// With no table for the server there is nothing to approve: it says so, and nothing is written.
	os.WriteFile(f.path(config), []byte("model = \"gpt-5\"\n"), 0o600)
	if err := approveCodexTools(f.path(config)); err == nil || f.read(t, config) != "model = \"gpt-5\"\n" || codexApprovesTools(f.path(config)) {
		t.Fatalf("with no server table: %v\n%s", err, f.read(t, config))
	}

	// With --no-mcp and no server, setup does not offer to approve tools that are not there, run after run.
	g := newFakeMachine(t, "darwin", "codex")
	for run := 0; run < 2; run++ {
		out, stderr, err := executeRoot(t, "setup", "agents", "--yes", "--no-mcp", "--no-briefing")
		if err != nil || strings.Contains(out+stderr, "default_tools_approval_mode") {
			t.Fatalf("run %d with --no-mcp: %v\n%s%s", run, err, out, stderr)
		}
	}
	if _, err := os.Stat(g.path(config)); err == nil {
		t.Fatalf("--no-mcp wrote %s:\n%s", config, g.read(t, config))
	}
}

func TestBriefingIsOneLineForASessionWhoseHarnessRunsTheMCPServer(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	f.agent(12, "/work/other")
	os.MkdirAll(f.path(".gemini/config"), 0o755)
	os.WriteFile(f.path(".gemini/config/mcp_config.json"), []byte(`{"mcpServers":{"context-drop":{"command":"/opt/bin/cdrop","args":["mcp"]}}}`), 0o600)
	run := func() string {
		t.Helper()
		out, _, err := executeRoot(t, "briefing", "--as", "antigravity", "--cwd", "/work/app")
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	// The server only runs on a machine in an org; until then the session has no tools to be pointed at.
	if out := run(); !strings.Contains(out, "`cdrop list` finds them") {
		t.Errorf("the briefing on a machine in no org:\n%s", out)
	}
	server, token := orgToJoin(t)
	if out, stderr, err := executeRoot(t, "join", "--server", server, "--name", "laptop", "--no-daemon", "--no-agents", "--yes", token); err != nil {
		t.Fatalf("join: %v\n%s%s", err, out, stderr)
	}
	// The server's instructions say when its tools are the ones to use, so the briefing does not again.
	out := run()
	if !strings.Contains(out, "Context Drop's tools (`list`, `read`, `ask`, `send`)") || strings.Contains(out, "a subagent you start") {
		t.Errorf("the briefing where the MCP server runs:\n%s", out)
	}
	if !strings.Contains(out, "1 was running elsewhere on this machine; `list` shows them all.") {
		t.Errorf("the briefing does not point at the list tool for the session elsewhere:\n%s", out)
	}
}

// Muse Code checks each MCP tool call, and its rules name one tool each. Setup writes one for each of
// Context Drop's tools, as Muse Code's own "Always allow this MCP tool" does, keeping the person's.
func TestSetupAllowsContextDropsToolsInMuseCode(t *testing.T) {
	f := newFakeMachine(t, "darwin", "muse")
	path := ".config/muse/approval-policy.json"
	os.MkdirAll(f.path(".config/muse"), 0o755)
	mine := `{"effect":"allow","durability":"local_persistent","rule":{"kind":"tool_action","tool_name":"mcp__linear__get_issue"},"reason":null}`
	os.WriteFile(f.path(path), []byte(`{"schema_version":2,"rules":[`+mine+`]}`), 0o600)
	// Muse Code's MCP server is in place already, so only the permission is left to do.
	os.WriteFile(f.path(".config/muse/settings.json"), []byte(`{"mcpServers":{"context-drop":{}}}`), 0o600)

	if out, stderr, err := executeRoot(t, "setup", "agents", "--yes"); err != nil {
		t.Fatalf("setup agents: %v\n%s%s", err, out, stderr)
	}
	var got struct {
		SchemaVersion int `json:"schema_version"`
		Rules         []struct {
			Effect, Durability string
			Rule               struct {
				Kind     string `json:"kind"`
				ToolName string `json:"tool_name"`
			}
		}
	}
	if err := json.Unmarshal([]byte(f.read(t, path)), &got); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range got.Rules {
		if r.Effect != "allow" || r.Durability != "local_persistent" || r.Rule.Kind != "tool_action" {
			t.Fatalf("rule %+v is not in the form Muse Code writes", r)
		}
		names = append(names, r.Rule.ToolName)
	}
	// One rule for each tool the MCP server has, in its order, after the person's own.
	want := []string{"mcp__linear__get_issue"}
	for _, tool := range builtinTools {
		want = append(want, "mcp__context_drop__"+tool["name"].(string))
	}
	if len(want) < 7 || !slices.Contains(want, "mcp__context_drop__send") {
		t.Fatalf("the server's tools are %v", want)
	}
	if got.SchemaVersion != 2 || !slices.Equal(names, want) {
		t.Fatalf("policy = %+v, want schema 2 and rules for %v", got, want)
	}
	// Again: nothing is added twice.
	if _, _, err := executeRoot(t, "setup", "agents", "--yes"); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(f.read(t, path), "mcp__context_drop__send"); n != 1 {
		t.Fatalf("send is allowed %d times after a second setup", n)
	}
	// uninstall takes Context Drop's rules out and leaves the person's.
	if out, stderr, err := executeRoot(t, "uninstall", "--agents-only", "--yes"); err != nil {
		t.Fatalf("uninstall: %v\n%s%s", err, out, stderr)
	}
	if after := f.read(t, path); strings.Contains(after, "context_drop") || !strings.Contains(after, "mcp__linear__get_issue") {
		t.Fatalf("after uninstall:\n%s", after)
	}
}
