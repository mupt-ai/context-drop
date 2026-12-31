package agents

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// launchHost fakes a multiplexer whose launch command starts a Claude Code
// process (pid 900) that registers in ~/.claude/sessions.
func launchHost(t *testing.T, mux string, create func(args []string) []byte) (*fakeHost, string) {
	t.Helper()
	h := newFakeHost(t)
	h.vars = map[string]string{"CONTEXT_DROP_REX_BIN": "rex"}
	dir := t.TempDir()
	h.respond = func(args []string) ([]byte, error) {
		if out := create(args); out != nil {
			h.procs[900] = Process{PID: 900, TTY: "/dev/ttys050", Command: "claude", Start: time.Now()}
			h.write(".claude/sessions/900.json", fmt.Sprintf(`{"pid":900,"sessionId":"launched","cwd":%q,"status":"idle"}`, dir))
			return out, nil
		}
		if args[0] == "tmux" && len(args) > 1 && args[1] == "new-window" {
			return nil, fmt.Errorf("can't find session: context-drop")
		}
		return nil, nil
	}
	return h, dir
}

func newEnvFor(h *fakeHost) func() (*Env, error) { return func() (*Env, error) { return h.env(), nil } }

func TestLaunchInEachMultiplexer(t *testing.T) {
	cases := []struct {
		mux       string
		create    func(args []string) []byte
		wantPane  string
		wantCmd   string // the command that carries the agent
		wantShell bool   // herdr runs the agent through the pane's shell
	}{
		{
			mux:      agentapi.MuxTmux,
			create:   func(a []string) []byte { return when(a[0] == "tmux" && a[1] == "new-session", "%7\n") },
			wantPane: "%7",
			wantCmd:  "tmux new-session -d -s context-drop -n claude-x -c DIR -P -F #{pane_id}\t#{session_name}\t#{window_index} -- dari claude --model opus",
		},
		{
			mux: agentapi.MuxHerdr,
			create: func(a []string) []byte {
				return when(a[0] == "herdr" && a[1] == "tab", `{"result":{"root_pane":{"pane_id":"w1:p9"}}}`)
			},
			wantPane:  "w1:p9",
			wantCmd:   "herdr pane run w1:p9 exec dari claude --model opus",
			wantShell: true,
		},
		{
			// herdr with no workspace has no tab to give: the agent gets a workspace called context-drop.
			mux: agentapi.MuxHerdr,
			create: func(a []string) []byte {
				switch strings.Join(a[:3], " ") {
				case "herdr workspace list":
					return []byte(`{"result":{"workspaces":[]}}`)
				case "herdr workspace create":
					return []byte(`{"result":{"root_pane":{"pane_id":"w1:p1","tab_id":"w1:t1","workspace_id":"w1"}}}`)
				}
				return nil
			},
			wantPane:  "w1:p1",
			wantCmd:   "herdr workspace create --cwd DIR --label context-drop",
			wantShell: true,
		},
		{
			// Like tmux, rex with no session for the agent gets one called context-drop.
			mux: agentapi.MuxRex,
			create: func(a []string) []byte {
				if a[0] != "rex" {
					return nil
				}
				if a[len(a)-2] == "ls" {
					return []byte(`{"sessions":[]}`)
				}
				return when(a[1] == "new", `{"session_id":"session:s","initial_windows":[{"window_id":"window:w","block_ids":["block:abc"]}]}`)
			},
			wantPane: "block:abc",
			wantCmd:  "rex new context-drop --cwd DIR --window claude-x --json -- dari claude --model opus",
		},
	}
	for _, c := range cases {
		t.Run(c.mux, func(t *testing.T) {
			h, dir := launchHost(t, c.mux, c.create)
			res, err := Launch(context.Background(), newEnvFor(h), []Provider{claudeProvider{}}, LaunchOptions{
				Kind: agentapi.Claude, Dir: dir, Name: "claude-x", Mux: c.mux, Command: "dari {agent}", Args: []string{"--model", "opus"},
				Timeout: 5 * time.Second, Interval: time.Millisecond,
			})
			if err != nil {
				t.Fatal(err)
			}
			if !res.Registered || res.Session.ID != agentapi.MakeID(agentapi.Claude, "launched") || res.Pane != c.wantPane || res.Mux != c.mux {
				t.Fatalf("result = %+v", res)
			}
			want := strings.ReplaceAll(c.wantCmd, "DIR", dir)
			var found bool
			for _, cmd := range h.commands {
				if strings.Join(cmd, " ") == want {
					found = true
				}
			}
			if !found {
				t.Fatalf("missing %q in %q", want, h.commands)
			}
		})
	}
}

