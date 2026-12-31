package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/local"
	"contextdrop.dev/context-drop/legacy/shared/config"
)

// Setup at a terminal, driven by what a person presses on each page. The tests look at what the machine
// ends up with, and at the page only for what a person has to be able to read there.

const (
	enter = "\r"
	esc   = "\x1b"
	ctrlC = "\x03"
	ctrlU = "\x15"
	down  = "\x1b[B"
	up    = "\x1b[A"
	tab   = "\t"
	space = " "
)

// Setup's pages, by their titles.
const (
	pageHow      = "Where will you use cdrop?"
	pageInvite   = "Paste your invite"
	pageShare    = "Which agents can acme see?"
	pageFolders  = "Which folders?"
	pageAccept   = "Who can message them?"
	pageStart    = "Who can start agents here?"
	pageHarness  = "Set up your agents"
	pageLaunch   = "Where should new agents open?"
	pageReview   = "Ready to set up"
	pageNoChange = "Nothing to change"
	pageAdd      = "Share agents running here with acme?"
	// pageDone is the corner setup ends on, once the terminal is given back.
	pageDone = "└  Done."
)

// leftOn is what setup left on the terminal: the last thing it drew, from its heading down.
func leftOn(screen string) string {
	return strings.ReplaceAll(screen[max(strings.LastIndex(screen, "┌  Context Drop"), 0):], "\r", "")
}

// livePage is a page as it last showed while it was the one to answer, from its title to its corner.
func livePage(screen, title string) string {
	page := strings.ReplaceAll(screen[max(strings.LastIndex(screen, "◆  "+title), 0):], "\r", "")
	if end := strings.Index(page, "\n└"); end >= 0 {
		page = page[:end]
	}
	return page
}

// drawn is what a page looks like on a terminal of that size, a line of the screen to each element.
func drawn(p page, cols, rows int) []string {
	var screen bytes.Buffer
	ui := &tui{out: &screen, cols: cols, rows: rows, show: p.lines}
	ui.draw()
	return strings.Split(stripANSI(screen.String()), "\r\n")
}

// orgWithATeammate is orgToJoin with a machine in the org already: someone to share agents with, so
// setup asks what to share.
func orgWithATeammate(t *testing.T) (server, token string) {
	t.Helper()
	srv, store, token := orgServer(t)
	if _, _, _, err := store.Join(token, "devbox"); err != nil {
		t.Fatal(err)
	}
	return srv.URL, token
}

func TestAFirstSetupAsksLittleAndChangesNothingBeforeItsLastAnswer(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude", "codex")
	code := f.path("code")
	os.MkdirAll(filepath.Join(code, "app"), 0o755)
	inCode := f.agent(42, filepath.Join(code, "app"))
	elsewhere := f.agent(43, "/srv/notes")
	server, token := orgWithATeammate(t)

	// Up to the last question, where the terminal goes away: the machine is in the org, and nothing else
	// on it has changed.
	first := []press{
		{pageHow, "3"},
		{pageInvite, "cdrop join --server " + server + " " + token + enter}, // pasted as `invite` prints it
		{pageShare, "3"},     // the agents in some folders
		{pageFolders, enter}, // ~/code is offered, because an agent works there, and checked
		{pageAccept, "2"},    // only my machines may message them
	}
	_, screen, err := atTerminal(t, append(first, press{pageHarness, ""}), "setup", "--name", "laptop")
	if err == nil || !strings.Contains(err.Error(), "this machine is in org acme as laptop, and nothing else was changed") {
		t.Fatalf("leaving at the last question: %v\n%s", err, screen)
	}
	// It was not asked what a first setup leaves as it is.
	for _, page := range []string{pageStart, pageLaunch, pageReview} {
		if strings.Contains(screen, page) {
			t.Errorf("a first setup asked %q:\n%s", page, screen)
		}
	}
	if ran := f.commands(); ran != "" {
		t.Errorf("before the last question was answered, ran:\n%s", ran)
	}
	for _, file := range []string{daemonPlist, ".claude/settings.json"} {
		if _, err := os.Stat(f.path(file)); !os.IsNotExist(err) {
			t.Errorf("before the last question was answered, wrote %s: %v", file, err)
		}
	}

	// Again, now on a machine that is in its org: setup has a page for everything, and a last look.
	again := []press{
		{"Context Drop on laptop", enter},
		{pageShare, "3"},
		{pageFolders, enter},
		{pageAccept, "2"},
		{pageStart, enter},                                 // no: only I start agents here
		{pageHarness, down + space + down + space + enter}, // skip Codex, opt into MCP
	}
	_, screen, err = atTerminal(t, append(again, press{pageReview, ""}), "setup")
	if err == nil {
		t.Fatalf("leaving at the last look: %v\n%s", err, screen)
	}
	lastLook := screen[strings.LastIndex(screen, pageReview):]
	if !strings.Contains(lastLook, "Claude Code   cdrop skill in ~/.claude/skills/context-drop/SKILL.md") || !strings.Contains(lastLook, "MCP server (user scope, in ~/.claude.json)") || !strings.Contains(lastLook, "~/Library/LaunchAgents/dev.contextdrop.daemon.plist") || strings.Contains(lastLook, "Codex") {
		t.Errorf("the last look does not list what would change, file by file, and only that:\n%s", lastLook)
	}
	if ran := f.commands(); ran != "" {
		t.Errorf("before the last page was confirmed, ran:\n%s", ran)
	}

	_, screen, err = atTerminal(t, append(again,
		press{pageReview, enter},
		press{pageAdd, space + down + space + enter}, // the one in the shared folder is on the network already, and stays
		press{pageDone, ""},
	), "setup")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, screen)
	}
	// The folder is kept with the added agents, where the daemon reads it on every scan: its flags
	// carry only whose messages it takes.
	if got, folders := daemonArgsIn(t), foldersIn(t, f); got != "--accept mine" || !slices.Equal(folders, []string{code}) {
		t.Errorf("the daemon runs with %q and the machine shares %v", got, folders)
	}
	if ran := f.commands(); !strings.Contains(ran, "claude mcp add") || strings.Contains(ran, "codex mcp add") {
		t.Errorf("ran:\n%s", ran)
	}
	if _, err := os.Stat(f.path(".codex/rules/context-drop.rules")); !os.IsNotExist(err) {
		t.Errorf("Codex was unchecked and got the reply rule: %v", err)
	}
	added, _ := local.LoadAdded(filepath.Join(f.home, ".context-drop"))
	if len(added) != 1 || added[0].ID != elsewhere {
		t.Errorf("added agents = %+v, want only %s (not %s)", added, elsewhere, inCode)
	}
	// Each change showed as it was made, and what is left on the terminal is each answer under its
	// question, what was done, and what to run next.
	if !strings.Contains(screen, "✓ Claude Code: MCP server (user scope, in ~/.claude.json)") {
		t.Errorf("the screen never said what Claude Code was given:\n%s", screen)
	}
	left := leftOn(screen)
	for _, want := range []string{"◇  " + pageShare + "\n│  Agents in ~/code\n", "◇  " + pageAccept + "\n│  Only my machines\n", "◇  Set up 1 agent\n│  ✻ Claude Code\n", "◇  Shared with acme\n│  " + elsewhere + "\n", "cdrop list"} {
		if !strings.Contains(left, want) {
			t.Errorf("the terminal was not left with %q:\n%s", want, left)
		}
	}
}

