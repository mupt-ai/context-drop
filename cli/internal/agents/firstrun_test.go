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
		{claudeTrustYes + "\nIn Bypass Permissions mode, Claude Code will not ask for your approval\n❯ Yes, I accept", ScreenSetup, ""},
		{codexTrust + "\nSign in with ChatGPT", ScreenSetup, ""},
		{"Opening your browser to sign in with Google...", ScreenSetup, ""},
		{"Do you want to proceed?\n❯ Yes", ScreenSetup, ""},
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
	})
	if err != nil || res.Status != LaunchWaitingForTrust || len(*keys) != 1 || (*keys)[0] != "Enter" {
		t.Fatalf("status=%s keys=%q err=%v", res.Status, *keys, err)
	}
}