func when(cond bool, out string) []byte {
	if cond {
		return []byte(out)
	}
	return nil
}

func TestLaunchReportsUnregisteredAgentAfterTimeout(t *testing.T) {
	h := newFakeHost(t)
	h.respond = func(args []string) ([]byte, error) { return []byte("%3\n"), nil }
	res, err := Launch(context.Background(), newEnvFor(h), []Provider{claudeProvider{}}, LaunchOptions{
		Kind: agentapi.Claude, Dir: t.TempDir(), Name: "x", Mux: agentapi.MuxTmux, Timeout: 20 * time.Millisecond, Interval: time.Millisecond,
	})
	if err != nil || res.Registered || res.Pane != "%3" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestAgentArgv(t *testing.T) {
	const replyTo = "agent-ops"
	remote := SenderLine(SendOptions{ReplyTo: replyTo}) + "\n\nfix it"
	env := newFakeHost(t).env()
	cases := []struct {
		opts LaunchOptions
		want string
	}{
		{LaunchOptions{Kind: agentapi.Codex}, "codex"},
		{LaunchOptions{Kind: agentapi.Pi, Command: "dari {agent}"}, "dari|pi"},
		{LaunchOptions{Kind: agentapi.Claude, Command: `env FOO='a b' claude`, Args: []string{"--x"}}, "env|FOO=a b|claude|--x"},
		{LaunchOptions{Kind: agentapi.OpenCode, Prompt: "fix it"}, "opencode|--prompt|fix it"},
		// Codex makes its session from its first message too, and takes that as its last argument.
		{LaunchOptions{Kind: agentapi.Codex, Prompt: "fix it"}, "codex|--|fix it"},
		{LaunchOptions{Kind: agentapi.Codex, Prompt: "fix it", ReplyTo: replyTo}, "codex|--|" + remote},
		{LaunchOptions{Kind: agentapi.Codex, Launcher: agentapi.Dari, LauncherArgs: []string{"--local"}, Prompt: "fix it", ReplyTo: replyTo}, "dari|codex|--local|--|" + remote},
		{LaunchOptions{Kind: agentapi.Codex, Args: []string{"resume", "--last"}, Prompt: "fix it", ReplyTo: replyTo}, "codex|resume|--last"},
		{LaunchOptions{Kind: agentapi.Codex, Args: []string{"--model", "fast"}, Prompt: "fix it"}, "codex|--model|fast|--|fix it"},
		// A prompt that is one of Codex's own words, or looks like a flag, is still the prompt.
		{LaunchOptions{Kind: agentapi.Codex, Prompt: "help"}, "codex|--|help"},
		{LaunchOptions{Kind: agentapi.Codex, Prompt: "--version"}, "codex|--|--version"},
		// A Codex command of its own reads a trailing word as its own argument, so the prompt is sent later.
		{LaunchOptions{Kind: agentapi.Codex, Args: []string{"resume", "--last"}, Prompt: "fix it"}, "codex|resume|--last"},
		// Antigravity starts a conversation from its first message too, and takes it as --prompt-interactive,
		// except for a command of its own or a flag that runs one prompt and exits.
		{LaunchOptions{Kind: agentapi.Antigravity, Prompt: "fix it"}, "agy|--prompt-interactive|fix it"},
		{LaunchOptions{Kind: agentapi.Antigravity, Args: []string{"--model", "fast"}, Prompt: "fix it"}, "agy|--model|fast|--prompt-interactive|fix it"},
		{LaunchOptions{Kind: agentapi.Antigravity, Args: []string{"conversations", "list"}, Prompt: "fix it"}, "agy|conversations|list"},
		{LaunchOptions{Kind: agentapi.Antigravity, Args: []string{"--print=yes"}, Prompt: "fix it"}, "agy|--print=yes"},
		// Claude Code makes its session as it starts, so the prompt is sent to it.
		{LaunchOptions{Kind: agentapi.Claude, Prompt: "fix it"}, "claude"},
		// A launcher comes first, then the kind, then its own flags (Dari reads --local only straight after
		// the kind), then the agent's arguments. Every word stays one argument, as written: a space, a quote,
		// a $, or a ; in one is never split, expanded, or run.
		{LaunchOptions{Kind: agentapi.Pi, Launcher: agentapi.Dari, LauncherArgs: []string{"--local"}}, "dari|pi|--local"},
		{LaunchOptions{Kind: agentapi.Pi, Launcher: agentapi.Dari, LauncherArgs: []string{"--private", "inkling-2-mini"}, Args: []string{"--name", `it's "$HOME"; rm -rf ~`}},
			`dari|pi|--private|inkling-2-mini|--name|it's "$HOME"; rm -rf ~`},
		{LaunchOptions{Kind: agentapi.Codex, Launcher: agentapi.Dari, LauncherArgs: []string{"--local"}, Prompt: "fix it"}, "dari|codex|--local|--|fix it"},
		{LaunchOptions{Kind: agentapi.Claude, Launcher: agentapi.Dari}, "dari|claude"},
		// The launcher passes its words past its own flags on to the agent, so they say whether the prompt
		// goes on the command line as much as the agent's own arguments do.
		{LaunchOptions{Kind: agentapi.Codex, Launcher: agentapi.Dari, LauncherArgs: []string{"resume", "--last"}, Prompt: "fix it"}, "dari|codex|resume|--last"},
		{LaunchOptions{Kind: agentapi.Codex, Launcher: agentapi.Dari, LauncherArgs: []string{"--local", "inkling-2-mini", "resume"}, Prompt: "fix it"}, "dari|codex|--local|inkling-2-mini|resume"},
		{LaunchOptions{Kind: agentapi.Antigravity, Launcher: agentapi.Dari, LauncherArgs: []string{"-p"}, Prompt: "fix it"}, "dari|agy|-p"},
	}
	for _, c := range cases {
		argv, err := agentArgv(env, c.opts)
		if err != nil || strings.Join(argv, "|") != c.want {
			t.Errorf("agentArgv(%+v) = %q, %v; want %q", c.opts, argv, err, c.want)
		}
	}
	if _, err := agentArgv(env, LaunchOptions{Kind: "hermes"}); err == nil {
		t.Error("unsupported agent accepted")
	}
	if _, err := agentArgv(env, LaunchOptions{Kind: agentapi.Claude, Command: `claude "open`}); err == nil {
		t.Error("unterminated quote accepted")
	}
	for _, bad := range []LaunchOptions{
		{Kind: agentapi.Pi, Launcher: agentapi.Dari, Command: "dari {agent}"},
		{Kind: agentapi.Pi, Launcher: "sh", LauncherArgs: []string{"-c", "pi"}},
		{Kind: agentapi.Pi, LauncherArgs: []string{"--local"}},
	} {
		if argv, err := agentArgv(env, bad); err == nil {
			t.Errorf("agentArgv(%+v) = %q, want it refused", bad, argv)
		}
	}
	if got := ShellJoin([]string{"dari", "claude", "--name", "it's here"}); got != `dari claude --name 'it'\''s here'` {
		t.Errorf("ShellJoin = %s", got)
	}
}

func TestPiInRexBlockIsTypedIntoThroughItsWrapper(t *testing.T) {
	h := newFakeHost(t)
	h.vars = map[string]string{"CONTEXT_DROP_REX_BIN": "rex"}
	// `dari pi` (pid 60) is the rex block's foreground process and pi (pid 61) is its child.
	h.procs[60] = Process{PID: 60, PPID: 50, Command: "dari pi"}
	h.procs[61] = Process{PID: 61, PPID: 60, TTY: "/dev/ttys070", Command: "pi", Start: time.Now().Add(-time.Minute)}
	h.cwds[61] = "/work/r"
	h.write(".pi/agent/sessions/--work-r--/s.jsonl", jsonl(map[string]any{"type": "session", "id": "rex-pi"}))
	h.respond = func(args []string) ([]byte, error) {
		switch cmd := strings.Join(args, " "); {
		case args[0] == "tmux" || args[0] == "herdr":
			return nil, fmt.Errorf("not running")
		case strings.HasSuffix(cmd, " ls --json"):
			return []byte(`{"sessions":[{"session_id":"session:s1","label":"calm"}]}`), nil
		case strings.Contains(cmd, " block ls -s session:s1"):
			return []byte(`{"blocks":[{"block_id":"block:one"},{"block_id":"block:two","label":"pi"}]}`), nil
		case strings.HasSuffix(cmd, "block call process -s session:s1 -b block:two"):
			return []byte(`{"child":{"pid":50},"foreground":{"pid":60}}`), nil
		case strings.Contains(cmd, "block call process"):
			return []byte(`{"child":{"pid":10},"foreground":{"pid":11}}`), nil
		}
		return nil, nil
	}
	env := h.env()
	idx := Discover(context.Background(), env, []Provider{piProvider{}})
	if len(idx.Sessions) != 1 || idx.Sessions[0].Delivery != "rex pane block:two" {
		t.Fatalf("sessions = %+v", idx.Sessions)
	}
	if _, _, err := Send(context.Background(), env, Providers(), idx, idx.Sessions[0], "go", SendOptions{}); err != nil {
		t.Fatal(err)
	}
	n := len(h.commands)
	// Blocks outside the caller's session are only found with -s.
	if got := strings.Join(h.commands[n-2], " "); got != "rex api call block.event - -s session:s1" || !strings.Contains(h.stdin[n-2], `"block_id":"block:two"`) {
		t.Fatalf("send = %q with %s", got, h.stdin[n-2])
	}
	if got := strings.Join(h.commands[n-1], " "); got != "rex send-key -s session:s1 -b block:two enter" {
		t.Fatalf("key = %q", got)
	}
}

func TestPickLaunchedNeverClaimsAnOlderSession(t *testing.T) {
	env := newFakeHost(t).env()
	launched := time.Now()
	old := Session{ID: "oc-old", NativeID: "old", StartedAt: launched.Add(-time.Hour)}
	newer := Session{ID: "oc-new", NativeID: "new", StartedAt: launched.Add(time.Second)}
	undated := Session{ID: "cx-undated", NativeID: "u"}
	undated2 := Session{ID: "cx-undated2", NativeID: "u2"}
	cases := []struct {
		name  string
		fresh []Session
		want  string // "" means nothing is claimed yet
	}{
		{"an older session that became visible is not the launch", []Session{old}, ""},
		{"a session started after the launch is", []Session{old, newer}, "oc-new"},
		{"one session without a start time is accepted", []Session{undated}, "cx-undated"},
		{"several without start times wait for more evidence", []Session{undated, undated2}, ""},
	}
	for _, c := range cases {
		got, ok := pickLaunched(context.Background(), env, tmuxMux{}, c.fresh, Location{Mux: agentapi.MuxTmux, Pane: "%1"}, launched)
		if (c.want == "") == ok || (ok && got.ID != c.want) {
			t.Errorf("%s: got %q ok=%v, want %q", c.name, got.ID, ok, c.want)
		}
	}
}

func TestSettleWaitsForPiSessionFileID(t *testing.T) {
	polls := 0
	start := Session{ID: agentapi.MakeID(agentapi.Pi, "pid-77-100"), Agent: agentapi.Pi, NativeID: "pid-77-100", PID: 77, StartedAt: time.Unix(100, 0)}
	got := Settle(context.Background(), func() (*Env, error) { return &Env{}, nil }, []Provider{renamingProvider{&polls}}, start, 5*time.Second, time.Millisecond)
	if got.NativeID != "file-session" {
		t.Fatalf("settled = %+v", got)
	}
	// Sessions whose ID never changes are returned as is, without polling.
	claude := Session{ID: "cc-1", Agent: agentapi.Claude, NativeID: "abc"}
	if got := Settle(context.Background(), func() (*Env, error) { t.Fatal("polled"); return nil, nil }, nil, claude, time.Second, 0); got.ID != "cc-1" {
		t.Fatalf("claude = %+v", got)
	}
}

func TestLaunchKeepsStartupErrorAfterPaneExits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHost(t)
		const interval = time.Second
		var opened time.Time
		closedReads := 0
		h.respond = func(args []string) ([]byte, error) {
			switch args[1] {
			case "new-window":
				opened = time.Now()
				return []byte("%5"), nil
			case "capture-pane":
				if time.Since(opened) < interval {
					return []byte("unsupported model"), nil
				}
				closedReads++
				return nil, fmt.Errorf("pane %%5 closed")
			}
			return nil, nil
		}
		res, err := Launch(t.Context(), newEnvFor(h), []Provider{claudeProvider{}}, LaunchOptions{
			Kind: agentapi.Claude, Mux: agentapi.MuxTmux, Dir: t.TempDir(), Name: "Test", Timeout: 2 * interval, Interval: interval,
		})
		if err != nil || closedReads == 0 || res.Status != agentapi.LaunchNotRegistered || res.Screen != "unsupported model" {
			t.Fatalf("reads after exit=%d res=%+v err=%v", closedReads, res, err)
		}
	})
}

