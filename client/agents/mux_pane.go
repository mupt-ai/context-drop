package agents

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

const (
	peekBytes        = 16 << 10
	startScreenLines = 15
	startScreenBytes = 4 << 10
)

// livePane resolves the current process, even when the session has an older saved Location.
func livePane(ctx context.Context, env *Env, s Session) (Location, error) {
	p, live := env.Alive(ctx, s.PID)
	if !live || s.Subagent || s.App != "" || s.daemonPID == 0 && SharedServer(p.Command) {
		return Location{}, fmt.Errorf("%s has no terminal of its own", s.ID)
	}
	at, ok := locate(ctx, env, s.PID, p.TTY)
	if !ok || at.Pane == "" {
		return Location{}, fmt.Errorf("%s has no live multiplexer pane", s.ID)
	}
	return at, nil
}

func Peek(ctx context.Context, env *Env, s Session, lines int) (string, error) {
	if lines < 1 || lines > agentapi.MaxPeekLines {
		return "", fmt.Errorf("lines must be between 1 and %d", agentapi.MaxPeekLines)
	}
	at, err := livePane(ctx, env, s)
	if err != nil {
		return "", err
	}
	raw, err := muxes[at.Mux].capture(ctx, env, at, lines)
	if err != nil {
		return "", fmt.Errorf("could not read the %s screen for %s", at.Mux, s.ID)
	}
	return paneText(raw, at.Pane, lines, peekBytes), nil
}

func Press(ctx context.Context, env *Env, s Session, key string) error {
	if err := agentapi.ValidatePaneKey(key); err != nil {
		return err
	}
	at, err := livePane(ctx, env, s)
	if err != nil {
		return err
	}
	if err := muxes[at.Mux].press(ctx, env, at, key); err != nil {
		return fmt.Errorf("%s could not send %s to %s", at.Mux, key, s.ID)
	}
	return nil
}

// Strip terminal control strings (including OSC hyperlinks and clipboard data), CSI and simple
// escape sequences. An unfinished control string consumes the rest of the capture.
const (
	// A control string ends at ST (ESC backslash or C1 ST). OSC also accepts BEL.
	st            = `(?:\x1b\\|\x{9c}|\x1b?\z)`
	osc           = `(?:\x1b\]|\x{9d})(?:[^\x1b\x07\x{9c}]|\x1b[^\\])*?(?:\x07|` + st + `)`
	controlString = `(?:\x1b[PX^_]|[\x{90}\x{98}\x{9e}\x{9f}])(?:[^\x1b\x{9c}]|\x1b[^\\])*?` + st
	csi           = `(?:\x1b\[|\x{9b})[0-?]*[ -/]*(?:[@-~]|\z)`
)

var terminalEscapes = regexp.MustCompile(osc + "|" + controlString + "|" + csi + `|\x1b[ -/]*[0-~]`)

// PlainText is text with nothing in it that a terminal would act on: only its words, lines and tabs.
func PlainText(raw string) string {
	// Some terminals use single-byte C1 controls. Keep valid UTF-8 intact.
	if !utf8.ValidString(raw) {
		var fixed strings.Builder
		for len(raw) > 0 {
			r, n := utf8.DecodeRuneInString(raw)
			if n == 1 && raw[0] >= 0x80 && raw[0] <= 0x9f {
				r = rune(raw[0])
			}
			fixed.WriteRune(r)
			raw = raw[n:]
		}
		raw = fixed.String()
	}
	s := terminalEscapes.ReplaceAllString(raw, "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

func paneText(raw, pane string, lines, limit int) string {
	s := PlainText(raw)
	if secretDump(s) {
		return "[redacted]"
	}
	s = redact(s)
	if pane != "" {
		s = strings.ReplaceAll(s, pane, "[pane]")
	}
	s = lastLines(strings.TrimRight(s, "\t \n"), lines)
	if len(s) > limit {
		const omitted = "…"
		s = s[len(s)-limit+len(omitted):]
		for !utf8.RuneStart(s[0]) {
			s = s[1:]
		}
		s = omitted + s
	}
	return s
}
