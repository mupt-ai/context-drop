package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/pool"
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
	pageWelcome  = "Welcome to Context Drop"
	pageHow      = "Join an Org"
	pageInvite   = "Paste Your Invite"
	pageName     = "Name This Machine"
	pageShare    = "Which Agents Can Your Org Reach?"
	pageFolders  = "Which Folders?"
	pageAccept   = "Who Can Message Your Agents?"
	pageStart    = "Who Can Start Agents Here?"
	pageHarness  = "Set Up Your Agents"
	pageLaunch   = "Where Should New Agents Open?"
	pageReview   = "Ready to Set Up"
	pageNoChange = "Nothing to Change"
	pageDone     = "This Machine Is Set Up"
)

func TestSetupPagesAskEachThingAndChangeNothingBeforeTheLastPage(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude", "codex")
	code := f.path("code")
	os.MkdirAll(filepath.Join(code, "app"), 0o755)
	inCode := f.agent(42, filepath.Join(code, "app"))
	elsewhere := f.agent(43, "/srv/notes")
	server, token := orgToJoin(t)

	answers := []press{
		{pageShare, "3"},                  // the agents in some folders
		{pageFolders, tab},                // ~/code is offered, because an agent works there, and checked
		{pageAccept, "2"},                 // only my machines may message them
		{pageStart, tab},                  // no: only I start agents here
		{pageHarness, down + space + tab}, // not Codex
	}
	// Up to the last look, where the terminal goes away: the machine is in the org, as the page said it
	// would be, and nothing else on it has changed.
	_, screen, err := atTerminal(t, append([]press{
		{pageWelcome, enter},
		{pageHow, "2"},
		{pageInvite, "cdrop join --server " + server + " " + token + enter}, // pasted as `invite` prints it
		{pageName, ctrlU + "laptop" + enter},
	}, append(answers, press{pageReview, ""})...), "setup")
	if err == nil || !strings.Contains(err.Error(), "this machine is in org acme as laptop, and nothing else was changed") {
		t.Fatalf("leaving at the last look: %v\n%s", err, screen)
	}
	lastLook := screen[strings.LastIndex(screen, pageReview):]
	if !strings.Contains(lastLook, "Claude Code   MCP server (user scope, in ~/.claude.json)") || !strings.Contains(lastLook, "~/Library/LaunchAgents/dev.contextdrop.daemon.plist") || strings.Contains(lastLook, "Codex") {
		t.Errorf("the last look does not list what would change, file by file, and only that:\n%s", lastLook)
	}
	if ran := f.commands(); ran != "" {
		t.Errorf("before the last page was confirmed, ran:\n%s", ran)
	}
	for _, file := range []string{daemonPlist, ".claude/settings.json"} {
		if _, err := os.Stat(f.path(file)); !os.IsNotExist(err) {
			t.Errorf("before the last page was confirmed, wrote %s: %v", file, err)
		}
	}

	// Again, now on a machine that is in its org: the same answers, and this time yes.
	_, screen, err = atTerminal(t, append(append([]press{{"Context Drop on laptop", enter}}, answers...),
		press{pageReview, enter},
		press{"Add Agents to acme?", space + down + space + tab}, // the one in the shared folder is on the network already, and stays
		press{pageDone, enter},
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
	added, _ := pool.LoadAdded(filepath.Join(f.home, ".context-drop"))
	if len(added) != 1 || added[0].ID != elsewhere {
		t.Errorf("added agents = %+v, want only %s (not %s)", added, elsewhere, inCode)
	}
	// What is left on the terminal: what was done, and what to try.
	left := screen[strings.LastIndex(screen, pageDone):]
	left = left[strings.Index(left, "✓"):]
	for _, want := range []string{"✓ Sharing agents in ~/code\n", "✓ Claude Code: tools, no approval prompts, briefing, messages accepted\n", "✓ Shared " + elsewhere + " with acme\n", "cdrop list"} {
		if !strings.Contains(left, want) {
			t.Errorf("the terminal was not left with %q:\n%s", want, left)
		}
	}
}

func TestSetupAsksWhereNewAgentsOpenAndSavesItOnTheLastPage(t *testing.T) {
	newFakeMachine(t, "darwin", "claude", "tmux", "t3")
	for _, v := range []string{"REX_BIN_DIR", "CONTEXT_DROP_REX_BIN", "CONTEXT_DROP_TMUX_BIN", "CONTEXT_DROP_T3_BIN", "T3CODE_HOME"} {
		t.Setenv(v, "") // only what this test installs
	}
	path := useTempCLIConfig(t)
	steps := []press{
		{pageHarness, tab},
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
	steps := []press{{pageHarness, tab}, {pageLaunch, "2"}, {pageReview, enter}} // whichever I'm in, T3 Code
	if _, screen, err := atTerminal(t, steps, "setup", "agents"); err != nil {
		t.Fatalf("setup agents: %v\n%s", err, screen)
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), `launch_in = "t3-code"`) {
		t.Fatalf("config = %s", data)
	}
}

func TestSetupPagesEscGoesBackAStepAndCtrlCLeaves(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	server, token := orgToJoin(t)
	_, screen, err := atTerminal(t, []press{
		{pageWelcome, enter},
		{pageShare, "2"},  // every agent on this machine
		{pageAccept, esc}, // no: back to what to share
		{pageShare, "1"},  // only the ones I add
		{pageAccept, "3"}, // and nobody may message them
		{pageStart, tab},  // or start agents here
		{pageReview, enter},
		{pageDone, enter},
	}, "join", "--server", server, "--name", "laptop", token)
	if err != nil {
		t.Fatalf("join: %v\n%s", err, screen)
	}
	if got := daemonArgsIn(t); got != "--accept none" {
		t.Errorf("the daemon runs with %q", got)
	}
	// The answer gone back over is not left in the checklist beside the one that replaced it.
	if left := screen[strings.LastIndex(screen, pageDone):]; strings.Contains(left, "Sharing every agent") || !strings.Contains(left, "✓ Sharing only agents you add\n") {
		t.Errorf("the checklist kept the answer that was taken back:\n%s", left)
	}

	before := f.commands()
	_, _, err = atTerminal(t, []press{{"Context Drop on laptop", enter}, {pageShare, "2"}, {pageAccept, enter}, {pageStart, tab}, {pageReview, ctrlC}}, "setup")
	if err == nil || f.commands() != before || daemonArgsIn(t) != "--accept none" {
		t.Fatalf("ctrl+c on the last look: err %v, daemon %q, ran:\n%s", err, daemonArgsIn(t), strings.TrimPrefix(f.commands(), before))
	}
}

func TestSetupPagesShowTheCodeToApproveAndGoOnWhenItIs(t *testing.T) {
	newFakeMachine(t, "darwin")
	srv, _, opened := labWithItsOwnersBrowser(t)
	_, screen, err := atTerminal(t, []press{
		{pageWelcome, enter},
		{pageHow, enter}, // join with your browser, the first choice
		{pageNoChange, enter},
		{pageDone, enter},
	}, "setup", "--server", srv, "--name", "laptop", "--no-daemon")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, screen)
	}
	code := strings.TrimPrefix(*opened, srv+"/device?code=")
	if !strings.Contains(screen, strings.Join(strings.Split(code, ""), " ")) || !strings.Contains(screen, *opened) {
		t.Errorf("the page did not show the code %s and the link %s", code, *opened)
	}
	if m, isJoined, _ := joined(); !isJoined || m.Org != "lab" || m.Machine != "laptop" {
		t.Errorf("joined = %+v, %v", m, isJoined)
	}
}

