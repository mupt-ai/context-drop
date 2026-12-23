package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/config"
	"contextdrop.dev/context-drop/internal/orgserver"

	"contextdrop.dev/context-drop/internal/pool"
)

// Setup with nobody to ask: every answer is a flag, and it never waits for a key.

const daemonPlist = "Library/LaunchAgents/dev.contextdrop.daemon.plist"

// daemonArgsIn are the arguments the installed service runs the daemon with.
func daemonArgsIn(t *testing.T) string {
	t.Helper()
	args, ok, err := serviceArgs()
	if err != nil || !ok {
		t.Fatalf("no daemon service: %v", err)
	}
	return strings.Join(args, " ")
}

// foldersIn are the folders the machine shares by hand, as shared.json holds them.
func foldersIn(t *testing.T, f *fakeMachine) []string {
	t.Helper()
	list, err := pool.LoadFolders(filepath.Join(f.home, ".context-drop"))
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, folder := range list {
		paths = append(paths, folder.Path)
	}
	return paths
}

func TestSetupWithNoTerminalJoinsRunsTheDaemonAndSetsUpEveryHarness(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude", "codex", "pi")
	server, token := orgToJoin(t)
	out, stderr, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--mcp", "--yes")
	if err != nil {
		t.Fatalf("setup: %v\n%s%s", err, out, stderr)
	}
	// One line a change, each saying what it did, in plain text.
	for _, want := range []string{
		"✓ Joined acme as laptop\n",
		"✓ Daemon running, sharing only agents you add, taking messages from anyone in the org\n",
		"✓ Claude Code: MCP server (user scope, in ~/.claude.json)\n",
		"✓ Codex: allow its commands in ~/.codex/rules/context-drop.rules\n",
		"✓ Pi: extension in ~/.pi/agent/extensions/context-drop.ts\n",
		"`cdrop share`",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("setup did not say %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b") {
		t.Errorf("setup colored its output with no terminal:\n%q", out)
	}
	// A connected machine shares nothing: the daemon runs with no folder and not --share-all.
	if got := daemonArgsIn(t); got != "" {
		t.Errorf("the daemon runs with %q", got)
	}
	ran := f.commands()
	for _, want := range []string{"launchctl bootstrap gui/", "claude mcp add --scope user context-drop -- /opt/bin/cdrop mcp", "codex mcp add context-drop -- /opt/bin/cdrop mcp"} {
		if !strings.Contains(ran, want) {
			t.Errorf("did not run %q; ran:\n%s", want, ran)
		}
	}
	if !strings.Contains(f.read(t, ".claude/settings.json"), claudeRules[1]) {
		t.Errorf("Claude Code does not allow reply")
	}
	if f.read(t, ".pi/agent/extensions/context-drop.ts") != string(agents.PiExtension) {
		t.Errorf("Pi did not get the extension")
	}
}

func TestSetupFlagsChooseWhatIsSharedAndWhichHarnessesChange(t *testing.T) {
	for name, c := range map[string]struct {
		flags []string
		// daemon is the daemon's arguments; "none" when no service is installed. folder is set when the
		// shared folder (CODE in the flags) should be kept with the added agents.
		daemon string
		folder bool
		// ran and wrote are the harness commands run and the files written, each "!" for must not.
		ran, wrote []string
	}{
		"every agent, from my machines only, into Claude Code alone, with nothing but the tools": {
			flags:  []string{"--share-all", "--accept", "mine", "--agents", "claude", "--mcp", "--no-reply", "--no-briefing", "--no-deliver"},
			daemon: "--share-all --accept mine",
			ran:    []string{"claude mcp add", "!codex mcp add"},
			wrote:  []string{"!.claude/settings.json", "!.codex/rules/context-drop.rules"},
		},
		"a folder, read-only, no harnesses": {
			flags:  []string{"--share", "CODE", "--accept", "none", "--no-agents"},
			daemon: "--accept none", folder: true,
			ran:   []string{"!mcp add"},
			wrote: []string{"!.codex/rules/context-drop.rules"},
		},
		"no daemon, and only the reply rule": {
			flags:  []string{"--no-daemon", "--no-mcp"},
			daemon: "none",
			ran:    []string{"!mcp add", "!launchctl"},
			wrote:  []string{".claude/settings.json", ".codex/rules/context-drop.rules"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeMachine(t, "darwin", "claude", "codex")
			code := f.path("code")
			os.MkdirAll(code, 0o755)
			server, token := orgToJoin(t)
			args := []string{"setup", "--server", server, "--name", "laptop", "--invite", token, "--yes"}
			for _, flag := range c.flags {
				args = append(args, strings.ReplaceAll(flag, "CODE", code))
			}
			if out, stderr, err := executeRoot(t, args...); err != nil {
				t.Fatalf("setup: %v\n%s%s", err, out, stderr)
			}
			if _, err := os.Stat(f.path(daemonPlist)); c.daemon == "none" {
				if !os.IsNotExist(err) {
					t.Errorf("a daemon service was installed: %v", err)
				}
			} else if got := daemonArgsIn(t); got != c.daemon {
				t.Errorf("the daemon runs with %q, want %q", got, c.daemon)
			}
			if folders := foldersIn(t, f); c.folder != (len(folders) == 1 && folders[0] == code) || !c.folder && len(folders) > 0 {
				t.Errorf("the machine shares the folders %v; want the one given: %v", folders, c.folder)
			}
			for _, want := range c.ran {
				if cmd, not := strings.CutPrefix(want, "!"); strings.Contains(f.commands(), cmd) == not {
					t.Errorf("ran %q: %v; ran:\n%s", cmd, !not, f.commands())
				}
			}
			for _, want := range c.wrote {
				file, not := strings.CutPrefix(want, "!")
				if _, err := os.Stat(f.path(file)); (err == nil) == not {
					t.Errorf("wrote %s: %v", file, !not)
				}
			}
		})
	}
}

func TestSetupStartsANewOrg(t *testing.T) {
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
	out, _, err := executeRoot(t, "setup", "--server", srv.URL, "--name", "laptop", "--new-org", "acme", "--no-daemon", "--yes")
	if err != nil || !strings.Contains(out, "✓ Started org acme with this machine as laptop\n") {
		t.Fatalf("setup --new-org: %q, %v", out, err)
	}
	// The machine is in the org it started: its saved credential makes an invite.
	if out, _, err := executeRoot(t, "invite"); err != nil || !strings.Contains(out, " cdi_") {
		t.Fatalf("invite from the new org: %q, %v", out, err)
	}
}

// What setup is not told and cannot default, it does not guess: it stops before anything changes and
// prints the command that says it.
func TestSetupWithNoTerminalAndSomethingMissingChangesNothingAndPrintsTheCommand(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude")
	server, token := orgToJoin(t)
	unchanged := func(why string) {
		t.Helper()
		if _, isJoined, _ := joined(); isJoined {
			t.Errorf("%s: the machine joined an org", why)
		}
		if ran := f.commands(); ran != "" {
			t.Errorf("%s: ran\n%s", why, ran)
		}
		if _, err := os.Stat(f.path(".claude/settings.json")); !os.IsNotExist(err) {
			t.Errorf("%s: changed Claude Code's settings: %v", why, err)
		}
	}

	_, _, err := executeRoot(t, "setup", "--server", server, "--share-all", "--agents", "claude")
	if err == nil || !strings.HasSuffix(err.Error(), "\n  cdrop setup --join --server "+server+" --share-all --agents claude --yes") {
		t.Fatalf("setup with no way into an org: %v", err)
	}
	unchanged("no way into an org")

	// Changing a person's harness config takes their say-so, and the changes are listed for them.
	_, _, err = executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token)
	if err == nil || !strings.Contains(err.Error(), "  - Claude Code: allow its tools and commands in ~/.claude/settings.json\n") ||
		!strings.HasSuffix(err.Error(), "\n  cdrop setup --invite "+token+" --server "+server+" --name laptop --yes") {
		t.Fatalf("setup with harness changes nobody agreed to: %v", err)
	}
	unchanged("harness changes nobody agreed to")

	_, _, err = executeRoot(t, "setup", "agents")
	if err == nil || !strings.HasSuffix(err.Error(), "\n  cdrop setup agents --yes") {
		t.Fatalf("setup agents with nobody to ask: %v", err)
	}
	unchanged("setup agents with nobody to ask")
}

