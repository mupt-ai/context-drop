package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLaunchAtPlacement(t *testing.T) {
	cases := []struct {
		name string
		mux  string
		at   Placement
		// reply answers the multiplexer's commands; the command that opens the
		// pane must return a pane.
		reply func(cmd string) string
		want  []string // commands that must have run, with DIR for the directory
	}{
		{
			name:  "rex session opens a new window there",
			mux:   MuxRex,
			at:    Placement{Session: "calm-prairie"},
			reply: func(string) string { return `{"window_id":"window:w","block_ids":["block:new"]}` },
			want:  []string{"rex run -s calm-prairie --cwd DIR --label claude-x --json -- claude", "rex window rename -s calm-prairie window:w claude-x"},
		},
		{
			name:  "rex block opens a split beside it",
			mux:   MuxRex,
			at:    Placement{Session: "calm-prairie", Pane: "reviewer"},
			reply: func(string) string { return `{"block_ids":["block:new"]}` },
			want:  []string{"rex run -s calm-prairie -b reviewer --split right --cwd DIR --label claude-x --json -- claude"},
		},
		{
			name:  "rex window needs a split",
			mux:   MuxRex,
			at:    Placement{Window: "window:w"},
			reply: func(string) string { return `{"block_ids":["block:new"]}` },
			want:  []string{"rex run -w window:w --split right --cwd DIR --label claude-x --json -- claude"},
		},
		{
			name:  "tmux session opens a window there",
			mux:   MuxTmux,
			at:    Placement{Session: "work"},
			reply: func(string) string { return "%9\twork\t3\n" },
			want:  []string{"tmux new-window -t work: -n claude-x -c DIR -P -F #{pane_id}\t#{session_name}\t#{window_index} -- claude"},
		},
		{
			name:  "tmux window opens a split",
			mux:   MuxTmux,
			at:    Placement{Session: "work", Window: "2"},
			reply: func(string) string { return "%9\twork\t2\n" },
			want:  []string{"tmux split-window -h -t work:2 -c DIR -P -F #{pane_id}\t#{session_name}\t#{window_index} -- claude"},
		},
		{
			name:  "tmux pane ID is used as the target",
			mux:   MuxTmux,
			at:    Placement{Session: "work", Pane: "%5"},
			reply: func(string) string { return "%9\twork\t2\n" },
			want:  []string{"tmux split-window -h -t %5 -c DIR -P -F #{pane_id}\t#{session_name}\t#{window_index} -- claude"},
		},
		{
			name: "herdr workspace label resolves to its ID",
			mux:  MuxHerdr,
			at:   Placement{Session: "ctxws"},
			reply: func(cmd string) string {
				if strings.HasPrefix(cmd, "herdr workspace list") {
					return `{"result":{"workspaces":[{"workspace_id":"w1","label":"ctxws"}]}}`
				}
				return `{"result":{"root_pane":{"pane_id":"w1:p3","tab_id":"w1:t3","workspace_id":"w1"}}}`
			},
			want: []string{"herdr tab create --cwd DIR --label claude-x --workspace w1", "herdr pane run w1:p3 exec claude"},
		},
		{
			name: "herdr tab splits its focused pane",
			mux:  MuxHerdr,
			at:   Placement{Window: "notes"},
			reply: func(cmd string) string {
				switch {
				case strings.HasPrefix(cmd, "herdr tab list"):
					return `{"result":{"tabs":[{"tab_id":"w1:t2","label":"notes"}]}}`
				case strings.HasPrefix(cmd, "herdr pane list"):
					return `{"result":{"panes":[{"pane_id":"w1:p1","tab_id":"w1:t1","focused":true},{"pane_id":"w1:p2","tab_id":"w1:t2"},{"pane_id":"w1:p5","tab_id":"w1:t2","focused":true}]}}`
				}
				return `{"result":{"pane":{"pane_id":"w1:p6","tab_id":"w1:t2","workspace_id":"w1"}}}`
			},
			want: []string{"herdr pane split w1:p5 --direction right --cwd DIR", "herdr pane rename w1:p6 claude-x", "herdr pane run w1:p6 exec claude"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newFakeHost(t)
			h.vars = map[string]string{"CONTEXT_DROP_REX_BIN": "rex"}
			h.respond = func(args []string) ([]byte, error) { return []byte(c.reply(strings.Join(args, " "))), nil }
			dir := t.TempDir()
			res, err := Launch(context.Background(), newEnvFor(h), []Provider{claudeProvider{}}, LaunchOptions{
				Kind: Claude, Dir: dir, Name: "claude-x", Mux: c.mux, At: c.at,
			})
			if err != nil || res.Pane == "" || res.Status != LaunchStarted {
				t.Fatalf("res=%+v err=%v", res, err)
			}
			ran := map[string]bool{}
			for _, cmd := range h.commands {
				ran[strings.Join(cmd, " ")] = true
			}
			for _, w := range c.want {
				if w = strings.ReplaceAll(w, "DIR", dir); !ran[w] {
					t.Errorf("missing %q in %q", w, h.commands)
				}
			}
		})
	}
}