func TestSetupPagesOnAServerWithNoSignInSayWhyAndTakeAnInvite(t *testing.T) {
	newFakeMachine(t, "darwin")
	server, token := orgToJoin(t)
	_, screen, err := atTerminal(t, []press{
		{pageWelcome, enter},
		{pageHow, "1"},                     // join with your browser: this server has nobody to approve it
		{"has no sign-in, so nobody", "2"}, // back on the same page, which says so: an invite, then
		{pageInvite, "cdi_mistyped" + enter},
		{"Invite not found", ctrlU + token + enter}, // back on the invite's page, with what was typed to fix
		{pageNoChange, enter},
		{pageDone, enter},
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
	_, screen, err := atTerminal(t, []press{{"Context Drop on box", enter}, {pageShare, enter}, {pageAccept, enter}, {pageStart, tab}, {pageNoChange, enter}, {pageDone, enter}}, "setup")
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
		{pageShare, enter},         // opens on the folders it shares now
		{pageFolders, space + tab}, // ~/code, unchecked
		{pageAccept, enter},
		{pageStart, tab},
		{pageReview, enter},
		{pageDone, enter},
	}, "setup")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, screen)
	}
	if got, folders := daemonArgsIn(t), foldersIn(t, f); got != "--accept mine" || len(folders) != 0 {
		t.Errorf("after unchecking every folder the daemon runs with %q and the machine shares %v", got, folders)
	}
	if !strings.Contains(screen, "Sharing only agents you add") {
		t.Errorf("the checklist does not say what the machine shares now:\n%s", screen)
	}
}

