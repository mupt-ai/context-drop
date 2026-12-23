package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// asWritten is a JSON file the way setup's edits leave one: the same keys in the same order, indented.
func asWritten(t *testing.T, raw string) string {
	t.Helper()
	var out bytes.Buffer
	if err := json.Indent(&out, []byte(raw), "", "  "); err != nil {
		t.Fatal(err)
	}
	return out.String() + "\n"
}

// harnessesRecordWhatSetupGaveThem writes what each harness's own CLI records when setup hands it the
// MCP server and the plugin; the fake CLIs here only note that they were run.
func harnessesRecordWhatSetupGaveThem(f *fakeMachine) {
	for file, content := range map[string]string{
		".claude.json":                                    `{"mcpServers":{"context-drop":{}}}`,
		".codex/config.toml":                              "[mcp_servers.context-drop]\ncommand = \"/opt/bin/cdrop\"\n",
		".config/muse/settings.json":                      `{"mcpServers":{"context-drop":{}}}`,
		".gemini/config/mcp_config.json":                  `{"mcpServers":{"context-drop":{}}}`,
		".pi/agent/mcp.json":                              `{"mcpServers":{"context-drop":{}}}`,
		".gemini/config/plugins/context-drop/plugin.json": `{}`,
		".local/share/muse/plugins/installed.json":        `{"version":1,"plugins":{"context-drop":{"cache_path":"plugins/cache/local/context-drop/abc/package"}}}`,
	} {
		os.MkdirAll(f.path(file[:strings.LastIndex(file, "/")+1]), 0o755)
		os.WriteFile(f.path(file), []byte(content), 0o600)
	}
}

func TestUninstallAgentsOnlyLeavesEveryHarnessAsItWasBeforeSetup(t *testing.T) {
	// Every file setup writes or edits in a harness's config.
	files := []string{".claude/settings.json", ".codex/hooks.json", ".codex/rules/context-drop.rules", ".config/opencode/opencode.json",
		".config/opencode/AGENTS.md", ".pi/agent/extensions/context-drop.ts", ".pi/agent/extensions/context-drop-briefing.ts",
		".gemini/antigravity-cli/settings.json", ".config/muse/approval-policy.json"}
	mine := `{"hooks":[{"type":"command","command":"~/mine.sh"}]}`
	for name, c := range map[string]struct{ before, want map[string]string }{
		"a person with config of their own keeps all of it": {
			before: map[string]string{
				".claude/settings.json": `{"model":"opus","permissions":{"allow":["Read"],"deny":["Bash(rm:*)"]},` +
					`"hooks":{"Stop":[` + mine + `],"SessionStart":[{"matcher":"startup","hooks":[{"type":"command","command":"~/notes.sh"}]}]}}`,
				// A briefing hook from an earlier binary, which the person moved in beside their own.
				".codex/hooks.json":                     `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"~/mine.sh"},{"type":"command","command":"/old/context-drop briefing --hook"}]}]}}`,
				".config/opencode/opencode.json":        `{"$schema":"https://opencode.ai/config.json","theme":"dark","mcp":{"linear":{"type":"remote"}}}`,
				".config/opencode/AGENTS.md":            "Use tabs.\n\nNever force-push.\n",
				".gemini/antigravity-cli/settings.json": `{"colorScheme":"dark","permissions":{"allow":["command(git)"]},"trustedWorkspaces":["/work"]}`,
				".config/muse/approval-policy.json":     `{"schema_version":2,"rules":[{"effect":"allow","durability":"local_persistent","rule":{"kind":"tool_action","tool_name":"mcp__linear__get_issue"},"reason":null}]}`,
			},
			want: map[string]string{".codex/hooks.json": `{"hooks":{"SessionStart":[` + mine + `]}}`},
		},
		// OpenCode's config keeps the schema line setup started it with: a file with only that in it
		// is also what a person may have had.
		"a person with none is left with none": {
			want: map[string]string{".config/opencode/opencode.json": `{"$schema":"https://opencode.ai/config.json"}`},
		},
		"a person whose settings held only a schema keeps them": {
			before: map[string]string{".claude/settings.json": `{"$schema":"https://json.schemastore.org/claude-code-settings.json"}`},
			want:   map[string]string{".config/opencode/opencode.json": `{"$schema":"https://opencode.ai/config.json"}`},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeMachine(t, "darwin", "claude", "codex", "opencode", "pi", "muse", "agy")
			for file, content := range c.before {
				if strings.HasSuffix(file, ".json") {
					content = asWritten(t, content)
				}
				os.MkdirAll(f.path(file[:strings.LastIndex(file, "/")]), 0o755)
				os.WriteFile(f.path(file), []byte(content), 0o600)
			}
			if out, stderr, err := executeRoot(t, "setup", "agents", "--mcp", "--briefing", "--yes"); err != nil {
				t.Fatalf("setup agents: %v\n%s%s", err, out, stderr)
			}
			harnessesRecordWhatSetupGaveThem(f)

			out, stderr, err := executeRoot(t, "uninstall", "--agents-only", "--yes")
			if err != nil {
				t.Fatalf("uninstall: %v\n%s%s", err, out, stderr)
			}
			for _, file := range files {
				want, had := c.before[file]
				if w, ok := c.want[file]; ok {
					want, had = w, true
				}
				if !had {
					if _, err := os.Stat(f.path(file)); !os.IsNotExist(err) {
						t.Errorf("%s, which setup wrote, is still there: %v", file, err)
					}
					continue
				}
				if strings.HasSuffix(file, ".json") {
					want = asWritten(t, want)
				}
				if got := f.read(t, file); got != want {
					t.Errorf("%s:\n%s\nwant:\n%s", file, got, want)
				}
			}
			// What a harness's own CLI added, that CLI removes.
			for _, want := range []string{"claude mcp remove --scope user context-drop", "codex mcp remove context-drop", "muse mcp remove context-drop",
				"muse plugins remove context-drop", "agy mcp remove context-drop", "agy plugin uninstall context-drop", "pi mcp remove context-drop"} {
				if !strings.Contains(f.commands(), want) {
					t.Errorf("did not run %q; ran:\n%s", want, f.commands())
				}
			}
			// The CLI itself stays: its config is still there, and nothing touched the daemon.
			if _, err := os.Stat(f.path(".context-drop/config.toml")); err != nil || strings.Contains(f.commands(), "launchctl") {
				t.Errorf("--agents-only reached past the harnesses: %v\n%s", err, f.commands())
			}
		})
	}
}