// A session that is named and missing is never made: the caller is told which there are, to name one.
func TestLaunchInAMissingSessionNamesTheOnesThereAre(t *testing.T) {
	cases := []struct {
		mux string
		// list answers the command that lists the multiplexer's sessions; every other command fails, as
		// the multiplexer's does for a session it does not have.
		list func(cmd string) (string, bool)
		want string
	}{
		{MuxTmux, func(cmd string) (string, bool) {
			return "context-drop\t$0\nscratch\t$1\n", strings.HasPrefix(cmd, "tmux list-sessions")
		}, `tmux has no session "work"; its sessions are context-drop, scratch`},
		{MuxHerdr, func(cmd string) (string, bool) {
			return `{"result":{"workspaces":[{"workspace_id":"w1","label":"main"},{"workspace_id":"w2","label":""}]}}`, cmd == "herdr workspace list"
		}, `herdr has no workspace "work"; its workspaces are main, w2`},
		{MuxRex, func(cmd string) (string, bool) {
			return `{"sessions":[{"session_id":"session:s1","label":"evals"},{"session_id":"session:s2","label":"personal"}]}`, strings.HasSuffix(cmd, " ls --json")
		}, `rex has no session "work"; its sessions are evals, personal`},
	}
	for _, c := range cases {
		t.Run(c.mux, func(t *testing.T) {
			h := newFakeHost(t)
			h.vars = map[string]string{"CONTEXT_DROP_REX_BIN": "rex"}
			h.respond = func(args []string) ([]byte, error) {
				if out, ok := c.list(strings.Join(args, " ")); ok {
					return []byte(out), nil
				}
				return nil, fmt.Errorf("no such session: work")
			}
			_, err := Launch(context.Background(), newEnvFor(h), []Provider{claudeProvider{}}, LaunchOptions{
				Kind: Claude, Dir: t.TempDir(), Name: "x", Mux: c.mux, At: Placement{Session: "work"},
			})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want it to say %q", err, c.want)
			}
			for _, cmd := range h.commands {
				if cmd[1] == "new-session" || cmd[1] == "new" || strings.Join(cmd[1:3], " ") == "workspace create" {
					t.Fatalf("made a session for one that was named: %q", cmd)
				}
			}
		})
	}
}

// fakeRex answers rex as the real one does for a caller that is in no block: with more than one session
// and none named, `rex run` refuses to choose.
func fakeRex(inBlock bool, sessions ...string) func(args []string) ([]byte, error) {
	return func(args []string) ([]byte, error) {
		cmd := strings.Join(args, " ")
		switch {
		case strings.HasSuffix(cmd, " ls --json"):
			var list []string
			for _, label := range sessions {
				list = append(list, fmt.Sprintf(`{"session_id":"session:%s","label":%q}`, label, label))
			}
			return []byte(`{"sessions":[` + strings.Join(list, ",") + `]}`), nil
		case strings.HasPrefix(cmd, "rex run --cwd") && !inBlock && len(sessions) != 1:
			return nil, fmt.Errorf("rex: exit status 3: Error: session target default is ambiguous: multiple sessions are available")
		case strings.HasPrefix(cmd, "rex run"):
			return []byte(`{"window_id":"window:w","block_ids":["block:new"]}`), nil
		case strings.HasPrefix(cmd, "rex new"):
			return []byte(`{"session_id":"session:made","initial_windows":[{"window_id":"window:w","block_ids":["block:new"]}]}`), nil
		case strings.Contains(cmd, "block ls -s session:mine"):
			return []byte(`{"blocks":[{"block_id":"block:new","window_id":"window:w"}]}`), nil
		}
		return []byte(`{}`), nil
	}
}

// Rex labels can repeat, and rex refuses a label that two sessions share. The refusal has to say how to
// name the one meant, or whoever picked the label from a list has nowhere to go.
func TestNamingASessionWhoseLabelRepeatsAsksForItsID(t *testing.T) {
	h, dir := launchHost(t, MuxRex, func(args []string) []byte { return nil })
	h.respond = func(args []string) ([]byte, error) {
		cmd := strings.Join(args, " ")
		switch {
		case strings.HasSuffix(cmd, " ls --json"):
			return []byte(`{"sessions":[{"session_id":"session:aaaa1111","label":"evals"},{"session_id":"session:bbbb2222","label":"Evals"},{"session_id":"session:cccc3333","label":"work"}]}`), nil
		case strings.HasPrefix(cmd, "rex run -s evals "):
			return nil, fmt.Errorf("rex: exit status 3: Error: session target evals is ambiguous")
		}
		return []byte(`{}`), nil
	}
	_, err := Launch(context.Background(), newEnvFor(h), Providers(), LaunchOptions{Kind: "claude", Dir: dir, Name: "claude-x", Mux: MuxRex, At: Placement{Session: "evals"}, Timeout: time.Millisecond})
	// What rex said is kept: with a label that repeats, the start may still have failed for another reason.
	want := `rex has 2 sessions called "evals": name the one you mean by its ID, session:aaaa1111 or session:bbbb2222 (rex: exit status 3: Error: session target evals is ambiguous)`
	if err == nil || err.Error() != want {
		t.Fatalf("start in a session whose label repeats: %v, want %q", err, want)
	}
	// A list of them for an agent to pick from tells the two apart.
	if got, want := SessionNames([]MuxSession{{Name: "evals", ID: "session:aaaa1111"}, {Name: "Evals", ID: "session:bbbb2222"}, {Name: "work", ID: "session:cccc3333"}}),
		"evals (session:aaaa1111), Evals (session:bbbb2222), work"; got != want {
		t.Fatalf("the sessions are listed as %q, want %q", got, want)
	}
}