func TestSetupJSONGivesTheApprovalLinkAsSoonAsThereIsOneThenTheResult(t *testing.T) {
	newFakeMachine(t, "darwin", "claude")
	srv, _, opened := labWithItsOwnersBrowser(t)
	out, said, err := executeRoot(t, "setup", "--server", srv, "--name", "laptop", "--join", "--yes", "--json")
	if err != nil {
		t.Fatalf("setup: %v\n%s%s", err, out, said)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 {
		t.Fatalf("stdout is not two JSON objects, one a line:\n%s", out)
	}
	var approval struct{ Event, URL, Code string }
	if err := json.Unmarshal([]byte(lines[0]), &approval); err != nil || approval.Event != "approval" || approval.URL != *opened || approval.URL != srv+"/device?code="+approval.Code {
		t.Fatalf("first line = %s (%v); the browser opened %s", lines[0], err, *opened)
	}
	var done setupResult
	if err := json.Unmarshal([]byte(lines[1]), &done); err != nil {
		t.Fatalf("second line = %s (%v)", lines[1], err)
	}
	if done.Event != "done" || done.Org != "lab" || done.Machine != "laptop" || done.Server != srv || !done.Joined {
		t.Errorf("result = %s", lines[1])
	}
	if d := done.Daemon; d == nil || !d.Installed || d.Sharing != "added" || d.Accept != "org" || d.Logs == "" {
		t.Errorf("daemon = %s", lines[1])
	}
	if len(done.Agents) != 3 || !strings.Contains(done.Agents[0].Change, "cdrop skill") || done.Agents[0].Harness != "claude" || done.Agents[0].Status != "added" || len(done.Failed) != 0 {
		t.Errorf("agents = %s", lines[1])
	}
	// What a person reads goes to stderr, so stdout stays JSON; the line an agent relays is there.
	if !strings.Contains(said, "To approve this machine, open "+approval.URL+" and check that the page shows the code "+approval.Code+".") || !strings.Contains(said, "✓ Joined lab as laptop") {
		t.Errorf("stderr:\n%s", said)
	}
}

func TestSetupOnASetUpMachineChangesOnlyWhatItIsTold(t *testing.T) {
	for _, system := range []string{"darwin", "linux"} {
		t.Run(system, func(t *testing.T) {
			f := newFakeMachine(t, system, "claude")
			server, token := orgToJoin(t)
			if out, _, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--share-all", "--accept", "mine", "--yes"); err != nil {
				t.Fatalf("setup: %v\n%s", err, out)
			}
			// Claude Code records the server it was given, as the real `claude mcp add` does.
			os.WriteFile(f.path(".claude.json"), []byte(`{"mcpServers":{"context-drop":{}}}`), 0o600)
			before := f.commands()

			out, _, err := executeRoot(t, "setup", "--yes")
			if err != nil || !strings.Contains(out, "Nothing to change") {
				t.Fatalf("setup again: %q, %v", out, err)
			}
			if f.commands() != before {
				t.Errorf("setup again ran:\n%s", strings.TrimPrefix(f.commands(), before))
			}
			if _, _, err := executeRoot(t, "setup", "--accept", "none", "--yes"); err != nil {
				t.Fatal(err)
			}
			if got := daemonArgsIn(t); got != "--share-all --accept none" {
				t.Errorf("after --accept none the daemon runs with %q", got)
			}
			if _, _, err := executeRoot(t, "setup", "--share-none", "--yes"); err != nil {
				t.Fatal(err)
			}
			if got := daemonArgsIn(t); got != "--accept none" {
				t.Errorf("after --share-none the daemon runs with %q", got)
			}
		})
	}
}