// Messages without asking is one more line under "Give them", checked on a machine that takes messages.
func TestSetupPagesOfferMessagesWithoutAskingOnAMachineThatTakesMessages(t *testing.T) {
	f := newFakeMachine(t, "darwin", "claude")
	server, token := orgToJoin(t)
	const change = "take messages without asking (`crossSessionInbound` set to" // the page wraps the rest
	inbound := func() string { return claudeInbound(f.path(".claude/settings.json")) }

	// Nobody may message this machine, so the line opens unchecked and setup leaves the setting alone.
	_, screen, err := atTerminal(t, []press{
		{pageWelcome, enter},
		{pageShare, "1"},
		{pageAccept, "3"},
		{pageStart, tab},
		{pageHarness, tab},
		{pageReview, enter},
		{pageDone, enter},
	}, "join", "--server", server, "--name", "laptop", token)
	if err != nil {
		t.Fatalf("join: %v\n%s", err, screen)
	}
	if !strings.Contains(screen, "□ Messages without asking      for Claude Code sessions that run") {
		t.Errorf("the page does not offer messages without asking, unchecked:\n%s", screen)
	}
	if strings.Contains(screen, change) || inbound() != "" || !strings.Contains(f.read(t, ".claude/settings.json"), claudeRules[0]) {
		t.Errorf("a machine that takes no messages was set to take them (crossSessionInbound %q):\n%s", inbound(), screen)
	}
	// Claude Code records the server it was given, as the real `claude mcp add` does.
	os.WriteFile(f.path(".claude.json"), []byte(`{"mcpServers":{"context-drop":{}}}`), 0o600)

	// The line follows who may message the machine: going back to say nobody unchecks it again.
	_, screen, err = atTerminal(t, []press{
		{"Context Drop on laptop", enter},
		{pageShare, enter},
		{pageAccept, "1"},
		{pageStart, tab},
		{pageHarness, esc},
		{pageStart, esc},
		{pageAccept, "3"},
		{pageStart, tab},
		{pageHarness, tab},
		{pageNoChange, enter},
		{pageDone, enter},
	}, "setup")
	if err != nil || inbound() != "" {
		t.Fatalf("setup, back to nobody: %v, crossSessionInbound %q\n%s", err, inbound(), screen)
	}

	// On a machine that takes messages it opens checked, and unchecking it leaves the setting alone.
	_, screen, err = atTerminal(t, []press{
		{"Context Drop on laptop", enter},
		{pageShare, enter},
		{pageAccept, "2"},
		{pageStart, tab},
		{pageHarness, down + down + down + down + space + tab},
		{pageReview, enter},
		{pageDone, enter},
	}, "setup")
	if err != nil || inbound() != "" || strings.Contains(screen, change) || daemonArgsIn(t) != "--accept mine" {
		t.Fatalf("setup with the line unchecked: %v, crossSessionInbound %q, daemon %q\n%s", err, inbound(), daemonArgsIn(t), screen)
	}

	// Left checked, the last look lists the change before it is made, and the checklist names it after.
	_, screen, err = atTerminal(t, []press{
		{"Context Drop on laptop", enter},
		{pageShare, enter},
		{pageAccept, enter},
		{pageStart, tab},
		{pageHarness, tab},
		{pageReview, enter},
		{pageDone, enter},
	}, "setup")
	if err != nil || inbound() != "accept" {
		t.Fatalf("setup: %v, crossSessionInbound %q\n%s", err, inbound(), screen)
	}
	if lastLook := screen[strings.LastIndex(screen, pageReview):]; !strings.Contains(lastLook, change) {
		t.Errorf("the last look does not list the change:\n%s", lastLook)
	}
	if left := screen[strings.LastIndex(screen, pageDone):]; !strings.Contains(left, "✓ Claude Code: messages accepted\n") {
		t.Errorf("the checklist does not name it:\n%s", left)
	}
}