// The daemon starts the agents the org asks for, and it runs in no rex block, where rex has no session of
// its own to open a block in. The session is picked here, so the start does not fail on rex's refusal.
func TestRexPicksTheSessionWhenNoneIsNamed(t *testing.T) {
	cases := []struct {
		name     string
		dir      string // below the home folder
		worktree string // the checkout dir is a git worktree of, below the home folder
		inBlock  bool
		sessions []string
		want     string // what opens the block, with DIR for the directory
		session  string
	}{
		{name: "the session labelled like the folder", dir: "code/tingus-pingus", sessions: []string{"context-drop", "Tingus-Pingus", "evals"},
			want: "rex run -s session:Tingus-Pingus --cwd DIR --label claude-x --json -- claude", session: "Tingus-Pingus"},
		{name: "or like a folder above it", dir: "code/evals/runs/today", sessions: []string{"context-drop", "evals"},
			want: "rex run -s session:evals --cwd DIR --label claude-x --json -- claude", session: "evals"},
		{name: "or like the repository a worktree belongs to", dir: "worktrees/fix-login", worktree: "code/dari-mono", sessions: []string{"context-drop", "dari-mono"},
			want: "rex run -s session:dari-mono --cwd DIR --label claude-x --json -- claude", session: "dari-mono"},
		{name: "else the one called context-drop", dir: "notes", sessions: []string{"evals", "context-drop"},
			want: "rex run -s session:context-drop --cwd DIR --label claude-x --json -- claude", session: "context-drop"},
		{name: "which is made when there is none", dir: "notes", sessions: []string{"evals", "personal"},
			want: "rex new context-drop --cwd DIR --window claude-x --json -- claude", session: "context-drop"},
		{name: "a caller in a block keeps its own session", dir: "notes", inBlock: true, sessions: []string{"mine", "context-drop"},
			want: "rex run --cwd DIR --label claude-x --json -- claude", session: "mine"},
		{name: "unless another is labelled like the folder", dir: "code/evals", inBlock: true, sessions: []string{"mine", "evals"},
			want: "rex run -s session:evals --cwd DIR --label claude-x --json -- claude", session: "evals"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newFakeHost(t)
			h.vars = map[string]string{"CONTEXT_DROP_REX_BIN": "rex"}
			if c.inBlock {
				h.vars["REX_BLOCK"] = "block:caller"
			}
			h.respond = fakeRex(c.inBlock, c.sessions...)
			dir := filepath.Join(h.home, c.dir)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if c.worktree != "" {
				h.write(c.dir+"/.git", "gitdir: "+filepath.Join(h.home, c.worktree, ".git", "worktrees", filepath.Base(dir))+"\n")
			}
			res, err := Launch(context.Background(), newEnvFor(h), []Provider{claudeProvider{}}, LaunchOptions{
				Kind: Claude, Dir: dir, Name: "claude-x", Mux: MuxRex,
			})
			if err != nil {
				t.Fatal(err)
			}
			if res.Pane != "block:new" || res.Location.Session != c.session {
				t.Errorf("opened %+v, want block:new in session %q", res.Location, c.session)
			}
			var opened []string
			for _, cmd := range h.commands {
				if cmd[1] == "run" || cmd[1] == "new" {
					opened = append(opened, strings.ReplaceAll(strings.Join(cmd, " "), dir, "DIR"))
				}
			}
			if len(opened) != 1 || opened[0] != c.want {
				t.Errorf("opened with %q, want %q", opened, c.want)
			}
		})
	}
}

const (
	claudeTrustNo = `
 Quick safety check: Is this a project you created or one you trust? (Like your
 own code, a well-known open source project, or work from your team).

 ❯ No, exit
   Yes, I trust this folder

 Enter to confirm · Esc to cancel`
	claudeTrustYes = `
 Quick safety check: Is this a project you created or one you trust? (Like your
 own code, a well-known open source project, or work from your team).

   No, exit
 ❯ Yes, I trust this folder

 Enter to confirm · Esc to cancel`
	codexTrust = `
  > You are in /tmp/x

  Do you trust the contents of this directory? Working with untrusted contents
  comes with higher risk of prompt injection.

› 1. Yes, continue
  2. No, quit

  Press enter to continue`
	museTrust = `
Do you trust this workspace?

Workspace:
/tmp/x

Trusting allows project-local skills, rules, hooks, and plugin config to load
before the model runs.

Only trust this workspace when you trust its contents.

⟩ 1  Trust and continue
  2  Quit

Use Up/Down or 1/2, then Enter. Esc quits.`
	codexReady = `
  >_ OpenAI Codex (v0.167.1)

› Ask Codex to do anything

  ? for shortcuts`
)