// Someone alone in their org has nobody to share agents with, so setup does not ask what to share: it
// joins, sets up the agents, and says the org is theirs so far.
func TestAFirstSetupAloneInAnOrgIsNotAskedWhatToShare(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude")
	server, token := orgToJoin(t)
	_, screen, err := atTerminal(t, []press{{pageHarness, enter}, {pageDone, ""}}, "join", "--server", server, "--name", "laptop", token)
	if err != nil {
		t.Fatalf("join: %v\n%s", err, screen)
	}
	if !strings.Contains(screen, "They get a cdrop skill, and can run cdrop without asking you.") || !strings.Contains(screen, "◻ Add MCP server") || strings.Contains(f.commands(), "mcp add") || strings.Contains(f.read(t, ".claude/settings.json"), "SessionStart") {
		t.Errorf("first setup did not default to CLI skill only:\n%s", screen)
	}
	for _, page := range []string{pageShare, pageAccept} {
		if strings.Contains(screen, page) {
			t.Errorf("setup asked %q of someone alone in their org:\n%s", page, screen)
		}
	}
	// What it was not asked is as a new machine starts: only the agents added, and messages from the org.
	if got, folders := daemonArgsIn(t), foldersIn(t, f); got != "" || len(folders) != 0 {
		t.Errorf("the daemon runs with %q and the machine shares %v", got, folders)
	}
	left := leftOn(screen)
	for _, want := range []string{"◇  Joined acme\n│  this machine is laptop\n", "acme is ready", "Nobody else is in it yet.", "cdrop machines invite"} {
		if !strings.Contains(left, want) {
			t.Errorf("the terminal was not left with %q:\n%s", want, left)
		}
	}
}

// Someone alone in their org has no other agent to reach, so setup offers to reach one running here: it
// asks the agent what it is working on, and leaves the answer on the terminal.
func TestAFirstSetupAloneOffersToAskAnAgentRunningHere(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	agent := f.agent(42, "/work/app")
	old := askAgent
	t.Cleanup(func() { askAgent = old })
	var asked []string
	askAgent = func(_ context.Context, session, question, from string) (string, error) {
		asked = append(asked, session+": "+question)
		return "Fixing the login\nredirect.", nil
	}
	server, token := orgToJoin(t)
	_, screen, err := atTerminal(t, []press{
		{pageAdd, enter}, // shares none of them, which asking one does not need
		{"See it work?", enter},
		{pageDone, ""},
	}, "join", "--server", server, "--name", "laptop", token)
	if err != nil {
		t.Fatalf("join: %v\n%s", err, screen)
	}
	if !slices.Equal(asked, []string{agent + ": " + tryQuestion}) {
		t.Errorf("asked %q", asked)
	}
	if left := leftOn(screen); !strings.Contains(left, "◇  Asked π "+agent+" what it is working on\n│  Fixing the login redirect.\n") {
		t.Errorf("the terminal was not left with the agent's answer:\n%s", left)
	}

	// Saying no asks nothing, and setup ends the same.
	if _, _, err := executeRoot(t, "leave"); err != nil {
		t.Fatal(err)
	}
	asked = nil
	_, screen, err = atTerminal(t, []press{{pageAdd, enter}, {"See it work?", "2"}, {pageDone, ""}}, "join", "--server", server, "--name", "laptop", token)
	if err != nil || len(asked) != 0 {
		t.Fatalf("join, not now: %v, asked %q\n%s", err, asked, screen)
	}
}

