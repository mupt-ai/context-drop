package agents

import (
	"context"
	"testing"
	"time"
)

func TestStartupChoices(t *testing.T) {
	for _, tc := range []struct{ screen, status, key string }{
		{"Trust this folder? Codex can read, edit, and run files here, subject to your permission settings.\n› 1. Trust and continue\n  2. Open restricted", ScreenTrust, "enter"},
		{"Trust this folder?\nDo you trust the contents of this project?\n> Yes, I trust this folder\n  No, exit", ScreenTrust, "enter"},
		{"Trust this folder?\n❯ Yes, I trust this folder and its repository", ScreenTrust, ""},
		{"Trust this folder?\n❯ Trust and continue\n    without asking for approval", ScreenTrust, ""},
		{"Trust this folder?\n❯ Yes, continue without asking again", ScreenTrust, ""},
		{"Trust this folder?\n❯ Trust and continue without asking for approval", ScreenTrust, ""},
		{claudeTrustYes + "\nWARNING: Claude Code running in Bypass Permissions mode\n❯ Yes, I accept", ScreenSetup, ""},
		{codexTrust + "\nSign in with ChatGPT", ScreenSetup, ""},
		{"Opening your browser to sign in with Google...", ScreenSetup, ""},
		{"Open this link in a browser to log in with Google:", ScreenSetup, ""},
		// The last screen is the one that is up: the command above it holds the prompt, not a login.
		{"$ codex -- 'Fix the Sign in with ChatGPT button'\n" + codexTrust, ScreenTrust, "enter"},
		// Words a task uses, and a permission prompt in the middle of one, are not first-run screens.
		{"› Do you want to proceed? Allow Claude to add a Sign in with Google button", "", ""},
		{"Do you want to proceed?\n❯ Yes", "", ""},
		{"› Explain how to trust this folder", "", ""},
	} {
		if got, key := firstRunScreen(tc.screen), trustKey(tc.screen); got != tc.status || key != tc.key {
			t.Errorf("%q: got %q, %q, want %q, %q", tc.screen, got, key, tc.status, tc.key)
		}
	}
}

func TestTrustDoesNotRepeatEnter(t *testing.T) {
	h, dir, keys := trustHost(t, map[string]string{claudeTrustYes + "+Enter": claudeTrustYes}, claudeTrustYes)
	res, err := Launch(context.Background(), newEnvFor(h), []Provider{claudeProvider{}}, LaunchOptions{
		Kind: Claude, Dir: dir, Name: "x", Mux: MuxTmux, Trust: true, Timeout: 30 * time.Millisecond, Interval: time.Millisecond,
		OnScreen: func(screen string, _ Location) {
			t.Errorf("reported %s while its Enter was still being taken in", screen)
		},
	})
	if err != nil || res.Status != LaunchWaitingForTrust || len(*keys) != 1 || (*keys)[0] != "Enter" {
		t.Fatalf("status=%s keys=%q err=%v", res.Status, *keys, err)
	}
}

// Codex takes its prompt on its command line and shows it in its pane, where words of the task can be those
// of a first-run screen. Its session exists only past those screens, so once it does they are the task's.
func TestLaunchDoesNotTakeThePromptForAScreen(t *testing.T) {
	for _, prompt := range []string{"Fix the Sign in with ChatGPT button", "Reword 'Do you trust the contents of this directory?'"} {
		for _, registers := range []bool{true, false} {
			h := newFakeHost(t)
			dir := t.TempDir()
			h.respond = func(args []string) ([]byte, error) {
				switch args[1] {
				case "new-window":
					if registers {
						h.procs[900] = Process{PID: 900, TTY: "/dev/ttys050", Command: "codex", Start: time.Now()}
						h.cwds[900] = dir
						h.open[h.write(".codex/thread-writer-locks/launched.lock", "")] = []int{900}
					}
					return []byte("%4\tcontext-drop\t1\n"), nil
				case "capture-pane":
					return []byte("› " + prompt + "\n\n• Working (1s • esc to interrupt)\n" + codexReady), nil
				}
				return nil, nil
			}
			res, err := Launch(context.Background(), newEnvFor(h), []Provider{codexProvider{}}, LaunchOptions{
				Kind: Codex, Dir: dir, Name: "x", Mux: MuxTmux, Prompt: prompt, Timeout: 30 * time.Millisecond, Interval: time.Millisecond,
			})
			if err != nil || res.Registered != registers || (res.Status == LaunchRegistered) != registers {
				t.Errorf("%q, registers=%v: res=%+v err=%v", prompt, registers, res, err)
			}
		}
	}
}