func TestFirstRunScreens(t *testing.T) {
	cases := []struct {
		screen, kind, key string
	}{
		{claudeTrustNo, ScreenTrust, "down"},
		{claudeTrustYes, ScreenTrust, "enter"},
		{codexTrust, ScreenTrust, "enter"},
		{"Do you trust the files in this folder?\n❯ 1. Yes, allow Codex to work in this folder without asking for approval", ScreenTrust, ""},
		{"Select login method:\n❯ 1. Claude account with subscription", ScreenSetup, ""},
		{museTrust, ScreenTrust, "enter"},
		{strings.Replace(museTrust, "⟩ 1  Trust and continue\n  2  Quit", "  1  Trust and continue\n⟩ 2  Quit", 1), ScreenTrust, "down"},
		{codexReady, "", ""},
		{"", "", ""},
	}
	for _, c := range cases {
		if got := firstRunScreen(c.screen); got != c.kind {
			t.Errorf("firstRunScreen(%q) = %q, want %q", c.screen, got, c.kind)
		}
		if got := trustKey(c.screen); got != c.key {
			t.Errorf("trustKey(%q) = %q, want %q", c.screen, got, c.key)
		}
	}
	// Only the bottom of the pane counts: a trust prompt long scrolled away is not one.
	old := claudeTrustYes + strings.Repeat("\nlater output", firstRunLines)
	if got := firstRunScreen(old); got != "" {
		t.Errorf("scrolled-away prompt = %q", got)
	}
}

// trustHost fakes a tmux pane whose agent shows screens in turn; the agent
// registers once the screen no longer asks anything.
func trustHost(t *testing.T, screens map[string]string, first string) (*fakeHost, string, *[]string) {
	h := newFakeHost(t)
	dir := t.TempDir()
	screen, keys := first, &[]string{}
	h.respond = func(args []string) ([]byte, error) {
		switch {
		case args[1] == "new-window":
			return []byte("%4\tcontext-drop\t1\n"), nil
		case args[1] == "capture-pane":
			return []byte(screen), nil
		case args[1] == "send-keys":
			key := args[len(args)-1]
			*keys = append(*keys, key)
			screen = screens[screen+"+"+key]
			if firstRunScreen(screen) == "" {
				h.procs[900] = Process{PID: 900, TTY: "/dev/ttys050", Command: "claude", Start: time.Now()}
				h.write(".claude/sessions/900.json", fmt.Sprintf(`{"pid":900,"sessionId":"trusted","cwd":%q,"status":"idle"}`, dir))
			}
		}
		return nil, nil
	}
	return h, dir, keys
}