func TestSetupAsksWhereNewAgentsOpenAndSavesItOnTheLastPage(t *testing.T) {
	newFakeMachine(t, "darwin", "claude", "tmux", "t3")
	for _, v := range []string{"REX_BIN_DIR", "CONTEXT_DROP_REX_BIN", "CONTEXT_DROP_TMUX_BIN", "CONTEXT_DROP_T3_BIN", "T3CODE_HOME"} {
		t.Setenv(v, "") // only what this test installs
	}
	path := useTempCLIConfig(t)
	steps := []press{
		{pageHarness, enter},
		{pageLaunch, "3"}, // whichever I'm in, tmux, T3 Code
	}
	if _, screen, err := atTerminal(t, append(steps, press{pageReview, ""}), "setup", "agents"); err == nil {
		t.Fatalf("leaving at the last look: %v\n%s", err, screen)
	} else if !strings.Contains(screen[strings.LastIndex(screen, pageReview):], "open: T3 Code thread") {
		t.Errorf("the last look does not say where new agents will open:\n%s", screen)
	}
	if data, _ := os.ReadFile(path); strings.Contains(string(data), "launch_in") {
		t.Fatalf("saved before the last page:\n%s", data)
	}
	if _, screen, err := atTerminal(t, append(steps, press{pageReview, enter}), "setup", "agents"); err != nil {
		t.Fatalf("setup agents: %v\n%s", err, screen)
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), `launch_in = "t3-code"`) {
		t.Fatalf("config = %s", data)
	}
}

// With no multiplexer, an app is the only place `start` can open an agent, so setup still asks.
func TestSetupAsksWhereNewAgentsOpenWhenAnAppIsTheOnlyPlace(t *testing.T) {
	newFakeMachine(t, "darwin", "claude", "t3")
	for _, v := range []string{"REX_BIN_DIR", "CONTEXT_DROP_REX_BIN", "CONTEXT_DROP_TMUX_BIN", "CONTEXT_DROP_T3_BIN", "T3CODE_HOME"} {
		t.Setenv(v, "")
	}
	path := useTempCLIConfig(t)
	steps := []press{{pageHarness, enter}, {pageLaunch, "2"}, {pageReview, enter}} // whichever I'm in, T3 Code
	if _, screen, err := atTerminal(t, steps, "setup", "agents"); err != nil {
		t.Fatalf("setup agents: %v\n%s", err, screen)
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), `launch_in = "t3-code"`) {
		t.Fatalf("config = %s", data)
	}
}

func TestSetupPagesEscGoesBackAStepAndCtrlCLeaves(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	server, token := orgWithATeammate(t)
	_, screen, err := atTerminal(t, []press{
		{pageShare, "2"},  // every agent on this machine
		{pageAccept, esc}, // no: back to what to share
		{pageShare, "1"},  // only the ones I pick
		{pageAccept, "3"}, // and nobody may message them
		{pageDone, ""},
	}, "join", "--server", server, "--name", "laptop", token)
	if err != nil {
		t.Fatalf("join: %v\n%s", err, screen)
	}
	if got := daemonArgsIn(t); got != "--accept none" {
		t.Errorf("the daemon runs with %q", got)
	}
	// The answer gone back over is not left on the terminal beside the one that replaced it.
	if left := leftOn(screen); strings.Contains(left, "Every agent on this machine") || !strings.Contains(left, "◇  "+pageShare+"\n│  Only the ones I pick\n") {
		t.Errorf("the terminal kept the answer that was taken back:\n%s", left)
	}

	before := f.commands()
	_, _, err = atTerminal(t, []press{{"Context Drop on laptop", enter}, {pageShare, "2"}, {pageAccept, enter}, {pageStart, enter}, {pageReview, ctrlC}}, "setup")
	if err == nil || f.commands() != before || daemonArgsIn(t) != "--accept none" {
		t.Fatalf("ctrl+c on the last look: err %v, daemon %q, ran:\n%s", err, daemonArgsIn(t), strings.TrimPrefix(f.commands(), before))
	}
}

