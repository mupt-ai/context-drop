package agents

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

func TestPaneKeyArguments(t *testing.T) {
	h := newFakeHost(t)
	h.vars = map[string]string{"CONTEXT_DROP_REX_BIN": "rex"}
	keys := []string{"enter", "escape", "up", "down", "tab", "ctrl+c", "shift+left", "shift+right", "ctrl+]"}
	if !slices.Equal(agentapi.PaneKeys(), keys) {
		t.Fatal(agentapi.PaneKeys())
	}
	tmux := []string{"Enter", "Escape", "Up", "Down", "Tab", "C-c", "S-Left", "S-Right", "C-]", "M-m"}
	for i, key := range append(keys, "alt+m") {
		for _, tc := range []struct {
			mux  string
			want []string
		}{
			{agentapi.MuxTmux, []string{"tmux", "send-keys", "-t", "pane", tmux[i]}},
			{agentapi.MuxHerdr, []string{"herdr", "pane", "send-keys", "pane", key}},
			{agentapi.MuxRex, []string{"rex", "send-key", "-s", "scope", "-b", "pane", key}},
		} {
			err := muxes[tc.mux].press(t.Context(), h.env(), Location{Pane: "pane", scope: "scope"}, key)
			if err != nil || !slices.Equal(h.commands[len(h.commands)-1], tc.want) {
				t.Fatalf("%s %s: %v %v", tc.mux, key, h.commands, err)
			}
		}
	}
	for _, key := range []string{"alt+m", "Escape", "ctrl+] ", "down\nenter", "", "--", "echo hello"} {
		if err := Press(t.Context(), nil, Session{}, key); err == nil {
			t.Errorf("accepted %q", key)
		}
	}
}

func TestPaneText(t *testing.T) {
	raw := "old\n\x1b]52;c;hidden\x07\x1bPprivate\x07more\x1b\\  \x1b[33mwarning\x1b[0m\r\nAuthorization: Bearer abcdefghij\n  api_key=secretvalue\t%9\n\x00\x1b]8;;bad\x1b\\ok\x1b]8;;\x1b\\\n   \n\t\n"
	got := paneText(raw, "%9", 4, 1024)
	if !strings.HasPrefix(got, "  warning\n") || !strings.HasSuffix(got, "\t[pane]\nok") || strings.ContainsAny(got, "\x00\x07\x1b\r") || strings.Contains(got, "abcdefghij") || strings.Contains(got, "secretvalue") {
		t.Fatalf("%q", got)
	}
	for _, raw := range []string{"ok\x1b]unfinished", "ok\x9d52;c;secret\x9c", "ok\u009d52;c;secret\u009c", "ok\x1bPunfinished\x1b"} {
		if got := paneText(raw, "", 15, 1024); got != "ok" {
			t.Errorf("%q -> %q", raw, got)
		}
	}
	for _, cap := range []int{peekBytes, startScreenBytes} {
		got := paneText(strings.Repeat("世", cap)+"tail", "", 15, cap)
		if !utf8.ValidString(got) || len(got) > cap || !strings.HasSuffix(got, "tail") || !strings.HasPrefix(got, "…") {
			t.Errorf("bad tail (%d bytes)", len(got))
		}
	}
	if got := paneText("-----BEGIN PRIVATE KEY-----\ncredential", "", 1, 32); got != "[redacted]" {
		t.Errorf("private key tail: %q", got)
	}
}

func TestPaneRequiresItsOwnLiveProcess(t *testing.T) {
	h := newFakeHost(t)
	h.procs[44] = Process{PID: 44, Command: "claude"}
	h.procs[45] = Process{PID: 45, Command: "opencode serve"}
	for _, s := range []Session{{PID: 9, Location: &Location{Mux: agentapi.MuxTmux, Pane: "%9"}}, {PID: 44, Subagent: true}, {PID: 44, App: AppCodexDesktop}, {PID: 45}} {
		if _, err := Peek(t.Context(), h.env(), s, 50); err == nil {
			t.Error("read", s)
		}
		if err := Press(t.Context(), h.env(), s, "enter"); err == nil {
			t.Error("pressed", s)
		}
	}
	if len(h.commands) != 0 {
		t.Fatal(h.commands)
	}
}