func TestUninstallStopsClaudeCodeTakingMessagesWithoutAskingAndKeepsAnotherChoice(t *testing.T) {
	for name, c := range map[string]struct {
		setup        []string
		before, want string
	}{
		// Setup does not record what it replaced, so the key goes whatever it said before.
		"what setup replaced is not put back": {setup: []string{"setup", "agents", "--yes"}, before: `{"model":"opus","crossSessionInbound":"hold"}`, want: `{"model":"opus"}`},
		"a choice setup left alone stays":     {setup: []string{"setup", "agents", "--yes", "--no-deliver"}, before: `{"model":"opus","crossSessionInbound":"hold"}`, want: `{"model":"opus","crossSessionInbound":"hold"}`},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeMachine(t, "darwin", "claude")
			os.MkdirAll(f.path(".claude"), 0o755)
			os.WriteFile(f.path(".claude/settings.json"), []byte(asWritten(t, c.before)), 0o600)
			if out, stderr, err := executeRoot(t, c.setup...); err != nil {
				t.Fatalf("setup agents: %v\n%s%s", err, out, stderr)
			}
			out, stderr, err := executeRoot(t, "uninstall", "--agents-only", "--yes")
			if err != nil {
				t.Fatalf("uninstall: %v\n%s%s", err, out, stderr)
			}
			if got, want := f.read(t, ".claude/settings.json"), asWritten(t, c.want); got != want {
				t.Errorf("settings.json:\n%s\nwant:\n%s", got, want)
			}
			if said := strings.Contains(out, "messages taken without asking (`crossSessionInbound`) in ~/.claude/settings.json"); said != (c.before != c.want) {
				t.Errorf("uninstall said:\n%s", out)
			}
		})
	}
}