// Staying on this computer is a choice on the first page: it joins nothing and runs no daemon, and going back
// over it leaves the ways into an org as they were.
func TestSetupPagesOfferThisComputerOnly(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude")
	_, screen, err := atTerminal(t, []press{
		{pageHow, "2"},
		{pageHarness, esc},
		{pageHow, enter}, // still the one chosen
		{pageHarness, enter},
		{pageDone, ""},
	}, "setup", "--server", "http://127.0.0.1:1") // no server is asked for anything
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, screen)
	}
	if _, isJoined, _ := joined(); isJoined || strings.Contains(f.commands(), "launchctl") {
		t.Errorf("joined = %v, ran:\n%s", isJoined, f.commands())
	}
	if cfg, err := config.LoadCLIConfigFile(); err != nil || !cfg.LocalOnly {
		t.Errorf("config = %+v, %v; want local only", cfg, err)
	}
	if left := leftOn(screen); strings.Count(left, "On this computer only") != 1 || !strings.Contains(left, "Local messaging is set up") {
		t.Errorf("the terminal was left with:\n%s", left)
	}

	// Chosen and taken back, it changes nothing about joining an org.
	newFakeMachine(t, "darwin", "claude")
	server, token := orgToJoin(t)
	_, screen, err = atTerminal(t, []press{{pageHow, "2"}, {pageHarness, esc}, {pageHow, "3"}, {pageInvite, token + enter}, {pageHarness, enter}, {pageDone, ""}},
		"setup", "--server", server, "--name", "laptop")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, screen)
	}
	if m, isJoined, _ := joined(); !isJoined || m.Org != "acme" || !strings.Contains(leftOn(screen), "Running in the background") {
		t.Errorf("joined = %+v, %v:\n%s", m, isJoined, leftOn(screen))
	}
}

func TestSetupPagesShowTheCodeToApproveAndGoOnWhenItIs(t *testing.T) {
	newFakeMachine(t, "darwin")
	srv, _, opened := labWithItsOwnersBrowser(t)
	_, screen, err := atTerminal(t, []press{
		{pageHow, enter}, // sign in with your browser, the first choice
		{pageDone, ""},
	}, "setup", "--server", srv, "--name", "laptop", "--no-daemon")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, screen)
	}
	code := strings.TrimPrefix(*opened, srv+"/device?code=")
	if !strings.Contains(screen, "│  "+code+"\n") && !strings.Contains(screen, "│  "+code+"\r\n") || !strings.Contains(screen, "Then approve laptop.") || !strings.Contains(screen, *opened) {
		t.Errorf("the page did not show the code %s and the link %s:\n%s", code, *opened, screen)
	}
	if m, isJoined, _ := joined(); !isJoined || m.Org != "lab" || m.Machine != "laptop" {
		t.Errorf("joined = %+v, %v", m, isJoined)
	}
}

func TestSetupPagesOnAServerWithNoSignInSayWhyAndTakeAnInvite(t *testing.T) {
	newFakeMachine(t, "darwin")
	server, token := orgToJoin(t)
	_, screen, err := atTerminal(t, []press{
		{pageHow, "1"},                     // sign in with your browser: this server has nobody to approve it
		{"has no sign-in, so nobody", "3"}, // back on the same page, which says so: an invite, then
		{pageInvite, "cdi_mistyped" + enter},
		{"Invite not found", ctrlU + token + enter}, // back on the invite's page, with what was typed to fix
		{pageDone, ""},
	}, "setup", "--server", server, "--name", "laptop", "--no-daemon")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, screen)
	}
	if m, isJoined, _ := joined(); !isJoined || m.Org != "acme" {
		t.Errorf("joined = %+v, %v", m, isJoined)
	}
}

func TestSetupPagesOpenOnWhatTheMachineSharesNow(t *testing.T) {
	f := newFakeMachine(t, "linux")
	server, token := orgToJoin(t)
	if _, _, err := executeRoot(t, "setup", "--server", server, "--name", "box", "--invite", token, "--share-all", "--accept", "mine", "--yes"); err != nil {
		t.Fatal(err)
	}
	before := f.commands()
	// Enter on every page keeps what each opened on.
	_, screen, err := atTerminal(t, []press{{"Context Drop on box", enter}, {pageShare, enter}, {pageAccept, enter}, {pageStart, enter}, {pageNoChange, enter}, {pageDone, ""}}, "setup")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, screen)
	}
	if f.commands() != before || daemonArgsIn(t) != "--share-all --accept mine" {
		t.Errorf("going through setup with enter changed the machine: daemon %q, ran:\n%s", daemonArgsIn(t), strings.TrimPrefix(f.commands(), before))
	}
}

// Unchecking every folder is how a machine stops sharing by folder: it goes back to only the agents added.
func TestSetupPagesWithNoFolderCheckedShareOnlyAddedAgents(t *testing.T) {
	f := newFakeMachine(t, "linux")
	code := f.path("code")
	os.MkdirAll(code, 0o755)
	server, token := orgToJoin(t)
	if _, _, err := executeRoot(t, "setup", "--server", server, "--name", "box", "--invite", token, "--share", code, "--accept", "mine", "--yes"); err != nil {
		t.Fatal(err)
	}
	if got, folders := daemonArgsIn(t), foldersIn(t, f); got != "--accept mine" || !slices.Equal(folders, []string{code}) {
		t.Fatalf("the daemon started with %q and the machine shares %v", got, folders)
	}
	_, screen, err := atTerminal(t, []press{
		{"Context Drop on box", enter},
		{pageShare, enter},           // opens on the folders it shares now
		{pageFolders, space + enter}, // ~/code, unchecked
		{pageAccept, enter},
		{pageStart, enter},
		{pageReview, enter},
		{pageDone, ""},
	}, "setup")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, screen)
	}
	if got, folders := daemonArgsIn(t), foldersIn(t, f); got != "--accept mine" || len(folders) != 0 {
		t.Errorf("after unchecking every folder the daemon runs with %q and the machine shares %v", got, folders)
	}
	if left := leftOn(screen); !strings.Contains(left, "◇  "+pageShare+"\n│  Only agents you add\n") {
		t.Errorf("the terminal is not left with what the machine shares now:\n%s", left)
	}
}

