package cli

import (
	"fmt"
	"io"
	"strings"
)

// Inline, setup is a conversation in the terminal's own scrollback, where the full screen is a frame over
// it. One page is live at a time, drawn again in place as its keys are pressed. When it is answered it
// is kept as a line or two saying what was answered, and the next page goes under that; so what is on
// the screen is what setup has done so far, and it is still there when setup ends.

// toTop moves to the first cell of the live page.
func (t *tui) toTop(b *strings.Builder) {
	if t.live > 1 {
		fmt.Fprintf(b, "\x1b[%dA", t.live-1)
	}
	b.WriteString("\r")
}

// paint draws lines as the live page, over the one before. No line runs to the terminal's last cell,
// where it would wrap and the count of rows be wrong.
func (t *tui) paint(lines []string) {
	if n := max(t.rows-1, 1); len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	var b strings.Builder
	b.WriteString("\x1b[?2026h")
	t.toTop(&b)
	for i, l := range lines {
		if i > 0 {
			b.WriteString("\r\n")
		}
		b.WriteString(clipANSI(l, t.cols-1) + ansiReset + "\x1b[K")
	}
	b.WriteString("\x1b[J\x1b[?2026l")
	t.live = len(lines)
	_, _ = io.WriteString(t.out, b.String())
}

// keep replaces the live page with lines that stay, and starts the next page under them.
func (t *tui) keep(lines ...string) {
	t.open()
	t.show = nil
	t.paint(lines)
	if len(lines) > 0 {
		_, _ = io.WriteString(t.out, "\r\n")
	}
	t.kept = append(t.kept, len(lines))
	t.live = 0
}

// rewind takes the live page away, and what was kept after the first n keeps: going back over a
// question takes its answer off the screen.
func (t *tui) rewind(n int) {
	var b strings.Builder
	t.toTop(&b)
	up := 0
	for len(t.kept) > n {
		up += t.kept[len(t.kept)-1]
		t.kept = t.kept[:len(t.kept)-1]
	}
	if up > 0 {
		fmt.Fprintf(&b, "\x1b[%dA", up)
	}
	b.WriteString("\x1b[J")
	t.live, t.show = 0, nil
	_, _ = io.WriteString(t.out, b.String())
}