// An agent updating itself is briefly missing from the PATH (npm moves the old `claude` aside while it
// downloads the new one). A start then waits for it to be back rather than opening a pane that says
// `command not found`, and starts a command that never comes back anyway once it has waited.
func TestLaunchWaitsForAnAgentBeingReinstalled(t *testing.T) {
	for _, c := range []struct {
		name     string
		back     time.Duration // when `claude` is on the PATH again; 0 is never
		wantOpen time.Duration
	}{
		{"back in 20s", 20 * time.Second, 20 * time.Second},
		{"never back", 0, commandWait},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newFakeHost(t)
				start := time.Now()
				var opened time.Duration
				h.respond = func(args []string) ([]byte, error) {
					if args[1] == "new-window" {
						opened = time.Since(start)
						return []byte("%5"), nil
					}
					return nil, nil
				}
				newEnv := func() (*Env, error) {
					env := h.env()
					env.LookPath = func(file string) (string, error) {
						if file == "claude" && c.back > 0 && time.Since(start) >= c.back {
							return "/opt/homebrew/bin/claude", nil
						}
						return "", fmt.Errorf("%s: not found", file)
					}
					return env, nil
				}
				if _, err := Launch(t.Context(), newEnv, []Provider{claudeProvider{}}, LaunchOptions{
					Kind: agentapi.Claude, Mux: agentapi.MuxTmux, Dir: t.TempDir(), Name: "Test",
				}); err != nil {
					t.Fatal(err)
				}
				if opened < c.wantOpen || opened > c.wantOpen+time.Second {
					t.Fatalf("the pane opened %v after the start, want %v", opened, c.wantOpen)
				}
			})
		})
	}
}