// Messages without asking is one more line under "Give them", checked on a machine that takes messages.
func TestSetupPagesOfferMessagesWithoutAskingOnAMachineThatTakesMessages(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude")
	server, token := orgWithATeammate(t)
	const change = "take messages without asking (`crossSessionInbound` set to" // the page wraps the rest
	inbound := func() string { return claudeInbound(f.path(".claude/settings.json")) }

	// Nobody may message this machine, so its first setup leaves the setting alone.
	_, screen, err := atTerminal(t, []press{
		{pageShare, "1"},
		{pageAccept, "3"},
		{pageHarness, enter},
		{pageDone, ""},
	}, "join", "--server", server, "--name", "laptop", token)
	if err != nil {
		t.Fatalf("join: %v\n%s", err, screen)
	}
	if strings.Contains(screen, change) || inbound() != "" || !strings.Contains(f.read(t, ".claude/settings.json"), claudeRules[0]) {
		t.Errorf("a machine that takes no messages was set to take them (crossSessionInbound %q):\n%s", inbound(), screen)
	}
	// Claude Code records the server it was given, as the real `claude mcp add` does.
	os.WriteFile(f.path(".claude.json"), []byte(`{"mcpServers":{"context-drop":{}}}`), 0o600)

	// Setup run again has the line. It follows who may message the machine: going back to say nobody
	// unchecks it again.
	_, screen, err = atTerminal(t, []press{
		{"Context Drop on laptop", enter},
		{pageShare, enter},
		{pageAccept, "1"},
		{pageStart, enter},
		{pageHarness, esc},
		{pageStart, esc},
		{pageAccept, "3"},
		{pageStart, enter},
		{pageHarness, enter},
		{pageNoChange, enter},
		{pageDone, ""},
	}, "setup")
	if err != nil || inbound() != "" {
		t.Fatalf("setup, back to nobody: %v, crossSessionInbound %q\n%s", err, inbound(), screen)
	}
	if !strings.Contains(screen, "◼ Messages without asking") || !strings.Contains(screen[strings.LastIndex(screen, pageHarness):], "◻ Messages without asking") {
		t.Errorf("the page does not offer messages without asking, checked while the machine took messages and unchecked after:\n%s", screen)
	}

	// On a machine that takes messages it opens checked, and unchecking it leaves the setting alone.
	_, screen, err = atTerminal(t, []press{
		{"Context Drop on laptop", enter},
		{pageShare, enter},
		{pageAccept, "2"},
		{pageStart, enter},
		{pageHarness, down + down + down + down + space + enter},
		{pageReview, enter},
		{pageDone, ""},
	}, "setup")
	if err != nil || inbound() != "" || strings.Contains(screen, change) || daemonArgsIn(t) != "--accept mine" {
		t.Fatalf("setup with the line unchecked: %v, crossSessionInbound %q, daemon %q\n%s", err, inbound(), daemonArgsIn(t), screen)
	}

	// Left checked, the last look lists the change before it is made, and the screen names it as it lands.
	_, screen, err = atTerminal(t, []press{
		{"Context Drop on laptop", enter},
		{pageShare, enter},
		{pageAccept, enter},
		{pageStart, enter},
		{pageHarness, enter},
		{pageReview, enter},
		{pageDone, ""},
	}, "setup")
	if err != nil || inbound() != "accept" {
		t.Fatalf("setup: %v, crossSessionInbound %q\n%s", err, inbound(), screen)
	}
	lastLook := screen[strings.LastIndex(screen, pageReview):]
	if !strings.Contains(lastLook, change) {
		t.Errorf("the last look does not list the change:\n%s", lastLook)
	}
	if !strings.Contains(lastLook, "✓ Claude Code: take messages without asking") {
		t.Errorf("the screen does not name the change as it is made:\n%s", lastLook)
	}
}

// A machine without Claude Code is not asked: no other harness holds messages for its person.
func TestSetupPagesAskAboutMessagesOnlyWhereClaudeCodeIs(t *testing.T) {
	f := newFakeMachine(t, "darwin", "codex")
	_, screen, err := atTerminal(t, []press{{pageHarness, enter}, {pageReview, enter}}, "setup", "agents")
	if err != nil {
		t.Fatalf("setup agents: %v\n%s", err, screen)
	}
	if strings.Contains(screen, "Messages without asking") || !strings.Contains(screen, "No approval prompts") {
		t.Errorf("a machine with only Codex was asked about messages:\n%s", screen)
	}
	if _, err := os.Stat(f.path(".codex/rules/context-drop.rules")); err != nil {
		t.Errorf("Codex did not get the reply rule: %v", err)
	}
}