// A machine without Claude Code is not asked: no other harness holds messages for its person.
func TestSetupPagesAskAboutMessagesOnlyWhereClaudeCodeIs(t *testing.T) {
	f := newFakeMachine(t, "darwin", "codex")
	_, screen, err := atTerminal(t, []press{{pageHarness, tab}, {pageReview, enter}}, "setup", "agents")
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
	stdout, screen, err := atTerminal(t, []press{{pageWelcome, esc}})
	if err != nil || !strings.Contains(stdout, "Agents:") {
		t.Fatalf("cdrop alone, then esc: %v\nscreen: %s\nstdout: %s", err, screen, stdout)
	}
	// With nobody at a terminal it is the help, as before.
	stdout, _, err = executeRoot(t)
	if err != nil || !strings.Contains(stdout, "Agents:") {
		t.Fatalf("cdrop alone with no terminal: %q, %v", stdout, err)
	}
}

// A page taller than the terminal scrolls by itself: what is under the cursor and the keys stay in view.
func TestATallPageKeepsTheCursorAndTheKeysInView(t *testing.T) {
	var screen bytes.Buffer
	p := &checkPage{title: "Which Agents?", noun: "Agent", cursor: 40}
	for i := 0; i < 50; i++ {
		p.items = append(p.items, &checkItem{label: "agent-" + string(rune('A'+i%26)) + string(rune('a'+i/26))})
	}
	ui := &tui{out: &screen, cols: 80, rows: 16, show: p.lines}
	ui.draw()
	drawn := stripANSI(screen.String())
	if n := strings.Count(drawn, "\n"); n > 16 {
		t.Fatalf("drew %d lines on a terminal of 16", n)
	}
	for _, want := range []string{"❯ □ " + p.items[40].label, "Submit 0 Agents →", "enter select", "tab submit", "↑ more", "↓ more"} {
		if !strings.Contains(drawn, want) {
			t.Errorf("the screen lacks %q:\n%s", want, drawn)
		}
	}
}

// enter checks and unchecks the line under the cursor, as space does, and tab submits the page from any
// line. The page says what tab would submit, counting what is checked and not the options beside it.
func TestACheckPageTogglesWithEnterAndSubmitsWithTab(t *testing.T) {
	p := &checkPage{title: "Set Up Your Agents", noun: "Agent", items: []*checkItem{
		{label: "Claude Code", checked: true},
		{label: "Codex", checked: true},
		{label: "Context Drop's tools", checked: true, uncounted: true},
	}}
	screen := func() string { return stripANSI(strings.Join(p.lines(80), "\n")) }
	for _, want := range []string{"❯ ■ Claude Code", "  ■ Codex", "Submit 2 Agents →  tab", "enter select", "tab submit"} {
		if !strings.Contains(screen(), want) {
			t.Errorf("the page lacks %q:\n%s", want, screen())
		}
	}
	if n := p.key(keyPress{name: "enter"}); n != navStay || p.items[0].checked || p.cursor != 0 {
		t.Fatalf("enter: nav %v, checked %v, cursor %d", n, p.items[0].checked, p.cursor)
	}
	for _, want := range []string{"❯ □ Claude Code", "Submit 1 Agent →"} {
		if !strings.Contains(screen(), want) {
			t.Errorf("after enter the page lacks %q:\n%s", want, screen())
		}
	}
	if p.key(keyPress{text: " "}); !p.items[0].checked {
		t.Error("space did not check the line again")
	}
	p.cursor = 2
	if p.key(keyPress{name: "enter"}); p.items[2].checked || !strings.Contains(screen(), "Submit 2 Agents →") {
		t.Errorf("an option beside the list changed the count:\n%s", screen())
	}
	if n := p.key(keyPress{name: "tab"}); n != navNext || p.picked != -1 {
		t.Errorf("tab: nav %v, picked %d", n, p.picked)
	}
}

