package agents

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTitle(t *testing.T) {
	long := strings.Repeat("ü", maxTitle+5)
	cases := []struct{ name, kind, dir, given, want string }{
		{"a given name wins", Claude, "/home/a/code/billing", "Fix login redirect", "Fix login redirect"},
		{"with none, the harness and the folder", Codex, "/home/a/.worktrees/fix-login", "", "codex-fix-login"},
		{"a name of blanks is none", Pi, "/home/a/code/billing/", " \t\n", "pi-billing"},
		{"the root has no folder name", Claude, "/", "", "claude"},
		{"on one line", Claude, "/x", "fix\r\nthe\tlogin", "fix the login"},
		{"no control or invisible characters", Claude, "/x", "a\x1b]0;pwned\x07b\u202ec\u200bd\x00", "a ]0;pwned bcd"},
		{"no leading dash, which reads as a flag", Claude, "/x", "--help me", "help me"},
		{"shell characters are only text", Claude, "/x", "$(rm -rf ~); `id` | x", "$(rm -rf ~); `id` | x"},
		{"cut by characters, not bytes", Claude, "/x", long, strings.Repeat("ü", maxTitle-1) + "…"},
		{"a folder with no safe name left", Claude, "/x/\x1b", "", "claude"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Title(c.kind, c.dir, c.given); got != c.want {
				t.Errorf("Title(%q, %q, %q) = %q, want %q", c.kind, c.dir, c.given, got, c.want)
			}
		})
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
			name: "tmux reads no format in the name", mux: MuxTmux, given: "#{session_name} fix", at: Placement{Session: "work"},
			reply: func(string) string { return "%9\twork\t3\n" },
			want:  []string{"tmux new-window -t work: -n ##{session_name} fix -c DIR -P -F #{pane_id}\t#{session_name}\t#{window_index} -- claude"},
		},
		{
			name: "with no name, the harness and folder", mux: MuxTmux, at: Placement{Session: "work"},
			reply: func(string) string { return "%9\twork\t3\n" },
			want:  []string{"tmux new-window -t work: -n claude-billing -c DIR -P -F #{pane_id}\t#{session_name}\t#{window_index} -- claude"},
		},
		{
			name: "a rex window rex made", mux: MuxRex, given: "Fix login", at: Placement{Session: "work"},
			reply: func(string) string { return `{"window_id":"window:w","block_ids":["block:new"]}` },
			want:  []string{"rex run -s work --cwd DIR --label Fix login --json -- claude", "rex window rename -s work window:w Fix login"},
		},
		{
			name: "but not the rex window a split goes into", mux: MuxRex, given: "Fix login", at: Placement{Session: "work", Pane: "editor"},
			reply: func(string) string { return `{"window_id":"window:w","block_ids":["block:new"]}` },
			want:  []string{"rex run -s work -b editor --split right --cwd DIR --label Fix login --json -- claude"},
			never: []string{"rex window rename -s work window:w Fix login"},
		},
		{
			name: "nor the rex window a split by window goes into", mux: MuxRex, given: "Fix login", at: Placement{Session: "work", Window: "editor"},
			reply: func(string) string { return `{"window_id":"window:w","block_ids":["block:new"]}` },
			want:  []string{"rex run -s work -w editor --split right --cwd DIR --label Fix login --json -- claude"},
			never: []string{"rex window rename -s work window:w Fix login"},
		},
		{
			name: "a rex session made for it labels its window and block", mux: MuxRex, given: "Fix login",
			reply: func(cmd string) string {
				if strings.Contains(cmd, " ls --json") {
					return `{"sessions":[]}`
				}
				return `{"session_id":"session:s","initial_windows":[{"window_id":"window:w","block_ids":["block:b"]}]}`
			},
			want: []string{"rex new context-drop --cwd DIR --window Fix login --json -- claude", "rex block rename -s session:s block:b Fix login"},
		},
		{
			name: "a herdr tab", mux: MuxHerdr, given: "-x Fix\u202elogin",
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
				Kind: Claude, Dir: dir, Name: c.given, Mux: c.mux, At: c.at,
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