func TestContextDropAloneIsSetupOnAMachineNobodySetUp(t *testing.T) {
	newFakeMachine(t, "darwin")
	useTempCLIConfig(t)
	stdout, screen, err := atTerminal(t, []press{{pageHow, esc}})
	if err != nil || !strings.Contains(stdout, "Agents:") {
		t.Fatalf("cdrop alone, then esc: %v\nscreen: %s\nstdout: %s", err, screen, stdout)
	}
	// With nobody at a terminal it is the help, as before.
	stdout, _, err = executeRoot(t)
	if err != nil || !strings.Contains(stdout, "Agents:") {
		t.Fatalf("cdrop alone with no terminal: %q, %v", stdout, err)
	}
}

// A page taller than the terminal scrolls by itself: its title, what is under the cursor and the keys
// stay in view, on a terminal however short, and nothing is drawn past the terminal's last row.
func TestATallPageKeepsItsTitleTheCursorAndTheKeysInView(t *testing.T) {
	p := &checkPage{title: "Which agents?", noun: "Agent"}
	for i := 0; i < 30; i++ {
		p.items = append(p.items, &checkItem{label: fmt.Sprintf("agent-%02d", i)})
	}
	for rows := 8; rows <= 20; rows++ {
		for _, c := range []struct {
			cursor       int
			above, below string
		}{{0, "Which agents?", "↓ more"}, {14, "↑ more", "↓ more"}, {29, "↑ more", "enter submit 0 agents"}} {
			p.cursor = c.cursor
			lines := drawn(p, 80, rows)
			if len(lines) >= rows {
				t.Errorf("on %d rows with the cursor on line %d, drew %d lines", rows, c.cursor, len(lines))
			}
			screen := strings.Join(lines, "\n")
			at := slices.IndexFunc(lines, func(l string) bool { return strings.HasSuffix(l, fmt.Sprintf("◻ agent-%02d", c.cursor)) })
			if at < 0 || !strings.Contains(screen, "◆  Which agents?") || !strings.Contains(lines[len(lines)-2], "enter submit 0 agents") || lines[len(lines)-1] != "└" {
				t.Fatalf("on %d rows with the cursor on line %d, the screen lacks the title, the cursor's line, or the keys over the corner:\n%s", rows, c.cursor, screen)
			}
			// Where the list goes on past what shows, the line at that end says so.
			first := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "◆") })
			if !strings.Contains(lines[first+1], c.above) && !strings.Contains(lines[first], c.above) || !strings.Contains(lines[len(lines)-3], c.below) && !strings.Contains(lines[len(lines)-2], c.below) {
				t.Errorf("on %d rows with the cursor on line %d, want %q at the top of the list and %q at its foot:\n%s", rows, c.cursor, c.above, c.below, screen)
			}
		}
	}
}

// space checks and unchecks the line under the cursor, as x does, and enter submits the page from any
// line. The keys say what enter would submit, counting what is checked and not the options beside it.
func TestACheckPageChecksWithSpaceAndSubmitsWithEnter(t *testing.T) {
	p := &checkPage{title: "Set up your agents", noun: "Agent", items: []*checkItem{
		{label: "Claude Code", checked: true},
		{label: "Codex", checked: true},
		{label: "Context Drop's tools", checked: true, uncounted: true},
	}}
	screen := func() string { return stripANSI(strings.Join(p.lines(80), "\n")) }
	for _, want := range []string{"◼ Claude Code", "◼ Codex", "space check", "enter submit 2 agents"} {
		if !strings.Contains(screen(), want) {
			t.Errorf("the page lacks %q:\n%s", want, screen())
		}
	}
	if n := p.key(keyPress{name: "text", text: " "}); n != navStay || p.items[0].checked || p.cursor != 0 {
		t.Fatalf("space: nav %v, checked %v, cursor %d", n, p.items[0].checked, p.cursor)
	}
	for _, want := range []string{"◻ Claude Code", "enter submit 1 agent "} {
		if !strings.Contains(screen(), want) {
			t.Errorf("after space the page lacks %q:\n%s", want, screen())
		}
	}
	if p.key(keyPress{name: "text", text: "x"}); !p.items[0].checked {
		t.Error("x did not check the line again")
	}
	p.cursor = 2
	if p.key(keyPress{name: "text", text: " "}); p.items[2].checked || !strings.Contains(screen(), "enter submit 2 agents") {
		t.Errorf("an option beside the list changed the count:\n%s", screen())
	}
	for _, k := range []string{"enter", "tab"} {
		p.picked = 7
		if n := p.key(keyPress{name: k}); n != navNext || p.picked != -1 {
			t.Errorf("%s: nav %v, picked %d", k, n, p.picked)
		}
	}
}