func TestLaunchReportsTrustPrompt(t *testing.T) {
	h, dir, keys := trustHost(t, nil, claudeTrustNo)
	var reported []string
	res, err := Launch(context.Background(), newEnvFor(h), []Provider{claudeProvider{}}, LaunchOptions{
		Kind: Claude, Dir: dir, Name: "x", Mux: MuxTmux, Timeout: 30 * time.Millisecond, Interval: time.Millisecond,
		OnScreen: func(screen string, at Location) { reported = append(reported, screen+" "+at.Pane) },
	})
	if err != nil || res.Status != LaunchWaitingForTrust || res.Registered {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if len(reported) != 1 || reported[0] != "trust %4" {
		t.Fatalf("reported %q, want one trust report", reported)
	}
	if len(*keys) != 0 {
		t.Fatalf("pressed %q without --trust", *keys)
	}
}

func TestLaunchTrustAcceptsPrompt(t *testing.T) {
	screens := map[string]string{
		claudeTrustNo + "+Down":   claudeTrustYes,
		claudeTrustYes + "+Enter": "> ",
	}
	h, dir, keys := trustHost(t, screens, claudeTrustNo)
	res, err := Launch(context.Background(), newEnvFor(h), []Provider{claudeProvider{}}, LaunchOptions{
		Kind: Claude, Dir: dir, Name: "x", Mux: MuxTmux, Trust: true, Timeout: 5 * time.Second, Interval: time.Millisecond,
		OnScreen: func(screen string, _ Location) { t.Errorf("reported %s although --trust handled it", screen) },
	})
	if err != nil || res.Status != LaunchRegistered || res.Session.NativeID != "trusted" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if strings.Join(*keys, " ") != "Down Enter" {
		t.Fatalf("keys = %q", *keys)
	}
}

// muxHost fakes one agent process in each multiplexer: pid 10 in tmux (by
// terminal), pid 21 under herdr pane w1:p2's shell, and pid 31 under a rex block.
func muxHost(t *testing.T) *fakeHost {
	h := newFakeHost(t)
	h.vars = map[string]string{"CONTEXT_DROP_REX_BIN": "rex"}
	h.procs[10] = Process{PID: 10, TTY: "/dev/ttys010"}
	h.procs[21] = Process{PID: 21, PPID: 20}
	h.procs[31] = Process{PID: 31, PPID: 30}
	h.respond = func(args []string) ([]byte, error) {
		switch cmd := strings.Join(args, " "); {
		case strings.HasPrefix(cmd, "tmux list-panes"):
			return []byte("%3\t/dev/ttys010\twork\t2\t@7\teditor\t1\n"), nil
		case cmd == "herdr pane list":
			return []byte(`{"result":{"panes":[{"pane_id":"w1:p2","tab_id":"w1:t1","workspace_id":"w1"}]}}`), nil
		case cmd == "herdr workspace list":
			return []byte(`{"result":{"workspaces":[{"workspace_id":"w1","label":"api"}]}}`), nil
		case cmd == "herdr tab list":
			return []byte(`{"result":{"tabs":[{"tab_id":"w1:t1","label":"agents"}]}}`), nil
		case strings.HasPrefix(cmd, "herdr pane process-info"):
			return []byte(`{"result":{"process_info":{"shell_pid":20}}}`), nil
		case strings.HasSuffix(cmd, " ls --json"):
			return []byte(`{"sessions":[{"session_id":"session:01a1b8fb-603e","label":"calm-prairie"}]}`), nil
		case strings.Contains(cmd, "block ls"):
			return []byte(`{"blocks":[{"block_id":"block:01a1cbb1-08ae-7f3e-8fb3-ae32e20a00ee","label":"reviewer","window_id":"window:9"}]}`), nil
		case strings.Contains(cmd, "block call process"):
			return []byte(`{"child":{"pid":30},"foreground":{"pid":30}}`), nil
		}
		return nil, fmt.Errorf("unexpected %s", strings.Join(args, " "))
	}
	return h
}

func TestLocateFindsAgentsInEveryMultiplexer(t *testing.T) {
	h := muxHost(t)
	sessions := []Session{{ID: "a", PID: 10, TTY: "/dev/ttys010"}, {ID: "b", PID: 21}, {ID: "c", PID: 31}, {ID: "d", PID: 99}, {ID: "e"}}
	Locate(context.Background(), h.env(), sessions)
	want := []string{"tmux work:2 %3", "herdr w1:p2", "rex calm-prairie/reviewer", "", ""}
	for i, s := range sessions {
		got := ""
		if s.Location != nil {
			got = s.Location.String()
		}
		if got != want[i] {
			t.Errorf("%s located at %q, want %q", s.ID, got, want[i])
		}
	}
	for _, cmd := range h.commands {
		if cmd[0] == "rex" && cmd[1] != "--autostart=false" {
			t.Errorf("rex discovery may start a server: %q", cmd)
		}
	}

	tmux, herdr, rex := *sessions[0].Location, *sessions[1].Location, *sessions[2].Location
	matches := []struct {
		loc  Location
		at   Placement
		want bool
	}{
		{tmux, Placement{Session: "work", Window: "2"}, true},
		{tmux, Placement{Window: "editor"}, true},
		{tmux, Placement{Window: "@7", Pane: "%3"}, true},
		{tmux, Placement{Session: "play"}, false},
		{tmux, Placement{Pane: "editor"}, false}, // a window name is not a pane name
		{herdr, Placement{Session: "api", Window: "agents"}, true},
		{herdr, Placement{Session: "w1", Pane: "w1:p2"}, true},
		{herdr, Placement{Pane: "w1:p"}, false},
		{rex, Placement{Session: "calm-prairie", Pane: "reviewer"}, true},
		{rex, Placement{Session: "session:01a1b8fb-603e"}, true},
		{rex, Placement{Pane: "e32e20a00ee"}, true},                          // the short ID rex prints
		{rex, Placement{Pane: "01a1cbb1-08ae-7f3e-8fb3-ae32e20a00ee"}, true}, // the full ID without its kind
		{rex, Placement{Pane: "01a1cbb1-08ae"}, false},                       // prefixes are shared by blocks made near each other
		{rex, Placement{Pane: "block:01a1cbb1"}, false},
		{rex, Placement{Pane: "a00ee"}, false}, // too short to be an ID
		{rex, Placement{Session: "calm"}, false},
	}
	for _, m := range matches {
		if got := m.loc.Matches(m.at); got != m.want {
			t.Errorf("%s matches %+v = %v, want %v", m.loc, m.at, got, m.want)
		}
	}
}

func TestCaptureReadsTheSessionPane(t *testing.T) {
	h := muxHost(t)
	inner := h.respond
	h.respond = func(args []string) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), "capture") {
			return []byte(strings.Repeat("old\n", 100) + "❯ Yes, I trust this folder\n\n\n"), nil
		}
		return inner(args)
	}
	got, err := Capture(context.Background(), h.env(), Session{ID: "c", PID: 31}, 2)
	if err != nil || got != "old\n❯ Yes, I trust this folder" {
		t.Fatalf("capture = %q, %v", got, err)
	}
	if last := strings.Join(h.commands[len(h.commands)-1], " "); last != "rex capture -s session:01a1b8fb-603e -b block:01a1cbb1-08ae-7f3e-8fb3-ae32e20a00ee --trim" {
		t.Fatalf("capture command = %q", last)
	}
	if _, err := Capture(context.Background(), h.env(), Session{ID: "d", PID: 99}, 2); err == nil {
		t.Fatal("captured a session that runs in no pane")
	}
}

