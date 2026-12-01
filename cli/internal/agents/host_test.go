package agents

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// A session an app runs for a person names the app; one in a terminal never does, whatever app the
// terminal is.
func TestDiscoverNamesTheAppThatHostsASession(t *testing.T) {
	const sdk = "claude --output-format stream-json --input-format stream-json"
	for name, tc := range map[string]struct {
		session   Process   // the Claude Code process
		ancestors []Process // its parent first
		want      string
	}{
		"T3 Code's desktop app": {
			session: Process{Command: sdk},
			ancestors: []Process{
				{Command: "/Applications/T3 Code (Beta).app/Contents/Frameworks/T3 Code (Beta) Helper.app/Contents/MacOS/T3 Code (Beta) Helper --type=utility"},
				{Command: "/Applications/T3 Code (Beta).app/Contents/MacOS/T3 Code (Beta)"},
			},
			want: AppT3Code,
		},
		"T3 Code's server started in a terminal": {
			session:   Process{Command: sdk, TTY: "/dev/ttys004"},
			ancestors: []Process{{Command: "node /Users/me/.npm/_npx/1f2e/node_modules/.bin/t3", TTY: "/dev/ttys004"}, {Command: "-zsh", TTY: "/dev/ttys004"}},
			want:      AppT3Code,
		},
		"Conductor's own copy of Claude Code": {
			session:   Process{Command: "/Users/me/Library/Application Support/com.conductor.app/bin/claude --output-format stream-json"},
			ancestors: []Process{{Command: "/Applications/Conductor.app/Contents/MacOS/conductor"}},
			want:      AppConductor,
		},
		"an editor": {
			session:   Process{Command: sdk},
			ancestors: []Process{{Command: "/Applications/Zed.app/Contents/MacOS/zed"}},
			want:      "zed",
		},
		"a terminal tab": {
			session:   Process{Command: "claude", TTY: "/dev/ttys007"},
			ancestors: []Process{{Command: "-zsh", TTY: "/dev/ttys007"}, {Command: "/Applications/Ghostty.app/Contents/MacOS/ghostty"}},
		},
		"a script an agent in a terminal runs": {
			session:   Process{Command: sdk},
			ancestors: []Process{{Command: "python3 host.py"}, {Command: "claude", TTY: "/dev/ttys007"}, {Command: "/Applications/Ghostty.app/Contents/MacOS/ghostty"}},
		},
		"a script under Homebrew's Python": {
			session:   Process{Command: sdk},
			ancestors: []Process{{Command: "/opt/homebrew/Cellar/python@3.13/3.13.1/Frameworks/Python.framework/Versions/3.13/Resources/Python.app/Contents/MacOS/Python host.py"}},
		},
		"the background service": {
			session:   Process{Command: sdk},
			ancestors: []Process{{Command: "/usr/local/bin/context-drop daemon"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newFakeHost(t)
			chain := append([]Process{tc.session}, tc.ancestors...)
			for i, p := range chain {
				p.PID, p.PPID = 500+i, 500+i+1
				if i == len(chain)-1 {
					p.PPID = 1
				}
				h.procs[p.PID] = p
			}
			h.write(".claude/sessions/500.json", `{"pid":500,"sessionId":"sess-1","cwd":"/work/app","entrypoint":"sdk-ts"}`)
			idx := Discover(context.Background(), h.env(), []Provider{claudeProvider{}})
			if len(idx.Sessions) != 1 || idx.Sessions[0].App != tc.want {
				t.Fatalf("sessions = %+v, want one in app %q", idx.Sessions, tc.want)
			}
		})
	}
}

// An app that hosts Codex brings its own copy, so a machine can have threads and no codex on PATH.
func TestCodexSendUsesTheThreadsOwnCodexWhenNoneIsInstalled(t *testing.T) {
	h := newFakeHost(t)
	own := h.write("Library/Application Support/com.conductor.app/bin/codex", "")
	const pid = 999_999_999 // above any real PID, so nothing in /proc answers for it
	h.procs[pid] = Process{PID: pid, Command: own + " app-server"}
	h.write(".codex/thread-writer-locks/hosted.lock", "")
	h.open[filepath.Join(h.home, ".codex", "thread-writer-locks", "hosted.lock")] = []int{pid}
	h.vars = map[string]string{"CONTEXT_DROP_CODEX_BIN": filepath.Join(h.home, "no-such-codex")}
	h.respond = func(args []string) ([]byte, error) {
		if args[0] == "ps" && strings.Join(args[1:], " ") == fmt.Sprintf("-o comm= -p %d", pid) {
			return []byte(own + "\n"), nil
		}
		return nil, nil
	}
	env := h.env()
	idx := Discover(context.Background(), env, []Provider{codexProvider{}})
	if len(idx.Sessions) != 1 || idx.Sessions[0].App != AppConductor {
		t.Fatalf("sessions = %+v", idx.Sessions)
	}
	if _, err := Send(context.Background(), env, Providers(), idx, idx.Sessions[0], "hi", SendOptions{}); err != nil {
		t.Fatal(err)
	}
	if cmd := strings.Join(h.commands[len(h.commands)-1], " "); cmd != own+" queue --thread hosted --message hi" {
		t.Fatalf("command = %q", cmd)
	}
}
