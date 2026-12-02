package cli

import (
	"bytes"
	"os"
	"path/filepath"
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
		{pageFolders, enter},              // ~/code is offered, because an agent works there, and checked
		{pageAccept, "2"},                 // only my machines may message them
		{pageHarness, down + " " + enter}, // not Codex
	}
	// Up to the last look, where the terminal goes away: the machine is in the org, as the page said it
	// would be, and nothing else on it has changed.
	_, screen, err := atTerminal(t, append([]press{
		{pageWelcome, enter},
		{pageHow, "2"},
		{pageInvite, "context-drop join --server " + server + " " + token + enter}, // pasted as `invite` prints it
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
		press{"Add Agents to acme?", " " + down + " " + enter}, // the one in the shared folder is on the network already, and stays
		press{pageDone, enter},
	), "setup")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, screen)
	}
	if got := daemonArgsIn(t); got != "--share "+code+" --accept mine" {
		t.Errorf("the daemon runs with %q", got)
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
	for _, want := range []string{"✓ Sharing agents in ~/code\n", "✓ Claude Code: tools, replies without asking, briefing\n", "✓ Shared " + elsewhere + " with acme\n", "context-drop list"} {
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
	server, token := orgToJoin(t)
	_, screen, err := atTerminal(t, []press{
		{pageWelcome, enter},
		{pageShare, "2"},  // every agent on this machine
		{pageAccept, esc}, // no: back to what to share
		{pageShare, "1"},  // only the ones I add
		{pageAccept, "3"}, // and nobody may message them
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
	_, _, err = atTerminal(t, []press{{"Context Drop on laptop", enter}, {pageShare, "2"}, {pageAccept, enter}, {pageReview, ctrlC}}, "setup")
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
	_, screen, err := atTerminal(t, []press{{"Context Drop on box", enter}, {pageShare, enter}, {pageAccept, enter}, {pageNoChange, enter}, {pageDone, enter}}, "setup")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, screen)
	}
	if f.commands() != before || daemonArgsIn(t) != "--share-all --accept mine" {
		t.Errorf("going through setup with enter changed the machine: daemon %q, ran:\n%s", daemonArgsIn(t), strings.TrimPrefix(f.commands(), before))
	}
}

func TestContextDropAloneIsSetupOnAMachineNobodySetUp(t *testing.T) {
	newFakeMachine(t, "darwin")
	useTempCLIConfig(t)
	stdout, screen, err := atTerminal(t, []press{{pageWelcome, esc}})
	if err != nil || !strings.Contains(stdout, "Agents:") {
		t.Fatalf("context-drop alone, then esc: %v\nscreen: %s\nstdout: %s", err, screen, stdout)
	}
	// With nobody at a terminal it is the help, as before.
	stdout, _, err = executeRoot(t)
	if err != nil || !strings.Contains(stdout, "Agents:") {
		t.Fatalf("context-drop alone with no terminal: %q, %v", stdout, err)
	}
}

// A page taller than the terminal scrolls by itself: what is under the cursor and the keys stay in view.
func TestATallPageKeepsTheCursorAndTheKeysInView(t *testing.T) {
	var screen bytes.Buffer
	p := &checkPage{title: "Which Agents?", cursor: 40}
	for i := 0; i < 50; i++ {
		p.items = append(p.items, &checkItem{label: "agent-" + string(rune('A'+i%26)) + string(rune('a'+i/26))})
	}
	ui := &tui{out: &screen, cols: 80, rows: 16, show: p.lines}
	ui.draw()
	drawn := stripANSI(screen.String())
	if n := strings.Count(drawn, "\n"); n > 16 {
		t.Fatalf("drew %d lines on a terminal of 16", n)
	}
	for _, want := range []string{"❯ ○ " + p.items[40].label, "space select", "↑ more", "↓ more"} {
		if !strings.Contains(drawn, want) {
			t.Errorf("the screen lacks %q:\n%s", want, drawn)
		}
	}
}

func TestAPastedInviteGoesToTheServerItIsFor(t *testing.T) {
	const tailnet = "https://context-drop.tail-scale.ts.net"
	for _, c := range []struct {
		name, pasted, server string
		found                bool
		want                 string
	}{
		{"a whole command names its server", "context-drop setup --invite cdi_x --server https://ctx.example.com/", tailnet, true, "https://ctx.example.com"},
		{"a tailnet server makes no invites", "cdi_x", tailnet, true, pool.DefaultServer},
		{"an org's join token may be the tailnet server's", "cdj_x", tailnet, true, tailnet},
		{"a server named on the command line stays", "cdi_x", "https://ctx.example.com", false, "https://ctx.example.com"},
	} {
		if got := inviteServer(c.pasted, c.server, c.found); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