// Messages without asking: a Claude Code session that runs commands without asking holds every message
// from a sender that does not state its permission mode, unless its settings say to accept them.

// claudeInboundLine is what setup says it changes in Claude Code's settings to take messages.
const claudeInboundLine = "Claude Code: take messages without asking (`crossSessionInbound` set to accept) in ~/.claude/settings.json\n"

func TestSetupAgentsSetsClaudeCodeToTakeMessagesAndKeepsTheRestOfItsSettings(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude", "codex", "opencode", "pi", "muse", "agy")
	os.MkdirAll(f.path(".claude"), 0o755)
	os.WriteFile(f.path(".claude/settings.json"), []byte(`{"model": "opus", "permissions": {"deny": ["Bash(rm:*)"], "defaultMode": "bypassPermissions"}, "env": {"EDITOR": "vi"}}`), 0o600)

	out, stderr, err := executeRoot(t, "setup", "agents", "--agents", "claude", "--no-mcp")
	if err != nil || !strings.Contains(out, "✓ "+claudeInboundLine) {
		t.Fatalf("setup agents: %v\n%s%s", err, out, stderr)
	}
	settings := f.read(t, ".claude/settings.json")
	var got struct {
		Model       string `json:"model"`
		Permissions struct {
			Deny        []string `json:"deny"`
			DefaultMode string   `json:"defaultMode"`
		} `json:"permissions"`
		Env     map[string]string `json:"env"`
		Inbound string            `json:"crossSessionInbound"`
	}
	if err := json.Unmarshal([]byte(settings), &got); err != nil {
		t.Fatalf("%v:\n%s", err, settings)
	}
	if got.Inbound != "accept" {
		t.Errorf("crossSessionInbound = %q:\n%s", got.Inbound, settings)
	}
	if got.Model != "opus" || len(got.Permissions.Deny) != 1 || got.Permissions.Deny[0] != "Bash(rm:*)" || got.Permissions.DefaultMode != "bypassPermissions" || got.Env["EDITOR"] != "vi" {
		t.Errorf("the rest of the settings changed:\n%s", settings)
	}
	// It is a top-level key, after the ones that were there, and the file keeps its mode.
	if !strings.HasPrefix(settings, "{\n  \"model\": \"opus\",") || !strings.HasSuffix(settings, "  \"crossSessionInbound\": \"accept\"\n}\n") {
		t.Errorf("the settings were reordered:\n%s", settings)
	}
	if info, err := os.Stat(f.path(".claude/settings.json")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the settings file's mode changed: %v, %v", info.Mode().Perm(), err)
	}

	// Once it says accept there is nothing left to do, and the file is not written again.
	out, _, err = executeRoot(t, "setup", "agents", "--agents", "claude", "--no-mcp")
	if err != nil || !strings.Contains(out, "Nothing to change") || f.read(t, ".claude/settings.json") != settings {
		t.Errorf("setup agents again: %v\n%s\n%s", err, out, f.read(t, ".claude/settings.json"))
	}

	// No other harness has such a setting.
	steps, err := harnessSteps("/opt/bin/cdrop")
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, s := range steps {
		if s.Part == partDeliver {
			kinds = append(kinds, s.Kind)
			if !s.Done {
				t.Errorf("the step is not done with accept in place: %s", s.What)
			}
		}
	}
	if strings.Join(kinds, ",") != "claude" {
		t.Errorf("harnesses set to take messages = %v, want only claude", kinds)
	}
}