type launchRecipient struct {
	scriptedProvider
	text string
}

func (p *launchRecipient) Send(_ context.Context, _ *Env, _ Session, text string, _ SendOptions) (Delivery, error) {
	p.text = text
	return Delivery{}, nil
}

func TestPostLaunchPromptHasOneSender(t *testing.T) {
	env := newFakeHost(t).env()
	opts := LaunchOptions{Kind: agentapi.Claude, Prompt: "fix it", ReplyTo: "agent-ops"}
	if argv, err := agentArgv(env, opts); err != nil || strings.Join(argv, "|") != "claude" {
		t.Fatalf("launch argv = %q, %v", argv, err)
	}
	p := &launchRecipient{}
	sender := SendOptions{From: "host", ReplyTo: opts.ReplyTo}
	_, _, err := Send(t.Context(), env, []Provider{p}, Index{}, Session{Agent: agentapi.Claude}, opts.Prompt, sender)
	if err != nil || p.text != SenderLine(sender)+"\n\nfix it" {
		t.Fatalf("post-launch delivery = %q, %v", p.text, err)
	}
}

// What a multiplexer is told to call the agent's tab is the title, taken literally, and only a tab the start
// made is named: a split leaves the window it opens in as it is.
func TestLaunchTitlesTheTabItOpens(t *testing.T) {
	cases := []struct {
		name, mux, given string
		at               Placement
		reply            func(cmd string) string
		want, never      []string // commands, with DIR for the directory
	}{
		{
			name: "tmux reads no format in the name", mux: agentapi.MuxTmux, given: "#{session_name} fix", at: Placement{Session: "work"},
			reply: func(string) string { return "%9\twork\t3\n" },
			want:  []string{"tmux new-window -t work: -n ##{session_name} fix -c DIR -P -F #{pane_id}\t#{session_name}\t#{window_index} -- claude"},
		},
		{
			name: "with no name, the harness and folder", mux: agentapi.MuxTmux, at: Placement{Session: "work"},
			reply: func(string) string { return "%9\twork\t3\n" },
			want:  []string{"tmux new-window -t work: -n claude-billing -c DIR -P -F #{pane_id}\t#{session_name}\t#{window_index} -- claude"},
		},
		{
			name: "a rex window rex made", mux: agentapi.MuxRex, given: "Fix login", at: Placement{Session: "work"},
			reply: func(string) string { return `{"window_id":"window:w","block_ids":["block:new"]}` },
			want:  []string{"rex run -s work --cwd DIR --label Fix login --json -- claude", "rex window rename -s work window:w Fix login"},
		},
		{
			name: "but not the rex window a split goes into", mux: agentapi.MuxRex, given: "Fix login", at: Placement{Session: "work", Pane: "editor"},
			reply: func(string) string { return `{"window_id":"window:w","block_ids":["block:new"]}` },
			want:  []string{"rex run -s work -b editor --split right --cwd DIR --label Fix login --json -- claude"},
			never: []string{"rex window rename -s work window:w Fix login"},
		},
		{
			name: "nor the rex window a split by window goes into", mux: agentapi.MuxRex, given: "Fix login", at: Placement{Session: "work", Window: "editor"},
			reply: func(string) string { return `{"window_id":"window:w","block_ids":["block:new"]}` },
			want:  []string{"rex run -s work -w editor --split right --cwd DIR --label Fix login --json -- claude"},
			never: []string{"rex window rename -s work window:w Fix login"},
		},
		{
			name: "a rex session made for it labels its window and block", mux: agentapi.MuxRex, given: "Fix login",
			reply: func(cmd string) string {
				if strings.Contains(cmd, " ls --json") {
					return `{"sessions":[]}`
				}
				return `{"session_id":"session:s","initial_windows":[{"window_id":"window:w","block_ids":["block:b"]}]}`
			},
			want: []string{"rex new context-drop --cwd DIR --window Fix login --json -- claude", "rex block rename -s session:s block:b Fix login"},
		},
		{
			name: "a herdr tab", mux: agentapi.MuxHerdr, given: "-x Fix\u202elogin",
			reply: func(cmd string) string {
				if strings.HasPrefix(cmd, "herdr workspace list") {
					return `{"result":{"workspaces":[{"workspace_id":"w1","label":"main"}]}}`
				}
				return `{"result":{"root_pane":{"pane_id":"w1:p3","tab_id":"w1:t3","workspace_id":"w1"}}}`
			},
			want: []string{"herdr tab create --cwd DIR --label x Fixlogin", "herdr pane run w1:p3 exec claude"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newFakeHost(t)
			h.vars = map[string]string{"CONTEXT_DROP_REX_BIN": "rex"}
			h.respond = func(args []string) ([]byte, error) { return []byte(c.reply(strings.Join(args, " "))), nil }
			dir := filepath.Join(t.TempDir(), "billing")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if _, err := Launch(context.Background(), newEnvFor(h), []Provider{claudeProvider{}}, LaunchOptions{
				Kind: agentapi.Claude, Dir: dir, Name: c.given, Mux: c.mux, At: c.at,
			}); err != nil {
				t.Fatal(err)
			}
			ran := map[string]bool{}
			for _, cmd := range h.commands {
				ran[strings.ReplaceAll(strings.Join(cmd, " "), dir, "DIR")] = true
			}
			for _, w := range c.want {
				if !ran[w] {
					t.Errorf("missing %q in %q", w, h.commands)
				}
			}
			for _, n := range c.never {
				if ran[n] {
					t.Errorf("ran %q", n)
				}
			}
		})
	}
}

