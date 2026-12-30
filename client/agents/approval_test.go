package agents

import (
	"context"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core/agentapi"
)

const claudePrompt = `⏺ Running the tests
────────────────────────────────────────────
 Bash command
 Create the file
╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌
 touch /tmp/one
╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌
 Do you want to proceed?
 ❯ 1. Yes
   2. Yes, and always allow access to tmp
   3. No

 tab to amend · esc to cancel`

const codexPrompt = `• I’ll request write access.
  Would you like to run the following command?
  Environment: local
  $ touch /tmp/one
› 1. Yes, proceed (y)
  2. Yes, and don't ask again (p)
  3. No, and tell Codex what to do differently (esc)
  Press enter to confirm or esc to cancel`

const agyPrompt = `● Bash(touch /tmp/one)
──────────────────────────────────────────────
Requesting permission for:
   touch /tmp/one
Run this command?
> 1. Yes, run command
  2. Yes, and always allow
  4. No, cancel
  ↑/↓ Navigate · tab Amend
esc to cancel                    auto`

func TestReadPrompt(t *testing.T) {
	for name, screen := range map[string]string{"claude": claudePrompt, "codex": codexPrompt, "agy": agyPrompt} {
		a := readPrompt(screen)
		if a == nil || !strings.Contains(a.Prompt, "touch /tmp/one") || strings.Contains(a.Prompt, "1. Yes") || strings.Contains(a.Prompt, "⏺") || strings.Contains(a.Prompt, "I’ll") {
			t.Errorf("%s: read %+v", name, a)
		}
	}
	// The same question on a wider screen is the same one; another command is another.
	first := readPrompt(claudePrompt).ID
	if wider := readPrompt(strings.ReplaceAll(claudePrompt, "╌╌", "╌╌╌╌")); wider.ID != first {
		t.Error("the width of the screen changed what is asked")
	}
	if other := readPrompt(strings.ReplaceAll(claudePrompt, "/tmp/one", "/tmp/two")); other.ID == first {
		t.Error("another command has the same name")
	}
	for name, screen := range map[string]string{
		// Enter here would do more than say yes to this.
		"plan":               strings.Replace(claudePrompt, "❯ 1. Yes\n", "❯ 1. Yes, and auto-accept edits\n", 1),
		"another choice":     strings.Replace(strings.Replace(claudePrompt, "❯ 1. Yes", "  1. Yes", 1), "   3. No", " ❯ 3. No", 1),
		"quoted further up":  claudePrompt + "\n\n⏺ That is the prompt.\n────\n❯ \n────\n  ? for shortcuts",
		"a question":         "Which color?\n ❯ 1. Red\n   2. Blue\n enter to select · esc to cancel",
		"nothing to approve": "❯ \n  ? for shortcuts",
	} {
		if a := readPrompt(screen); a != nil {
			t.Errorf("%s: read %+v", name, a)
		}
	}
}

func TestInputBox(t *testing.T) {
	rule := "──────────────────────────"
	empty := "⏺ Done\n" + rule + "\n❯\u00a0\n" + rule + "\n  ? for shortcuts"
	draft := strings.Replace(empty, "❯\u00a0", "❯\u00a0half a thought", 1)
	for screen, want := range map[string]bool{empty: true, draft: false, claudePrompt: false} {
		if got := emptyInput.MatchString(screen); got != want {
			t.Errorf("empty=%v for %q", got, screen)
		}
	}
}

// A program redraws parts of a screen it owns, as Claude Code's spinner does while it asks.
func TestDrawnFollowsTheCursor(t *testing.T) {
	raw := "\x1b[2J\x1b[Hfirst\r\n\x1b[38;5;1mDo you\x1b[1Cwant\x1b[0m\r\n\x1b]0;title\x07esc to cancel" +
		"\x1b[H\x1b[1B\x1b[7Cwant?\x1b[50;1H\x1b[H\r⏺\x1b[K"
	if got := strings.TrimRight(drawn(raw, 5, 20), "\n"); got != "⏺\nDo you want?\nesc to cancel" {
		t.Errorf("drawn %q", got)
	}
}

// attachedScreen is a background session's terminal showing one screen; Escape on it sets escaped.
type attachedScreen struct {
	*io.PipeReader
	w       *io.PipeWriter
	escaped *bool
}

func (a attachedScreen) Close() error { return a.w.Close() }
func (a attachedScreen) Write(p []byte) (int, error) {
	*a.escaped = *a.escaped || string(p) == ttyKeys["escape"]
	return len(p), nil
}

// A denied Claude Code may show a suggestion in its box. Its reason still has to reach it.
func TestAReasonReachesAClaudeWhoseBoxHasText(t *testing.T) {
	socket := filepath.Join(shortSocketDir(t), "c.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	got := make(chan string, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		data, _ := io.ReadAll(conn)
		got <- string(data)
	}()
	h := newFakeHost(t)
	h.write(".claude/sessions/7.abc.key", `{"peerToken":"0123456789abcdef"}`)
	env := h.env()
	escaped := false
	env.Attach = func(string, ...string) (io.ReadWriteCloser, error) {
		screen := claudePrompt
		if escaped {
			rule := "──────────────────────────"
			screen = rule + "\n❯ run it again\n" + rule
		}
		r, w := io.Pipe()
		go func() { _, _ = io.WriteString(w, strings.ReplaceAll(screen, "\n", "\r\n")) }()
		return attachedScreen{r, w, &escaped}, nil
	}
	defer func(was time.Duration) { afterDenial = was }(afterDenial)
	afterDenial = time.Millisecond
	s := Session{Agent: agentapi.Claude, ID: "cc-1", PID: 7, job: "j", socket: socket}
	if err := Decide(context.Background(), env, s, readPrompt(claudePrompt).ID, false, "not that one"); err != nil {
		t.Fatal(err)
	}
	select {
	case sent := <-got:
		if !escaped || !strings.Contains(sent, "not that one") {
			t.Fatalf("escaped %v, sent %q", escaped, sent)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the reason never arrived")
	}
}