func TestSetupSaysWhatItReplacesWhenClaudeCodeHoldsOrRefusesMessages(t *testing.T) {
	for _, was := range []string{"hold", "refuse"} {
		t.Run(was, func(t *testing.T) {
			f := newFakeMachine(t, "darwin", "claude")
			os.MkdirAll(f.path(".claude"), 0o755)
			before := `{"crossSessionInbound": "` + was + `", "model": "opus"}`
			os.WriteFile(f.path(".claude/settings.json"), []byte(before), 0o600)
			replaces := "Claude Code: take messages without asking (`crossSessionInbound` set to accept, replacing \"" + was + "\") in ~/.claude/settings.json\n"

			// Asked by nobody, setup lists the change, the value it replaces included, and makes none.
			_, _, err := executeRoot(t, "setup", "agents", "--no-mcp", "--no-reply", "--no-briefing")
			if err == nil || !strings.Contains(err.Error(), "  - "+replaces) {
				t.Fatalf("setup agents with nobody to ask: %v", err)
			}
			if got := f.read(t, ".claude/settings.json"); got != before {
				t.Errorf("the settings changed before anyone agreed:\n%s", got)
			}

			out, stderr, err := executeRoot(t, "setup", "agents", "--no-mcp", "--no-reply", "--no-briefing", "--yes")
			if err != nil || !strings.Contains(out, "✓ "+replaces) {
				t.Fatalf("setup agents: %v\n%s%s", err, out, stderr)
			}
			if got, want := f.read(t, ".claude/settings.json"), "{\n  \"crossSessionInbound\": \"accept\",\n  \"model\": \"opus\"\n}\n"; got != want {
				t.Errorf("the settings:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

func TestNoDeliverLeavesClaudeCodesSettingForMessagesAsItIs(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude")
	out, stderr, err := executeRoot(t, "setup", "agents", "--yes", "--no-deliver")
	if err != nil || strings.Contains(out, "crossSessionInbound") {
		t.Fatalf("setup agents --no-deliver: %v\n%s%s", err, out, stderr)
	}
	// The other parts are still set up in the same file.
	if got := f.read(t, ".claude/settings.json"); strings.Contains(got, "crossSessionInbound") || !strings.Contains(got, claudeRules[0]) {
		t.Errorf("the settings:\n%s", got)
	}
	// A person's own answer stays, and the command setup prints keeps the flag.
	os.WriteFile(f.path(".claude/settings.json"), []byte(`{"crossSessionInbound": "hold"}`), 0o600)
	_, _, err = executeRoot(t, "setup", "agents", "--no-deliver")
	if err == nil || !strings.HasSuffix(err.Error(), "\n  cdrop setup agents --no-deliver --yes") || strings.Contains(err.Error(), "crossSessionInbound") {
		t.Fatalf("setup agents --no-deliver with nobody to ask: %v", err)
	}
	if _, _, err := executeRoot(t, "setup", "agents", "--no-deliver", "--yes"); err != nil {
		t.Fatal(err)
	}
	if got := claudeInbound(f.path(".claude/settings.json")); got != "hold" {
		t.Errorf("crossSessionInbound = %q, want it left as hold", got)
	}
}

func TestSetupLeavesMessagesWithoutAskingOutOnAMachineThatTakesNoMessages(t *testing.T) {
	for name, flags := range map[string][]string{"--accept none": {"--accept", "none"}, "--read-only": {"--read-only"}} {
		t.Run(name, func(t *testing.T) {
			f := newFakeMachine(t, "darwin", "claude")
			server, token := orgToJoin(t)
			out, stderr, err := executeRoot(t, append([]string{"setup", "--server", server, "--name", "laptop", "--invite", token, "--yes"}, flags...)...)
			if err != nil || strings.Contains(out, "crossSessionInbound") {
				t.Fatalf("setup: %v\n%s%s", err, out, stderr)
			}
			if got := f.read(t, ".claude/settings.json"); strings.Contains(got, "crossSessionInbound") || !strings.Contains(got, claudeRules[0]) {
				t.Errorf("the settings:\n%s", got)
			}
			// `setup agents` goes by what the installed daemon takes.
			if out, _, err := executeRoot(t, "setup", "agents", "--no-mcp", "--yes"); err != nil || !strings.Contains(out, "Nothing to change") {
				t.Errorf("setup agents on a machine that takes no messages: %v\n%s", err, out)
			}

			// Once the machine takes messages, setup offers it like any part that is missing.
			out, _, err = executeRoot(t, "setup", "--accept", "mine", "--no-mcp", "--yes")
			if err != nil || !strings.Contains(out, "✓ "+claudeInboundLine) {
				t.Fatalf("setup --accept mine: %v\n%s", err, out)
			}
			if got := claudeInbound(f.path(".claude/settings.json")); got != "accept" {
				t.Errorf("crossSessionInbound = %q", got)
			}
		})
	}
}

func TestClaudeInboundReadsWhatTheSettingsSay(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	for content, want := range map[string]string{
		`{"crossSessionInbound": "accept"}`:             "accept",
		`{"crossSessionInbound": "hold"}`:               "hold",
		`{"crossSessionInbound": null}`:                 "",
		`{"crossSessionInbound": true}`:                 "true",
		`{"model": "opus"}`:                             "",
		`{"nested": {"crossSessionInbound": "accept"}}`: "",
		`not json`: "",
		``:         "",
		`{"crossSessionInbound": "accept", "model": "x"}`: "accept",
	} {
		os.WriteFile(f.path("settings.json"), []byte(content), 0o600)
		if got := claudeInbound(f.path("settings.json")); got != want {
			t.Errorf("claudeInbound of %s = %q, want %q", content, got, want)
		}
	}
	if got := claudeInbound(f.path("missing.json")); got != "" {
		t.Errorf("claudeInbound of a missing file = %q", got)
	}
}

func TestLocalSetupAndReplies(t *testing.T) {
	f := newFakeMachine(t, "darwin", "pi", "codex")
	out, _, err := executeRoot(t, "setup", "--local", "--yes")
	if err != nil || !strings.Contains(out, "cdrop list") || !strings.Contains(out, "Pi: extension") || strings.Contains(out, "MCP server") || strings.Contains(out, "briefing") || f.commands() != "" {
		t.Fatalf("setup: %v\n%s\n%s", err, out, f.commands())
	}
	if _, ok, err := joined(); ok || err != nil {
		t.Fatalf("joined=%v err=%v", ok, err)
	}
	if _, err := os.Stat(f.path(daemonPlist)); !os.IsNotExist(err) {
		t.Fatal("unexpected daemon")
	}
	if out, _, err := executeRoot(t, "setup", "--local", "--yes"); err != nil || !strings.Contains(out, "Nothing to change") {
		t.Fatalf("rerun: %v %s", err, out)
	}
	if _, _, err := executeRoot(t, "upload", "missing"); err == nil || !strings.Contains(err.Error(), "disabled in local mode") {
		t.Fatalf("upload: %v", err)
	}
	a, b := f.agent(42, "/work/app"), f.agent(43, "/work/tests")
	for _, step := range []struct {
		pid      int
		from, to string
	}{{42, a, b}, {43, b, a}} {
		f.inside(step.pid)
		if _, _, err := executeRoot(t, "send", step.to, "hello"); err != nil || !strings.Contains(f.commands(), "cdrop send "+step.from) {
			t.Fatalf("message: %v %s", err, f.commands())
		}
	}
}

func TestLocalSetupRefusesOrgOptionsAndJoinedMachines(t *testing.T) {
	f, machines, closeServer := joinedMachine(t)
	defer closeServer()
	before := f.commands()
	for _, flag := range []string{"--join", "--share-all", "--server=example.com", "--invite=token", "--accept=mine"} {
		if _, _, err := executeRoot(t, "setup", "--local", flag, "--yes"); err == nil || !strings.Contains(err.Error(), "cannot be combined") {
			t.Fatalf("%s: %v", flag, err)
		}
	}
	if _, _, err := executeRoot(t, "setup", "--local", "--yes"); err == nil || !strings.Contains(err.Error(), "already in org") {
		t.Fatalf("joined: %v", err)
	}
	if f.commands() != before || machines() != 1 {
		t.Fatal("changed joined machine")
	}
}

func TestLocalSetupInterruptedAfterJoining(t *testing.T) {
	newFakeMachine(t, "darwin")
	if _, _, err := executeRoot(t, "setup", "--local", "--yes"); err != nil {
		t.Fatal(err)
	}
	server, token := orgToJoin(t)
	p := setupPlan{how: howInvite, server: server, invite: token, name: "laptop"}
	if err := p.connect(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	// Simulate quitting before apply rewrites config.toml.
	cfg, err := config.LoadCLIConfigFile()
	if err != nil || !cfg.LocalOnly || localUploadsDisabled(cfg) {
		t.Fatalf("stale local flag should not block joined machine: %v", err)
	}
}