// A line that does something has no box. enter and space do it without submitting the page, and tab
// submits the page from there as from any line.
func TestACheckPageRunsAnActionLineOnEnter(t *testing.T) {
	p := &checkPage{title: "Which Folders?", noun: "Folder", cursor: 1, items: []*checkItem{
		{label: "~/code", checked: true},
		{label: "Add a folder…", action: true},
	}}
	screen := stripANSI(strings.Join(p.lines(80), "\n"))
	for _, want := range []string{"  ■ ~/code", "❯ + Add a folder…", "Submit 1 Folder →", "enter add a folder", "tab submit"} {
		if !strings.Contains(screen, want) {
			t.Errorf("the page lacks %q:\n%s", want, screen)
		}
	}
	if strings.Contains(screen, "enter select") {
		t.Errorf("the keys offer to select a line that has no box:\n%s", screen)
	}
	for _, k := range []keyPress{{text: " "}, {name: "enter"}} {
		p.picked = -1
		if n := p.key(k); n != navNext || p.picked != 1 {
			t.Errorf("%+v on the action line: nav %v, picked %d", k, n, p.picked)
		}
	}
	if n := p.key(keyPress{name: "tab"}); n != navNext || p.picked != -1 {
		t.Errorf("tab on the action line: nav %v, picked %d", n, p.picked)
	}
}

// A page of options taller than the terminal scrolls to the option under the cursor: with its keys at
// the foot of the frame, none of its own lines is held in place over them.
func TestATallChoicePageScrollsToTheOptionUnderTheCursor(t *testing.T) {
	p := &choicePage{title: "Which Org?", cursor: 30}
	for i := 0; i < 40; i++ {
		p.options = append(p.options, option{label: fmt.Sprintf("org-%02d", i)})
	}
	var screen bytes.Buffer
	ui := &tui{out: &screen, cols: 80, rows: 20, show: p.lines}
	ui.draw()
	drawn := stripANSI(screen.String())
	for _, want := range []string{"❯ [31] org-30", "↑ more", "↓ more", "enter confirm"} {
		if !strings.Contains(drawn, want) {
			t.Errorf("the screen lacks %q:\n%s", want, drawn)
		}
	}
	if strings.Contains(drawn, "org-39") {
		t.Errorf("the page's last option is held over the keys:\n%s", drawn)
	}
}

// What stays at the bottom of a page that scrolls is one blank line under the list: under "↓ more" while
// more is below, and under the last line once the list has reached its end.
func TestATallPageKeepsOneBlankLineAboveWhatEnterSubmits(t *testing.T) {
	p := &checkPage{title: "Which Agents?", noun: "Agent"}
	for i := 0; i < 30; i++ {
		p.items = append(p.items, &checkItem{label: fmt.Sprintf("agent-%02d", i)})
	}
	draw := func(cursor int) []string {
		p.cursor = cursor
		var screen bytes.Buffer
		ui := &tui{out: &screen, cols: 80, rows: 16, show: p.lines}
		ui.draw()
		var lines []string
		for _, l := range strings.Split(stripANSI(screen.String()), "\n") {
			lines = append(lines, strings.Trim(l, "│ \r")) // less the frame's sides
		}
		return lines
	}
	for _, c := range []struct {
		cursor int
		above  string
	}{{0, "↓ more"}, {15, "↓ more"}, {29, "□ agent-29"}} {
		lines := draw(c.cursor)
		at := slices.Index(lines, "Submit 0 Agents →  tab")
		// What tab submits sits right over the rule above the keys, with no row lost between them.
		if at >= 0 && !strings.HasPrefix(lines[at+1], "├") {
			t.Errorf("with the cursor on line %d, under what tab submits is %q, want the frame's rule", c.cursor, lines[at+1])
		}
		if at < 2 || lines[at-1] != "" || !strings.HasSuffix(lines[at-2], c.above) {
			t.Errorf("with the cursor on line %d, above what enter submits is %q, then %q; want %q, then a blank line:\n%s",
				c.cursor, lines[max(at-2, 0)], lines[max(at-1, 0)], c.above, strings.Join(lines, "\n"))
		}
	}
}

// A line that does something stands one blank line under the lines to check.
func TestACheckPagePartsAnActionLineFromTheChecklist(t *testing.T) {
	p := &checkPage{title: "Which Folders?", noun: "Folder", items: []*checkItem{
		{label: "~/code", checked: true},
		{label: "~/work"},
		{label: "Add a folder…", action: true},
	}}
	var lines []string
	for _, l := range p.lines(80) {
		lines = append(lines, strings.TrimSpace(stripANSI(l)))
	}
	screen := strings.Join(lines, "\n")
	if !strings.Contains(screen, "□ ~/work\n\n+ Add a folder…\n\nSubmit 1 Folder →") {
		t.Errorf("the action line is not set apart:\n%s", screen)
	}
}

