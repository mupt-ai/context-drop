package agents

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	DefaultPeekLines = 50
	MaxPeekLines     = 200
	peekBytes        = 16 << 10
	startScreenLines = 15
	startScreenBytes = 4 << 10
)

// The public keys are exact names. Internal delivery also uses alt+m and backspace.
var paneKeys = []string{"enter", "escape", "up", "down", "tab", "ctrl+c", "shift+left", "shift+right", "ctrl+]"}

func PaneKeys() []string { return slices.Clone(paneKeys) }

func ValidatePaneKey(key string) error {
	if !slices.Contains(paneKeys, key) {
		return fmt.Errorf("key must be one of %s", strings.Join(paneKeys, ", "))
	}
	return nil
}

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
	if lines < 1 || lines > MaxPeekLines {
		return "", fmt.Errorf("lines must be between 1 and %d", MaxPeekLines)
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
	if err := ValidatePaneKey(key); err != nil {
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

func paneText(raw, pane string, lines, limit int) string {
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
	s = strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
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