// A line that does something has no box, and stands one blank line under the lines to check. enter does
// it without submitting the page, which tab submits from there.
func TestACheckPageRunsAnActionLineOnEnter(t *testing.T) {
	p := &checkPage{title: "Which folders?", noun: "Folder", cursor: 2, items: []*checkItem{
		{label: "~/code", checked: true},
		{label: "~/work"},
		{label: "Add a folder…", action: true},
	}}
	var lines []string
	for _, l := range p.lines(80) {
		lines = append(lines, strings.TrimSpace(stripANSI(l)))
	}
	screen := strings.Join(lines, "\n")
	if !strings.Contains(screen, "◼ ~/code\n◻ ~/work\n\n+ Add a folder…\n\n↑↓ move • enter add a folder • tab submit 1 folder • esc back") {
		t.Errorf("the action line is not set apart, or the keys do not say what enter does on it:\n%s", screen)
	}
	if n := p.key(keyPress{name: "text", text: " "}); n != navStay {
		t.Errorf("space on the action line: nav %v", n)
	}
	if n := p.key(keyPress{name: "enter"}); n != navNext || p.picked != 2 {
		t.Errorf("enter on the action line: nav %v, picked %d", n, p.picked)
	}
	if n := p.key(keyPress{name: "tab"}); n != navNext || p.picked != -1 {
		t.Errorf("tab on the action line: nav %v, picked %d", n, p.picked)
	}
}

// A page of options taller than the terminal scrolls to the option under the cursor.
func TestATallChoicePageScrollsToTheOptionUnderTheCursor(t *testing.T) {
	p := &choicePage{title: "Which org?", cursor: 30}
	for i := 0; i < 40; i++ {
		p.options = append(p.options, option{label: fmt.Sprintf("org-%02d", i)})
	}
	screen := strings.Join(drawn(p, 80, 20), "\n")
	for _, want := range []string{"● org-30", "↑ more", "↓ more", "enter confirm"} {
		if !strings.Contains(screen, want) {
			t.Errorf("the screen lacks %q:\n%s", want, screen)
		}
	}
	if strings.Contains(screen, "org-39") {
		t.Errorf("the page's last option is held over the keys:\n%s", screen)
	}
}

// Going back over a question takes its answer off the screen: what was drawn for it is drawn over, on a
// terminal that keeps everything else it was sent.
func TestGoingBackOverAQuestionTakesItsAnswerOffTheScreen(t *testing.T) {
	term := &rows{}
	ui := &tui{out: term, cols: 60, rows: 30, subtitle: "Setting up this machine"}
	first := &choicePage{title: "Which org?", options: []option{{label: "acme"}, {label: "lab"}}}
	second := &choicePage{title: "Who can message them?", options: []option{{label: "Anyone"}, {label: "Nobody"}}}
	ui.show = first.lines
	ui.draw()
	ui.step("org", first.title, "acme")
	ui.show = second.lines
	ui.draw()
	if got := term.text(); !strings.Contains(got, "◇  Which org?\n│  acme\n│\n◆  Who can message them?") {
		t.Fatalf("the answer is not kept over the next question:\n%s", got)
	}
	ui.unstep("org")
	ui.show = first.lines
	ui.draw()
	got := term.text()
	if strings.Contains(got, "◇") || strings.Contains(got, "Who can message them?") || strings.Count(got, "Which org?") != 1 || strings.Count(got, "Context Drop") != 1 {
		t.Fatalf("going back left more than the first question on the screen:\n%s", got)
	}
}

// rows is a terminal that keeps what it is sent where the cursor was: enough of one to see what a
// screen drawn over and over leaves behind.
type rows struct {
	lines []string
	at    int
}

var cursorMove = regexp.MustCompile("^\x1b\\[(\\d*)([AJK])")

func (r *rows) Write(p []byte) (int, error) {
	for s := string(p); s != ""; {
		for r.at >= len(r.lines) {
			r.lines = append(r.lines, "")
		}
		switch m := cursorMove.FindStringSubmatch(s); {
		case m != nil && m[2] == "A":
			n := 1
			fmt.Sscanf(m[1], "%d", &n)
			r.at = max(r.at-n, 0)
			s = s[len(m[0]):]
		case m != nil && m[2] == "J":
			r.lines = r.lines[:r.at+1]
			s = s[len(m[0]):]
		case m != nil:
			s = s[len(m[0]):]
		case strings.HasPrefix(s, "\r\n"):
			// Every line setup draws is drawn whole, so the one the cursor lands on starts over.
			if r.at++; r.at < len(r.lines) {
				r.lines[r.at] = ""
			}
			s = s[2:]
		case s[0] == '\r':
			r.lines[r.at] = ""
			s = s[1:]
		default:
			if loc := ansiSequence.FindStringIndex(s); loc != nil && loc[0] == 0 {
				s = s[loc[1]:]
				continue
			}
			_, size := utf8.DecodeRuneInString(s)
			r.lines[r.at] += s[:size]
			s = s[size:]
		}
	}
	return len(p), nil
}

func (r *rows) text() string { return strings.Join(r.lines, "\n") }