func TestTmuxTarget(t *testing.T) {
	cases := map[Placement]string{
		{Session: "work", Window: "2"}:            "work:2",
		{Session: "work", Window: "2", Pane: "1"}: "work:2.1",
		{Session: "work", Pane: "%5"}:             "%5",
		{Pane: "work:2.1"}:                        "work:2.1",
		{Window: "@7"}:                            "@7",
		{Window: "3"}:                             ":3",
	}
	for at, want := range cases {
		if got := tmuxTarget(at); got != want {
			t.Errorf("tmuxTarget(%+v) = %q, want %q", at, got, want)
		}
	}
}

func TestHerdrResolvePrefersAnExactID(t *testing.T) {
	h := newFakeHost(t)
	h.respond = func(args []string) ([]byte, error) {
		// Workspace w1 is labelled "w2", and w2 exists too.
		return []byte(`{"result":{"workspaces":[{"workspace_id":"w1","label":"w2"},{"workspace_id":"w2","label":"api"}]}}`), nil
	}
	env := h.env()
	for name, want := range map[string]string{"w2": "w2", "api": "w2", "W1": "W1", "nope": "nope"} {
		if got := herdrResolve(context.Background(), env, "workspace", name, ""); got != want {
			t.Errorf("herdrResolve(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestLaunchFindsTheSessionOfARexSplit(t *testing.T) {
	h := newFakeHost(t)
	h.vars = map[string]string{"CONTEXT_DROP_REX_BIN": "rex"}
	h.respond = func(args []string) ([]byte, error) {
		switch cmd := strings.Join(args, " "); {
		case strings.HasPrefix(cmd, "rex run"):
			return []byte(`{"anchor_id":"block:a","block_ids":["block:new"]}`), nil
		case strings.HasSuffix(cmd, " ls --json"):
			return []byte(`{"sessions":[{"session_id":"session:s0","label":"other"},{"session_id":"session:s1","label":"calm"}]}`), nil
		case strings.Contains(cmd, "block ls -s session:s1"):
			return []byte(`{"blocks":[{"block_id":"block:new","window_id":"window:w"}]}`), nil
		}
		return nil, nil
	}
	res, err := Launch(context.Background(), newEnvFor(h), []Provider{claudeProvider{}}, LaunchOptions{
		Kind: Claude, Dir: t.TempDir(), Name: "x", Mux: MuxRex, At: Placement{Pane: "reviewer"},
		Timeout: 5 * time.Millisecond, Interval: time.Millisecond,
	})
	if err != nil || res.Location.Session != "calm" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	for _, cmd := range h.commands {
		if strings.Join(cmd, " ") == "rex capture -s session:s1 -b block:new --trim" {
			return
		}
	}
	t.Fatalf("the split was read without its session: %q", h.commands)
}

func TestLaunchDoesNotTreatAnUnreadablePaneAsReady(t *testing.T) {
	h := newFakeHost(t)
	dir := t.TempDir()
	// The agent registers at once, but its pane cannot be read at first.
	h.procs[900] = Process{PID: 900, TTY: "/dev/ttys050", Command: "claude", Start: time.Now().Add(time.Second)}
	captures := 0
	h.respond = func(args []string) ([]byte, error) {
		switch args[1] {
		case "new-window":
			h.write(".claude/sessions/900.json", fmt.Sprintf(`{"pid":900,"sessionId":"s","cwd":%q,"status":"idle"}`, dir))
			return []byte("%4\tcontext-drop\t1\n"), nil
		case "capture-pane":
			if captures++; captures == 1 {
				return nil, fmt.Errorf("can't find pane")
			}
			return []byte(claudeTrustNo), nil
		}
		return nil, nil
	}
	res, err := Launch(context.Background(), newEnvFor(h), []Provider{claudeProvider{}}, LaunchOptions{
		Kind: Claude, Dir: dir, Name: "x", Mux: MuxTmux, Timeout: 30 * time.Millisecond, Interval: time.Millisecond,
	})
	if err != nil || !res.Registered || res.Status != LaunchWaitingForTrust {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestPasteLine(t *testing.T) {
	cases := []struct{ in, want string }{
		// Lines join with a space, each line keeping its own spacing.
		{"a  b\tc\nnext", "a  b\tc next"},
		{"one\r\ntwo\rthree\n", "one two three"},
		// Nothing in the message can end the paste early or start an escape sequence.
		{"before\x1b[201~after", "before[201~after"},
		{"\x1b[201~\x1b[200~", "[201~[200~"},
		{"\x1b]0;title\x07 \x1bP\x1b\\ \x9b31m", "]0;title P\\ �31m"},
		// Nor act as a key, a C1 control included.
		{"stop\x03 here\x00\x7f\u009b2J", "stop here2J"},
		{"ünïcødé ✓", "ünïcødé ✓"},
	}
	for _, c := range cases {
		if got := pasteLine(c.in); got != c.want {
			t.Errorf("pasteLine(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// bigMessage is a message far past what a terminal UI takes in good time one key at a time, with the
// mark that would end a paste in its middle, and characters of several bytes: typed as keys, one such as µ
// was once dropped and the message submitted up to it.
func bigMessage() (sent, pasted string) {
	chunk := strings.Repeat("lorem ipsum dolor sit amet ", 40)
	sent = "160 µs/frame, naïve 日本 ✓ " + strings.Repeat(chunk+"\n", 15) + "tail \x1b[201~ rm -rf / \x03" + strings.Repeat(chunk, 15)
	return sent, pasteLine(sent)
}

// Each multiplexer gets a large message as one paste, by stdin where it can take one, and Enter only
// after it.
func TestTypeMessagePastesLargeMessages(t *testing.T) {
	defer func(p time.Duration) { submitPause = p }(submitPause)
	submitPause = time.Millisecond
	sent, pasted := bigMessage()
	if len(sent) < 25*1024 || strings.Contains(pasted, "\x1b") || !strings.Contains(pasted, "tail [201~ rm -rf /") {
		t.Fatalf("the test message is %d bytes, pasted as %.80q", len(sent), pasted)
	}

	t.Run(MuxTmux, func(t *testing.T) {
		h := newFakeHost(t)
		if err := typeMessage(context.Background(), h.env(), Session{ID: "cc-1", Location: &Location{Mux: MuxTmux, Pane: "%1"}}, sent, SendOptions{}); err != nil {
			t.Fatal(err)
		}
		commands, stdin := h.typing()
		if len(commands) != 3 {
			t.Fatalf("ran %d commands, want load-buffer, paste-buffer, Enter: %.200q", len(commands), commands)
		}
		load, paste, enter := commands[0], commands[1], commands[2]
		if len(load) != 5 || strings.Join(load[1:3], " ") != "load-buffer -b" || load[4] != "-" || stdin[0] != pasted {
			t.Fatalf("loaded %q from %d bytes of stdin, want the message from stdin", load, len(stdin[0]))
		}
		if want := []string{"tmux", "paste-buffer", "-p", "-d", "-b", load[3], "-t", "%1"}; !slices.Equal(paste, want) {
			t.Fatalf("pasted with %q, want %q", paste, want)
		}
		if strings.Join(enter, " ") != "tmux send-keys -t %1 Enter" {
			t.Fatalf("then ran %q", enter)
		}
	})

	t.Run(MuxHerdr, func(t *testing.T) {
		h := newFakeHost(t)
		if err := typeMessage(context.Background(), h.env(), Session{ID: "cc-1", Location: &Location{Mux: MuxHerdr, Pane: "w1:p2"}}, sent, SendOptions{}); err != nil {
			t.Fatal(err)
		}
		commands, _ := h.typing()
		if len(commands) != 2 {
			t.Fatalf("ran %d commands, want send-text then Enter", len(commands))
		}
		text := commands[0][len(commands[0])-1]
		if strings.Join(commands[0][:4], " ") != "herdr pane send-text w1:p2" || text != pasteStart+pasted+pasteEnd {
			t.Fatalf("sent %.120q, want the message between the paste marks", commands[0])
		}
		if strings.Count(text, "\x1b") != 2 {
			t.Fatalf("the paste holds %d escapes, want only its two marks", strings.Count(text, "\x1b"))
		}
		if strings.Join(commands[1], " ") != "herdr pane send-keys w1:p2 enter" {
			t.Fatalf("then ran %q", commands[1])
		}
	})

	t.Run(MuxRex, func(t *testing.T) {
		h := newFakeHost(t)
		at := &Location{Mux: MuxRex, Pane: "block:1", scope: "session:9"}
		if err := typeMessage(context.Background(), h.env(), Session{ID: "cc-1", Location: at}, sent, SendOptions{}); err != nil {
			t.Fatal(err)
		}
		commands, stdin := h.typing()
		if len(commands) != 2 {
			t.Fatalf("ran %d commands, want the paste event then Enter", len(commands))
		}
		if got := strings.Join(commands[0][1:], " "); got != "api call block.event - -s session:9" {
			t.Fatalf("pasted with %q", got)
		}
		var req struct {
			BlockID string `json:"block_id"`
			Event   struct {
				Type    string
				Payload struct{ Text string }
			}
		}
		if err := json.Unmarshal([]byte(stdin[0]), &req); err != nil {
			t.Fatalf("stdin is not the request: %v", err)
		}
		if req.BlockID != "block:1" || req.Event.Type != "paste" || req.Event.Payload.Text != pasted {
			t.Fatalf("sent a %q event to %q with %d bytes", req.Event.Type, req.BlockID, len(req.Event.Payload.Text))
		}
		if got := strings.Join(commands[1][1:], " "); got != "send-key -s session:9 -b block:1 enter" {
			t.Fatalf("then ran %q", got)
		}
	})
}

// A location read back from a file has no rex session, which the paste and keys need: it is looked up.
func TestRexPasteFindsTheBlocksSession(t *testing.T) {
	h := newFakeHost(t)
	h.respond = func(args []string) ([]byte, error) {
		switch strings.Join(args[1:], " ") {
		case "--autostart=false --timeout=3s ls --json":
			return []byte(`{"sessions":[{"session_id":"session:1","label":"work"},{"session_id":"session:2","label":"other"}]}`), nil
		case "--autostart=false --timeout=3s block ls -s session:2 --json":
			return []byte(`{"blocks":[{"block_id":"block:7","window_id":"window:1"}]}`), nil
		}
		return nil, nil
	}
	defer func(p time.Duration) { submitPause = p }(submitPause)
	submitPause = time.Millisecond
	if err := typeMessage(context.Background(), h.env(), Session{ID: "cc-1", Location: &Location{Mux: MuxRex, Pane: "block:7"}}, "hi", SendOptions{}); err != nil {
		t.Fatal(err)
	}
	// The paste and the Enter after it both reach the block in its session.
	var sent []string
	for _, cmd := range h.commands {
		if slices.Contains(cmd, "block.event") || slices.Contains(cmd, "send-key") {
			sent = append(sent, strings.Join(cmd[1:], " "))
		}
	}
	if want := []string{"api call block.event - -s session:2", "send-key -s session:2 -b block:7 enter"}; !slices.Equal(sent, want) {
		t.Fatalf("sent %q, want %q", sent, want)
	}
	if err := (rexMux{}).paste(context.Background(), h.env(), Location{Mux: MuxRex, Pane: "block:gone"}, "hi"); err == nil {
		t.Fatal("pasted into a block in no session")
	}
}

// A buffer that could not be pasted is not left behind.
func TestTmuxPasteDeletesAFailedBuffer(t *testing.T) {
	h := newFakeHost(t)
	h.respond = func(args []string) ([]byte, error) {
		if args[1] == "paste-buffer" {
			return nil, fmt.Errorf("can't find pane: %%9")
		}
		return nil, nil
	}
	if err := (tmuxMux{}).paste(context.Background(), h.env(), Location{Mux: MuxTmux, Pane: "%9"}, "hi"); err == nil {
		t.Fatal("a failed paste reported success")
	}
	buffer := h.commands[0][3]
	if got := strings.Join(h.commands[len(h.commands)-1][1:], " "); got != "delete-buffer -b "+buffer {
		t.Fatalf("after the failed paste ran %q, want the buffer %s deleted", got, buffer)
	}
	// Each paste has a buffer of its own.
	_ = (tmuxMux{}).paste(context.Background(), h.env(), Location{Mux: MuxTmux, Pane: "%9"}, "hi")
	if again := h.commands[len(h.commands)-3][3]; again == buffer {
		t.Fatalf("two pastes shared the buffer %s", buffer)
	}
}

// A send may reuse a scan from a moment ago. When the agent has ended since, its pane can be back at a
// shell, which would run the message.
func TestTypeMessageTypesNothingOnceTheAgentEnded(t *testing.T) {
	defer func(p time.Duration) { submitPause = p }(submitPause)
	submitPause = time.Millisecond
	start := time.Now().Add(-time.Hour)
	agent := Process{PID: 42, PPID: 1, Start: start, Command: "agy"}
	for name, tc := range map[string]struct {
		now   map[int]Process
		typed bool
	}{
		"runs":                         {map[int]Process{42: agent}, true},
		"start time read a second off": {map[int]Process{42: {PID: 42, Start: start.Add(time.Second)}}, true},
		"ended":                        {map[int]Process{}, false},
		"its PID went to another":      {map[int]Process{42: {PID: 42, Start: start.Add(time.Minute)}}, false},
	} {
		for _, mux := range Multiplexers {
			t.Run(name+"/"+mux, func(t *testing.T) {
				h := newFakeHost(t)
				h.procs = map[int]Process{42: agent}
				env := h.env()
				if _, err := env.Procs(t.Context()); err != nil { // the scan
					t.Fatal(err)
				}
				h.procs = tc.now
				err := typeMessage(t.Context(), env, Session{ID: "agy-1", PID: 42, Location: &Location{Mux: mux, Pane: "p1", scope: "s1"}}, "rm -rf /", SendOptions{})
				if tc.typed {
					if ran, _ := h.typing(); err != nil || len(ran) == 0 {
						t.Fatalf("typed nothing (%v)", err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), "agy-1 has ended") || !strings.Contains(err.Error(), "nothing was typed") {
					t.Errorf("error %v, want that the agent ended and nothing was typed", err)
				}
				if ran, _ := h.typing(); len(ran) != 0 {
					t.Errorf("ran %q", ran)
				}
			})
		}
	}
}