// However short the terminal, the line under the cursor and the keys are drawn: where what enter submits
// would crowd the list out, it scrolls with the list in place of staying put.
func TestAShortTerminalStillShowsTheLineUnderTheCursor(t *testing.T) {
	p := &checkPage{title: "Which Agents?", noun: "Agent"}
	for i := 0; i < 30; i++ {
		p.items = append(p.items, &checkItem{label: fmt.Sprintf("agent-%02d", i)})
	}
	// Under eight rows a page is drawn whole, as it always was.
	for rows := 8; rows <= 20; rows++ {
		for _, cursor := range []int{0, 14, 29} {
			p.cursor = cursor
			var screen bytes.Buffer
			ui := &tui{out: &screen, cols: 80, rows: rows, show: p.lines}
			ui.draw()
			drawn := stripANSI(screen.String())
			if n := strings.Count(drawn, "\n"); n > rows {
				t.Errorf("on %d rows with the cursor on line %d, drew %d lines", rows, cursor, n)
			}
			for _, want := range []string{fmt.Sprintf("❯ □ agent-%02d", cursor), "tab submit"} {
				if !strings.Contains(drawn, want) {
					t.Errorf("on %d rows with the cursor on line %d, the screen lacks %q:\n%s", rows, cursor, want, drawn)
				}
			}
		}
	}
}

// After setup, the page that offers the agents running here opens with the ones already added checked.
// It says how many enter would change, adds the ones checked and takes off the ones unchecked, and
// leaves both in the checklist.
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
		{pageStart, tab},
		{pageNoChange, enter},
		{"Add Agents to acme?", space + down + space + tab}, // space on both: one comes off, the other goes on
		{pageDone, enter},
	}, "setup")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, screen)
	}
	page := screen[strings.Index(screen, "Add Agents to acme?"):]
	for _, want := range []string{"Save 0 Changes →", "Save 1 Change →", "Save 2 Changes →", "tab save",
		"Shared " + other + " with acme", "Took " + before + " off acme's network"} {
		if !strings.Contains(page, want) {
			t.Errorf("the screen lacks %q:\n%s", want, page)
		}
	}
	added, _ := pool.LoadAdded(filepath.Join(f.home, ".context-drop"))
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
		{"a tailnet server makes no invites", "cdi_x", tailnet, true, pool.DefaultServer},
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
	srv, store, token := orgServer(t)
	if _, _, _, err := store.Join(token, "devbox"); err != nil {
		t.Fatal(err)
	}
	_, screen, err := atTerminal(t, []press{
		{pageWelcome, enter},
		{pageShare, "1"},
		{pageAccept, "3"}, // nobody may message it, which says nothing about starting agents
		{pageStart, down + down + space + tab},
		{pageReview, enter},
		{pageDone, enter},
	}, "join", "--server", srv.URL, "--name", "laptop", token)
	if err != nil {
		t.Fatalf("join: %v\n%s", err, screen)
	}
	if got := daemonArgsIn(t); got != "--accept none --allow-start devbox" {
		t.Fatalf("the daemon runs with %q\n%s", got, screen)
	}
	if !strings.Contains(screen, "✓ Letting devbox start agents here") {
		t.Errorf("the checklist does not say who may start agents:\n%s", screen)
	}
}

// The start page shows a machine's owner their own ID as My Machines, which it lets in the same, and
// keeps one the org no longer lists in its own group, by name rather than under another group's heading.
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
		{pageStart, tab},
		{pageReview, enter},
		{pageDone, enter},
	}, "setup")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, screen)
	}
	page := screen[strings.LastIndex(screen, pageStart):]
	page = page[:strings.Index(page, pageReview)]
	if strings.Contains(page, ada.ID) {
		t.Errorf("the start page names the owner by their ID:\n%s", page)
	}
	if !regexp.MustCompile(`Machines.*\n.*oldbox +not in the org now`).MatchString(stripANSI(page)) {
		t.Errorf("the start page does not list oldbox among the machines:\n%s", page)
	}
	if got := daemonArgsIn(t); got != "--allow-start mine,oldbox" {
		t.Errorf("the daemon runs with %q", got)
	}
}