// After setup, the page that offers the agents running here opens with the ones already added checked.
// It says how many enter would change, adds the ones checked and takes off the ones unchecked, and
// leaves both on the terminal.
func TestAddAgentsSaysHowManyItChangesAndTakesOffWhatIsUnchecked(t *testing.T) {
	f := newFakeMachine(t, "linux")
	before := f.agent(42, "/work/app")
	other := f.agent(43, "/work/notes")
	server, token := orgToJoin(t)
	if _, _, err := executeRoot(t, "setup", "--server", server, "--name", "box", "--invite", token, "--yes"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeRoot(t, "share", before); err != nil {
		t.Fatal(err)
	}
	_, screen, err := atTerminal(t, []press{
		{"Context Drop on box", enter},
		{pageShare, enter},
		{pageAccept, enter},
		{pageStart, enter},
		{pageNoChange, enter},
		{pageAdd, space + down + space + enter}, // space on both: one comes off, the other goes on
		{pageDone, ""},
	}, "setup")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, screen)
	}
	for _, want := range []string{"enter save 0 changes", "enter save 1 change ", "enter save 2 changes"} {
		if !strings.Contains(screen, want) {
			t.Errorf("the page never said %q:\n%s", want, screen)
		}
	}
	left := leftOn(screen)
	for _, want := range []string{"◇  Shared with acme\n│  " + other + "\n", "◇  Took off acme's network\n│  " + before + "\n"} {
		if !strings.Contains(left, want) {
			t.Errorf("the terminal was not left with %q:\n%s", want, left)
		}
	}
	added, _ := local.LoadAdded(filepath.Join(f.home, ".context-drop"))
	if len(added) != 1 || added[0].ID != other {
		t.Errorf("added agents = %+v, want only %s", added, other)
	}
}

func TestAPastedInviteGoesToTheServerItIsFor(t *testing.T) {
	const tailnet = "https://context-drop.tail-scale.ts.net"
	for _, c := range []struct {
		name, pasted, server string
		found                bool
		want                 string
	}{
		{"a whole command names its server", "cdrop setup --invite cdi_x --server https://ctx.example.com/", tailnet, true, "https://ctx.example.com"},
		{"a tailnet server makes no invites", "cdi_x", tailnet, true, agentapi.DefaultServer},
		{"an org's join token may be the tailnet server's", "cdj_x", tailnet, true, tailnet},
		{"a server named on the command line stays", "cdi_x", "https://ctx.example.com", false, "https://ctx.example.com"},
	} {
		if got := inviteServer(c.pasted, c.server, c.found); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// The start page lists the org's other machines, and starting stays with nobody until one is checked.
func TestSetupPagesPickWhoMayStartAgentsHere(t *testing.T) {
	newFakeMachine(t, "darwin")
	server, token := orgWithATeammate(t)
	if _, _, err := executeRoot(t, "join", "--server", server, "--name", "laptop", "--yes", token); err != nil {
		t.Fatal(err)
	}
	_, screen, err := atTerminal(t, []press{
		{"Context Drop on laptop", enter},
		{pageShare, enter},
		{pageAccept, "3"}, // nobody may message it, which says nothing about starting agents
		{pageStart, down + down + space + enter},
		{pageReview, enter},
		{pageDone, ""},
	}, "setup")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, screen)
	}
	if got := daemonArgsIn(t); got != "--accept none --allow-start devbox" {
		t.Fatalf("the daemon runs with %q\n%s", got, screen)
	}
	if left := leftOn(screen); !strings.Contains(left, "◇  "+pageStart+"\n│  devbox\n") {
		t.Errorf("the terminal is not left with who may start agents:\n%s", left)
	}
}

// The start page shows a machine's owner their own ID as My machines, which it lets in the same, and
// keeps a machine the org no longer lists in its own group rather than under another group's heading.
func TestSetupPagesShowTheOwnersIDAsMyMachines(t *testing.T) {
	newFakeMachine(t, "darwin")
	srv, store, _ := orgServer(t)
	ada, err := store.SignIn("github", "1", "ada@acme.test", "Ada")
	if err != nil {
		t.Fatal(err)
	}
	invite, _, err := store.Invite("acme", ada.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeRoot(t, "join", "--server", srv.URL, "--name", "laptop", "--allow-start", ada.ID+",oldbox", "--yes", invite); err != nil {
		t.Fatal(err)
	}
	_, screen, err := atTerminal(t, []press{
		{"Context Drop on laptop", enter},
		{pageShare, enter},
		{pageAccept, enter},
		{pageStart, enter},
		{pageReview, enter},
		{pageDone, ""},
	}, "setup")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, screen)
	}
	page := livePage(screen, pageStart)
	if strings.Contains(page, ada.ID) {
		t.Errorf("the start page names the owner by their ID:\n%s", page)
	}
	if !regexp.MustCompile(`Machines.*\n.*◼ oldbox`).MatchString(page) {
		t.Errorf("the start page does not list oldbox among the machines:\n%s", page)
	}
	if got := daemonArgsIn(t); got != "--allow-start mine,oldbox" {
		t.Errorf("the daemon runs with %q", got)
	}
}

func TestLocalSetupHintFitsTerminal(t *testing.T) {
	p := &setupPlan{flags: machineFlags{local: true, agentsOnly: true}, result: setupResult{Agents: []agentResult{{Status: "added"}}}}
	for _, cols := range []int{48, 80} {
		s := setupPages{p: p, t: &tui{cols: cols}}
		s.finish()
		if !strings.Contains(stripANSI(strings.Join(s.t.outro, " ")), sessionHint) {
			t.Fatal("missing restart guidance")
		}
		for _, line := range flowNote(s.t.outroTitle, s.t.outro) {
			if visibleWidth(line) >= cols {
				t.Errorf("clipped at %d columns: %s", cols, line)
			}
		}
	}
}