func TestScopedCodexLaunchInSharedRexDirectory(t *testing.T) {
	h, _, newEnv := codexDesktopHost(t)
	h.vars = map[string]string{"CONTEXT_DROP_REX_BIN": "rex"}
	dir := t.TempDir()
	const owner = "agent-scout/pi-12345678"
	closed := 0
	h.respond = func(args []string) ([]byte, error) {
		cmd := strings.Join(args, " ")
		switch {
		case strings.HasPrefix(cmd, "rex run "):
			_, command, _ := strings.Cut(cmd, " -- ")
			now := time.Now()
			h.procs[40] = Process{PID: 40, Command: "codex app-server --managed-daemon", Start: now.Add(-time.Hour)}
			for pid, line := range map[int]string{41: command, 42: "codex"} {
				h.procs[pid] = Process{PID: pid, Command: line, Start: now, TTY: fmt.Sprintf("/dev/ttys%d", pid)}
				h.cwds[pid] = dir
			}
			h.open[h.write(".codex/thread-writer-locks/new-thread.lock", "")] = []int{40}
			return []byte(`{"window_id":"window:w","block_ids":["block:a"]}`), nil
		case strings.Contains(cmd, " do -e "):
			return []byte(`{"blocks":[{"session_id":"session:s","block_id":"block:a","child":41}]}`), nil
		case cmd == "rex block close -s session:s block:a":
			closed++
		}
		return nil, nil
	}
	res, err := Launch(t.Context(), newEnv, []Provider{codexProvider{}}, LaunchOptions{
		Kind: agentapi.Codex, Dir: dir, Mux: agentapi.MuxRex, At: Placement{Session: "session:s"},
		Args: []string{"--yolo"}, Prompt: "review", PinCodexThread: true, StartedBy: Starter{ID: owner},
		Timeout: time.Second, Interval: time.Millisecond,
	})
	if err != nil || !res.Registered || res.Session.PID != 41 || !strings.Contains(res.Command, "--yolo resume new-thread -- review") {
		t.Fatalf("launch: %+v %v", res, err)
	}
	env := h.env()
	sessions, err := (codexProvider{}).Discover(t.Context(), env)
	if err != nil || len(sessions) != 1 || sessions[0].PID != 41 {
		t.Fatalf("rediscovery: %+v %v", sessions, err)
	}
	s := sessions[0]
	if _, err := Stop(t.Context(), env, s, StopOptions{StartedBy: "agent-other/pi-87654321"}); err == nil || closed != 0 {
		t.Fatalf("cross-hire stop: %v, closed %d", err, closed)
	}
	if _, err := Stop(t.Context(), env, s, StopOptions{StartedBy: owner}); err != nil || closed != 1 {
		t.Fatalf("owner stop: %v, closed %d", err, closed)
	}
}