func TestUninstallCleansUpAfterAHarnessWhoseCLIIsGone(t *testing.T) {
	f := newFakeMachine(t, "darwin") // no harness is on PATH any more
	harnessesRecordWhatSetupGaveThem(f)
	os.WriteFile(f.path(".claude.json"), []byte(`{"numStartups":3,"mcpServers":{"linear":{},"context-drop":{}}}`), 0o600)
	os.WriteFile(f.path(".codex/config.toml"), []byte("model = \"gpt\"\n\n[mcp_servers.context-drop]\ncommand = \"/opt/bin/cdrop\"\nargs = [\"mcp\"]\n\n"+
		"[mcp_servers.context-drop.env]\nA = \"b\"\n\n[mcp_servers.linear]\nurl = \"https://mcp.linear.app\"\n"), 0o600)

	out, _, err := executeRoot(t, "uninstall", "--agents-only", "--yes")
	if got, want := f.read(t, ".claude.json"), asWritten(t, `{"numStartups":3,"mcpServers":{"linear":{}}}`); got != want {
		t.Errorf("~/.claude.json:\n%s\nwant:\n%s", got, want)
	}
	if got, want := f.read(t, ".codex/config.toml"), "model = \"gpt\"\n\n[mcp_servers.linear]\nurl = \"https://mcp.linear.app\"\n"; got != want {
		t.Errorf("~/.codex/config.toml:\n%s\nwant:\n%s", got, want)
	}
	// A file that held only Context Drop's server goes with it.
	if _, statErr := os.Stat(f.path(".gemini/config/mcp_config.json")); !os.IsNotExist(statErr) {
		t.Errorf("Antigravity's MCP config is still there: %v", statErr)
	}
	// What only the harness can undo is named, with what to do about it, and the command fails.
	if want := "run `muse plugins remove context-drop` once it is"; err == nil || !strings.Contains(out, want) {
		t.Errorf("want a failure that says %q; got %v:\n%s", want, err, out)
	}
	if f.commands() != "" {
		t.Errorf("ran:\n%s", f.commands())
	}
}

func TestUninstallSaysWhatItLeavesToThePersonWithoutFailing(t *testing.T) {
	f := newFakeMachine(t, "darwin", "codex")
	// The hook is in Codex's config.toml because the person put it there, and the membership is unreadable.
	config := "[[hooks.SessionStart]]\n\n[[hooks.SessionStart.hooks]]\ntype = \"command\"\ncommand = \"/opt/bin/cdrop briefing --hook\"\n"
	os.MkdirAll(f.path(".codex"), 0o755)
	os.WriteFile(f.path(".codex/config.toml"), []byte(config), 0o600)
	os.MkdirAll(f.path(".context-drop"), 0o700)
	os.WriteFile(f.path(".context-drop/org.json"), []byte("{not json"), 0o600)

	out, stderr, err := executeRoot(t, "uninstall", "--yes")
	if err != nil {
		t.Fatalf("uninstall: %v\n%s%s", err, out, stderr)
	}
	for _, want := range []string{"! Codex: ~/.codex/config.toml has a SessionStart hook that runs `cdrop briefing --hook`.", "its org may still list it"} {
		if !strings.Contains(out, want) {
			t.Errorf("uninstall did not say %q:\n%s", want, out)
		}
	}
	if got := f.read(t, ".codex/config.toml"); got != config {
		t.Errorf("config.toml changed:\n%s", got)
	}
	if _, err := os.Stat(f.path(".context-drop")); !os.IsNotExist(err) {
		t.Errorf("~/.context-drop is still there: %v", err)
	}
}

// joinedMachine is a machine `setup` has put in acme as laptop, running a binary of its own.
func joinedMachine(t *testing.T) (f *fakeMachine, machines func() int, stopServer func()) {
	t.Helper()
	f = newFakeMachine(t, "darwin", "claude")
	os.MkdirAll(f.path("bin"), 0o755)
	os.WriteFile(f.path("bin/cdrop"), []byte("binary"), 0o755)
	selfExe = func() (string, error) { return f.path("bin/cdrop"), nil }
	srv, store, token := orgServer(t)
	if out, stderr, err := executeRoot(t, "setup", "--server", srv.URL, "--name", "laptop", "--invite", token, "--yes"); err != nil {
		t.Fatalf("setup: %v\n%s%s", err, out, stderr)
	}
	return f, func() int {
		list, err := store.Machines("acme")
		if err != nil {
			t.Fatal(err)
		}
		return len(list)
	}, srv.Close
}