func TestScopedCodexOnPanePathOnly(t *testing.T) {
	for _, shared := range []bool{false, true} {
		h := muxHost(t)
		dir := t.TempDir()
		h.respond = func(args []string) ([]byte, error) {
			if args[1] == "run" {
				now := time.Now()
				pid, command := 41, "codex --no-daemon"
				if shared {
					// A wrapper ignored the flag. Discovery can attribute an
					// unrelated daemon thread to the only client in the folder.
					pid, command = 40, "codex"
					h.procs[40] = Process{PID: 40, Command: "codex app-server --managed-daemon", Start: now}
				}
				h.procs[41] = Process{PID: 41, TTY: "/dev/ttys041", Command: command, Start: now}
				h.cwds[41] = dir
				h.write(".codex/sessions/2026/12/01/rollout-2026-12-01T10-00-00-thread.jsonl", fmt.Sprintf(`{"type":"session_meta","payload":{"id":"thread","cwd":%q,"timestamp":%q}}`+"\n", dir, now.Format(time.RFC3339)))
				h.open[h.write(".codex/thread-writer-locks/thread.lock", "")] = []int{pid}
				return []byte(`{"window_id":"window:w","block_ids":["block:a"]}`), nil
			}
			if strings.Contains(strings.Join(args, " "), " do -e ") {
				return []byte(`{"blocks":[{"session_id":"session:s","block_id":"block:a","child":41}]}`), nil
			}
			return nil, nil
		}
		newEnv := func() (*Env, error) {
			e := h.env()
			e.Converse = func(context.Context, string, ...string) (Dialog, error) {
				return nil, fmt.Errorf("codex: %w", exec.ErrNotFound)
			}
			return e, nil
		}
		res, err := Launch(t.Context(), newEnv, []Provider{codexProvider{}}, LaunchOptions{
			Kind: agentapi.Codex, Dir: dir, Mux: agentapi.MuxRex, At: Placement{Session: "session:s"},
			Args: []string{"--yolo"}, Prompt: "review", PinCodexThread: true, Timeout: time.Millisecond, Interval: time.Millisecond,
		})
		if err != nil || res.Pane != "block:a" || res.Registered == shared || res.Command != "codex --no-daemon --yolo -- review" {
			t.Fatalf("shared=%v launch: %+v %v", shared, res, err)
		}
	}
}