// everythingOf are the places Context Drop lives on a machine set up by joinedMachine.
var everythingOf = []string{".claude/settings.json", ".claude/skills/context-drop/SKILL.md", daemonPlist, ".context-drop", "bin/cdrop"}

func TestUninstallTakesTheMachineOutOfItsOrgAndContextDropOffIt(t *testing.T) {
	f, machines, _ := joinedMachine(t)
	out, stderr, err := executeRoot(t, "uninstall", "--yes")
	if err != nil {
		t.Fatalf("uninstall: %v\n%s%s", err, out, stderr)
	}
	if n := machines(); n != 0 {
		t.Errorf("the org still has %d machine(s)", n)
	}
	for _, file := range everythingOf {
		if _, err := os.Lstat(f.path(file)); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", file, err)
		}
	}
	if !strings.Contains(f.commands(), "launchctl bootout") {
		t.Errorf("the daemon was not stopped; ran:\n%s", f.commands())
	}
	if !strings.Contains(out, "✓ This machine: its place in org acme, as laptop\n") || !strings.Contains(out, "install.sh") {
		t.Errorf("uninstall said:\n%s", out)
	}
}

func TestUninstallListsWhatWouldGoAndRemovesNothingUntilAPersonSaysYes(t *testing.T) {
	f, machines, _ := joinedMachine(t)
	oldInteractive := isInteractive
	t.Cleanup(func() { isInteractive = oldInteractive })
	// run is the command with what the person types, or with nobody at a terminal to ask.
	run := func(atTerminal bool, typed string) (string, error) {
		isInteractive = func(*cobra.Command) bool { return atTerminal }
		var out bytes.Buffer
		cmd := NewRootCommand(BuildInfo{})
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetIn(strings.NewReader(typed))
		cmd.SetArgs([]string{"uninstall"})
		err := cmd.Execute()
		return out.String(), err
	}
	untouched := func(when string) {
		t.Helper()
		for _, file := range everythingOf {
			if _, err := os.Lstat(f.path(file)); err != nil {
				t.Errorf("%s: %s: %v", when, file, err)
			}
		}
		if machines() != 1 {
			t.Errorf("%s: the machine left its org", when)
		}
	}

	out, err := run(false, "y\n")
	if err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("with nobody to ask: %v\n%s", err, out)
	}
	for _, want := range []string{"Claude Code   cdrop skill in ~/.claude/skills/context-drop/SKILL.md\n", "This machine  its place in org acme, as laptop\n", "This machine  ~/bin/cdrop\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("uninstall did not list %q:\n%s", want, out)
		}
	}
	untouched("with nobody to ask")

	if out, err := run(true, "n\n"); err != nil || !strings.Contains(out, "Remove all of it? [y/N]") || !strings.Contains(out, "Nothing was removed.") {
		t.Fatalf("answering no: %v\n%s", err, out)
	}
	untouched("answering no")

	if out, err := run(true, "y\n"); err != nil || machines() != 0 {
		t.Fatalf("answering yes: %v\n%s", err, out)
	}
	if _, err := os.Lstat(f.path(".context-drop")); !os.IsNotExist(err) {
		t.Errorf("answering yes left ~/.context-drop: %v", err)
	}
}

func TestUninstallFinishesWhenTheServerCannotBeReachedAndSaysTheOrgStillListsTheMachine(t *testing.T) {
	f, _, stopServer := joinedMachine(t)
	stopServer()
	out, _, err := executeRoot(t, "uninstall", "--yes")
	if err == nil || !strings.Contains(out, "`cdrop machines rm laptop` on another machine") {
		t.Errorf("want a failure that says how to remove the machine from the org; got %v:\n%s", err, out)
	}
	for _, file := range everythingOf {
		if _, err := os.Lstat(f.path(file)); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", file, err)
		}
	}
}
