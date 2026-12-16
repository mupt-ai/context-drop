package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// Setup's screens follow dari's onboarding. Every question is a page on the terminal's alternate screen,
// under Dari's mark, with what has been answered so far listed above it. When setup ends the
// terminal returns to its normal screen and that list is left there as a checklist.

const (
	ansiReset = "\x1b[0m"
	ansiBold  = "\x1b[1m"
	ansiDim   = "\x1b[2m"
	// ansiMint is the one accent, as on the console: the prompt's mark, the cursor, what is chosen.
	ansiMint   = "\x1b[38;5;121m"
	ansiCyan   = "\x1b[38;5;117m"
	ansiGreen  = "\x1b[38;5;114m"
	ansiGray   = "\x1b[38;5;245m"
	ansiSilver = "\x1b[38;5;250m"
	ansiRed    = "\x1b[38;5;203m"
)

// spinnerFrames turn three dots in the middle rows of a Braille cell, level with the text beside them.
var spinnerFrames = []string{"⠴", "⠦", "⠖", "⠲"}

// keyPress is one decoded key: a name ("up", "down", "left", "right", "enter", "esc", "backspace",
// "tab", "ctrl-c", "ctrl-u") or, named "text", one typed character.
type keyPress struct {
	name string
	text string
}

// parseKeys decodes the bytes read from the terminal in one call.
func parseKeys(b []byte) []keyPress {
	var out []keyPress
	arrows := map[byte]string{'A': "up", 'B': "down", 'C': "right", 'D': "left"}
	names := map[byte]string{27: "esc", 3: "ctrl-c", 21: "ctrl-u", '\t': "tab", '\r': "enter", '\n': "enter", 127: "backspace", 8: "backspace"}
	for i := 0; i < len(b); {
		c := b[i]
		switch {
		case c == 27 && i+1 < len(b) && (b[i+1] == '[' || b[i+1] == 'O'):
			// A control sequence runs to its final byte; only the arrows mean anything here.
			j := i + 2
			for j < len(b) && (b[j] < 0x40 || b[j] > 0x7e) {
				j++
			}
			if n, ok := arrows[b[min(j, len(b)-1)]]; ok && j == i+2 {
				out = append(out, keyPress{name: n})
			}
			i = j + 1
		case names[c] != "":
			out = append(out, keyPress{name: names[c]})
			i++
		case c >= 32:
			r, size := utf8.DecodeRune(b[i:])
			out = append(out, keyPress{name: "text", text: string(r)})
			i += size
		default:
			i++
		}
	}
	return out
}

// nav is where a page sends setup next.
type nav int

const (
	navStay nav = iota
	navNext
	navBack // esc: the step before
	navQuit // ctrl+c, or the terminal went away
)

// page is one screen of setup: what it shows at a width, and what a key does to it.
type page interface {
	lines(width int) []string
	key(k keyPress) nav
}

// tui is setup at a terminal. It holds the alternate screen and raw mode from its first page until
// close, so answering one page never flashes the normal screen before the next.
type tui struct {
	in       io.Reader
	out      io.Writer
	subtitle string
	// cols and rows are the terminal's size; 80x24 when it cannot be read.
	cols, rows int

	opened  bool
	restore func()
	winch   chan os.Signal
	stopped chan os.Signal
	// done is what setup has answered and changed so far: shown above each page, and left on the normal
	// screen at the end.
	done []tuiStep
	// after is printed under the checklist once the screen is given back.
	after []string
	show  func(width int) []string
	// hero is set for a page that opens setup: it gets the mark over it wherever that fits.
	hero bool
	// inline draws setup in the terminal's own scrollback, under what was there (tui_inline.go): live is
	// how many rows the page showing takes, and kept the heights of what was left above it.
	inline bool
	live   int
	kept   []int

	mu    sync.Mutex
	queue []keyPress
	eof   bool
	wake  chan struct{}
	// partial is the start of a terminal's answer that one read ended inside; graphicsOK is whether it
	// said it takes pictures, and answered closes when it has answered (icons.go).
	partial    []byte
	graphicsOK bool
	answered   chan struct{}
}

type tuiStep struct{ key, text string }

func newTUI(cmd *cobra.Command, subtitle string) *tui {
	return &tui{in: cmd.InOrStdin(), out: cmd.ErrOrStderr(), subtitle: subtitle, cols: 80, rows: 24, wake: make(chan struct{}, 1)}
}

// hasTerminal reports whether setup can draw its pages: a person is at both ends. A seam for tests.
var hasTerminal = func(cmd *cobra.Command) bool {
	in, ok := cmd.InOrStdin().(*os.File)
	out, ok2 := cmd.ErrOrStderr().(*os.File)
	return ok && ok2 && term.IsTerminal(int(in.Fd())) && term.IsTerminal(int(out.Fd()))
}

// open takes over the terminal. Pages call it, so a setup that never asks anything never does.
func (t *tui) open() {
	if t.opened {
		return
	}
	t.opened = true
	ask := false
	if in, ok := t.in.(*os.File); ok && term.IsTerminal(int(in.Fd())) {
		fd := int(in.Fd())
		if state, err := term.MakeRaw(fd); err == nil {
			t.restore = func() { _ = term.Restore(fd, state) }
			ask = picturesWanted()
		}
	}
	t.resize()
	// The alternate screen, with the mouse wheel sent as arrow keys so it moves the cursor, which
	// scrolls a tall page.
	if t.inline {
		fmt.Fprint(t.out, "\x1b[?25l")
	} else {
		fmt.Fprint(t.out, "\x1b[?1049h\x1b[?1007h\x1b[?25l")
	}
	t.winch = make(chan os.Signal, 1)
	signal.Notify(t.winch, syscall.SIGWINCH)
	// In raw mode ctrl+c is a key. A signal from elsewhere still gives the terminal back.
	t.stopped = make(chan os.Signal, 1)
	signal.Notify(t.stopped, syscall.SIGTERM, syscall.SIGHUP)
	go func(stopped chan os.Signal) {
		if _, ok := <-stopped; ok {
			t.giveBack()
			os.Exit(130)
		}
	}(t.stopped)
	answered := make(chan struct{})
	if ask {
		t.answered = answered
		fmt.Fprint(t.out, graphicsQuery)
	}
	go t.pump()
	if ask {
		t.showPictures(answered)
	}
}

// showPictures waits a moment for the terminal to answer whether it takes pictures, and sends them if it
// does. One that answers late, or not at all, gets the symbols.
func (t *tui) showPictures(answered chan struct{}) {
	select {
	case <-answered:
	case <-time.After(300 * time.Millisecond):
	}
	t.mu.Lock()
	ok := t.graphicsOK
	t.mu.Unlock()
	if ok && sendPictures(t.out) == nil {
		picturesMu.Lock()
		picturesOn = true
		picturesMu.Unlock()
	}
}

func (t *tui) resize() {
	if out, ok := t.out.(*os.File); ok {
		if w, h, err := term.GetSize(int(out.Fd())); err == nil && w > 0 && h > 0 {
			t.cols, t.rows = w, h
		}
	}
}

// pump reads the terminal for as long as it lasts, so a page waiting on something else still hears esc.
func (t *tui) pump() {
	buf := make([]byte, 1024)
	for {
		n, err := t.in.Read(buf)
		t.mu.Lock()
		keys, partial, graphicsOK, answered := terminalAnswers(t.partial, buf[:n])
		t.partial = partial
		t.graphicsOK = t.graphicsOK || graphicsOK
		if answered && t.answered != nil {
			close(t.answered)
			t.answered = nil
		}
		t.queue = append(t.queue, parseKeys(keys)...)
		t.eof = t.eof || err != nil
		t.mu.Unlock()
		select {
		case t.wake <- struct{}{}:
		default:
		}
		if err != nil {
			return
		}
	}
}

// nextKey waits for a key, drawing the page again when the terminal is resized. Once the terminal is
// gone every key is "eof".
func (t *tui) nextKey() keyPress {
	for {
		t.mu.Lock()
		if len(t.queue) > 0 {
			k := t.queue[0]
			t.queue = t.queue[1:]
			t.mu.Unlock()
			return k
		}
		eof := t.eof
		t.mu.Unlock()
		if eof {
			return keyPress{name: "eof"}
		}
		select {
		case <-t.wake:
		case <-t.winch:
			t.resize()
			t.draw()
		}
	}
}

// refresh draws a waiting page again now, for work that has something new to show.
func (t *tui) refresh() {
	select {
	case t.wake <- struct{}{}:
	default:
	}
}

// leaving takes the keys typed while a page waits for something, or while no page is up, and reports
// whether one of them leaves. The rest are dropped: an enter pressed while waiting must not answer the
// next page, which nobody has read yet. A terminal that went away is noticed by the next page; what is running
// finishes first.
func (t *tui) leaving() nav {
	t.mu.Lock()
	typed := t.queue
	t.queue = nil
	t.mu.Unlock()
	for _, k := range typed {
		switch k.name {
		case "esc":
			return navBack
		case "ctrl-c":
			return navQuit
		}
	}
	return navStay
}

func (t *tui) giveBack() {
	if t.restore != nil {
		t.restore()
		t.restore = nil
	}
	if t.inline {
		// The pages stay in the scrollback, and so do the pictures on them.
		fmt.Fprint(t.out, "\x1b[?25h")
		return
	}
	fmt.Fprint(t.out, "\x1b[?25h\x1b[?1007l\x1b[?1049l")
	picturesMu.Lock()
	if picturesOn {
		forgetPictures(t.out)
		picturesOn = false
	}
	picturesMu.Unlock()
}

// close returns to the normal screen and leaves the checklist there.
func (t *tui) close() {
	if !t.opened {
		return
	}
	t.opened = false
	signal.Stop(t.winch)
	signal.Stop(t.stopped)
	close(t.stopped)
	if t.inline && t.live > 0 {
		fmt.Fprint(t.out, "\r\n")
	}
	t.giveBack()
	for _, line := range slices.Concat(t.entries(t.cols - 2)...) {
		fmt.Fprintln(t.out, line)
	}
	for _, line := range t.after {
		fmt.Fprintln(t.out, line)
	}
}

// step records something setup answered or changed. A step recorded again under the same key replaces
// the earlier one, so going back over a question never leaves two answers.
func (t *tui) step(key, text string) {
	for i, s := range t.done {
		if s.key == key {
			t.done[i].text = text
			return
		}
	}
	t.done = append(t.done, tuiStep{key, text})
}

// unstep takes back a step that was gone back over.
func (t *tui) unstep(key string) {
	for i, s := range t.done {
		if s.key == key {
			t.done = append(t.done[:i], t.done[i+1:]...)
			return
		}
	}
}

// entries are the checklist's entries, each wrapped to width.
func (t *tui) entries(width int) [][]string {
	var entries [][]string
	for _, s := range t.done {
		if !strings.HasPrefix(s.text, "✗ ") {
			s.text = "✓ " + s.text
		}
		entries = append(entries, checkLines(s.text, width))
	}
	return entries
}

// checkLines is one checklist entry, "✓ done" or "✗ failed: why", wrapped under itself.
func checkLines(entry string, width int) []string {
	mark, text, _ := strings.Cut(entry, " ")
	color := ansiGreen
	if mark == "✗" {
		color = ansiRed
	}
	var lines []string
	for i, l := range wrapWords(text, max(width-4, 20)) {
		if i > 0 {
			lines = append(lines, "    "+l)
			continue
		}
		lines = append(lines, "  "+color+mark+ansiReset+" "+l)
	}
	return lines
}

// run shows a page until a key sends setup somewhere else. Only keys pressed once the page is up
// answer it: whatever was typed while setup was busy between pages is dropped, as on a waiting page.
func (t *tui) run(p page) nav {
	t.open()
	t.show = p.lines
	if t.leaving() == navQuit {
		return navQuit
	}
	for {
		t.draw()
		k := t.nextKey()
		switch k.name {
		case "ctrl-c", "eof":
			return navQuit
		case "esc":
			return navBack
		}
		if n := p.key(k); n != navStay {
			return n
		}
	}
}

// wait shows a page with a spinner while work runs. esc and ctrl+c cancel the work's context and
// return once it has stopped; err is then the context's.
func (t *tui) wait(body func(frame string, width int) []string, work func(ctx context.Context) error) (nav, error) {
	t.open()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- work(ctx) }()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	frames := spinnerFrames
	if t.inline {
		frames = flowFrames
	}
	for i := 0; ; i++ {
		frame := frames[i%len(frames)]
		t.show = func(width int) []string { return body(frame, width) }
		t.draw()
		select {
		case err := <-done:
			// The page as the work left it, before the next one draws over it.
			t.draw()
			return navNext, err
		case <-tick.C:
		case <-t.winch:
			t.resize()
		case <-t.wake:
		}
		if n := t.leaving(); n != navStay {
			cancel()
			return n, <-done
		}
	}
}

// The layout: a frame around the whole screen, in three parts. A header has the mark over what setup
// is doing, and beside it, once there is any, what it has done so far; the page sits under that, two
// cells in; and the page's keys have the frame's last row to themselves.
const pageMargin = "  "

const (
	// lockupRows is how tall a terminal has to be for the header to sit over a page; a shorter one
	// gets the title in the frame's top edge alone, and the rows go to the page.
	lockupRows = 30
	// headerProgress is the narrowest the header's column of what is done gets beside the mark; a
	// narrower terminal has the mark alone, and the checklist over the page.
	headerProgress = 32
	// footerRows is how tall a terminal has to be for a rule over the keys and a blank row over the page.
	footerRows = 14
)

// draw lays the page out for the terminal's size and writes it from the top of the screen. Raw mode
// turns off output processing, so lines end in \r\n. Every row of the terminal is written, and no line
// runs past its edge.
func (t *tui) draw() {
	if t.show == nil {
		return
	}
	if t.inline {
		t.paint(t.show(max(t.cols-1, 20)))
		return
	}
	inner := max(t.cols-2, 1) // between the frame's sides
	width := max(inner-2*len(pageMargin), 1)
	page := t.show(width)
	// The keys go to the foot of the frame.
	var keys []string
	if n := len(page); n > 1 && strings.Contains(page[n-1], keysMark) {
		keys, page = []string{page[n-1]}, page[:n-1]
		for len(page) > 0 && strings.TrimSpace(stripANSI(page[len(page)-1])) == "" {
			page = page[:len(page)-1]
		}
	}
	roomy := t.rows >= footerRows
	fixed := 2 + len(keys) // the frame's top and bottom, and the keys
	if roomy {
		fixed++ // a blank row over the page
		if len(keys) > 0 {
			fixed++ // a rule over the keys
		}
	}
	left := markWidth(dariLogo) + 8 // the header's column with the mark
	header := t.rows >= lockupRows || t.hero && fixed+headerRows+1+len(page) <= t.rows
	progress := 0 // the width of the header's column of what is done
	if header {
		fixed += headerRows + 1
		// Before anything is done the mark has the header to itself.
		if len(t.done) > 0 && inner-left-1 >= headerProgress {
			progress = inner - left - 1
		}
	}
	room := max(t.rows-fixed, 0)
	body := page
	if progress == 0 {
		body = append(t.checklistFor(width, room-len(page)), page...)
	}
	// A page too tall scrolls with its keys back under it, where scrollToFocus expects them, so it
	// holds no line of the page in place but one the page pins. The keys and the blank over them
	// come off again: the frame has its own rule there.
	if len(keys) > 0 && len(body) > room {
		body = scrollToFocus(append(slices.Clone(body), "", keys[0]), room+2)
		body = body[:len(body)-2]
	} else {
		body = scrollToFocus(body, room)
	}
	body = append(body, make([]string, max(room-len(body), 0))...)[:room]

	gray := func(s string) string { return ansiGray + s + ansiReset }
	// rule is a run of the frame's edge with a label set into its start.
	rule := func(cells int, label string) string {
		if label = clipANSI(label, cells-4); cells < 8 || label == "" {
			return strings.Repeat("─", max(cells, 0))
		}
		return "─ " + ansiReset + label + ansiReset + ansiGray + " " + strings.Repeat("─", cells-3-visibleWidth(label))
	}
	// row is a line between the frame's sides. Its right side is set at the terminal's last column
	// whatever the line's width came to, so a character this terminal draws wider than was counted
	// does not push the frame out of line.
	row := func(line string) string {
		return gray("│") + line + ansiReset + "\x1b[K" + fmt.Sprintf("\x1b[%dG", t.cols) + gray("│")
	}
	name := ansiBold + "Context Drop" + ansiReset
	var lines []string
	switch {
	case progress > 0:
		lines = append(lines, gray("╭"+rule(left, name)+ansiGray+"┬"+rule(progress, ansiBold+"Progress")+"╮"))
		done := append([]string{""}, t.checklistFor(progress-2, headerRows-1)...)
		for i, l := range t.headerMark(left) {
			if i < len(done) {
				l += gray("│") + clipANSI(done[i], progress)
			} else {
				l += gray("│")
			}
			lines = append(lines, row(l))
		}
		lines = append(lines, gray("├"+strings.Repeat("─", left)+"┴"+strings.Repeat("─", progress)+"┤"))
	case header:
		lines = append(lines, gray("╭"+rule(inner, name)+"╮"))
		for _, l := range t.headerMark(inner) {
			lines = append(lines, row(l))
		}
		lines = append(lines, gray("├"+strings.Repeat("─", inner)+"┤"))
	default:
		lines = append(lines, gray("╭"+rule(inner, name+ansiGray+" · "+t.subtitle)+"╮"))
	}
	if roomy {
		lines = append(lines, row(""))
	}
	for _, l := range body {
		lines = append(lines, row(pageMargin+clipANSI(l, width)))
	}
	if len(keys) > 0 {
		if roomy {
			lines = append(lines, gray("├"+strings.Repeat("─", inner)+"┤"))
		}
		lines = append(lines, row(pageMargin+clipANSI(keys[0], width)))
	}
	lines = append(lines, gray("╰"+strings.Repeat("─", inner)+"╯"))
	// Nothing is erased after a row's last cell: there the cursor still sits on that cell, and erasing
	// from it would take the frame's side.
	_, _ = io.WriteString(t.out, "\x1b[H"+strings.Join(lines, "\r\n"))
}

// headerRows is how many rows the header takes between the frame's top and the rule under it.
var headerRows = len(dariLogo) + 4

// headerMark is the header's column with the mark, cells wide: the mark at its middle, and under it
// what setup is doing.
func (t *tui) headerMark(cells int) []string {
	center := func(s string) string {
		s = clipANSI(s, cells)
		pad := cells - visibleWidth(s)
		return strings.Repeat(" ", pad/2) + s + ansiReset + strings.Repeat(" ", pad-pad/2)
	}
	lines := []string{center("")}
	for _, l := range markRows(dariLogo) {
		lines = append(lines, center(l))
	}
	return append(lines, center(""), center(ansiGray+t.subtitle), center(""))
}

// checklistFor is the checklist over a page with room rows to spare: all of it when it fits, else its
// latest entries under a line saying how many came before. The page comes first, so with no room
// there is no checklist.
func (t *tui) checklistFor(width, room int) []string {
	entries := t.entries(width)
	total := len(slices.Concat(entries...))
	if total == 0 {
		return nil
	}
	room-- // the blank line under it
	skipped := 0
	for total > room && len(entries) > 0 {
		if skipped == 0 {
			room-- // the line that says so
		}
		total -= len(entries[0])
		entries = entries[1:]
		skipped++
	}
	if room < 1 {
		return nil
	}
	var lines []string
	if skipped > 0 {
		lines = append(lines, fmt.Sprintf("  %s✓ %d earlier%s", ansiGray, skipped, ansiReset))
	}
	for _, e := range entries {
		lines = append(lines, e...)
	}
	return append(lines, "")
}

// focusMark marks the lines scrolling keeps in view: what is under the cursor. It is an escape sequence
// that shows nothing.
const focusMark = "\x1b[28m"

// pinMark marks a line scrolling keeps at the bottom with the keys: what a checklist would submit.
// It too is an escape sequence that shows nothing.
const pinMark = "\x1b[29m"

// keysMark marks a page's line of keys, which goes to the foot of the screen. It too shows nothing.
const keysMark = "\x1b[27m"

func focused(line string, on bool) string {
	if on {
		return line + focusMark
	}
	return line
}

// scrollToFocus fits a page taller than rows by showing the part around the marked lines, keeping its
// last lines (the key hints, and a pinned line above them) and saying whether more is above and below.
func scrollToFocus(page []string, rows int) []string {
	if rows < 4 || len(page) <= rows {
		return page
	}
	// The keys at the bottom stay put: the lines after the last blank one.
	split := len(page) - 1
	for i := len(page) - 1; i > 0 && i >= len(page)-4; i-- {
		if strings.TrimSpace(stripANSI(page[i])) == "" {
			split = i + 1
			break
		}
	}
	// So does a line the page pins above them, where three lines of the list fit besides. On a shorter
	// terminal that line scrolls with the list, so what is under the cursor always stays in view.
	for i := split - 1; i > 0 && i >= len(page)-6; i-- {
		if strings.Contains(page[i], pinMark) {
			if rows-2-(len(page)-i) >= 3 {
				split = i
			}
			break
		}
	}
	body, keys := page[:split], page[split:]
	// One blank line parts the list from what stays put, whether or not more is below.
	for len(body) > 0 && strings.TrimSpace(stripANSI(body[len(body)-1])) == "" {
		body = body[:len(body)-1]
	}
	// The room for the list: the rows less the line saying more is above, that blank line, and the keys.
	room := rows - 2 - len(keys)
	if room < 1 {
		return page[len(page)-rows:]
	}
	first, last := -1, -1
	for i, line := range body {
		if strings.Contains(line, focusMark) {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	// The list's last line of room says more is below, unless the rest of the list fits there, or it is
	// the only line there is.
	window := max(room-1, 1)
	start := 0
	if first >= 0 {
		start = min(max(last+2-window, 0), first)
	}
	start = max(min(start, len(body)-window), 0)
	above := ""
	if start+room >= len(body) {
		window, start = room, max(len(body)-room, 0)
	}
	if start == 0 {
		// Nothing is above, so the line that would say so goes to the list: a page at its top starts
		// right under the title, as one that fits does.
		if len(body) <= room+1 {
			return append(append(body, ""), keys...)
		}
		shown := append(slices.Clone(body[:room]), ansiGray+"  ↓ more"+ansiReset)
		return append(append(shown, ""), keys...)
	}
	above = ansiGray + "  ↑ more" + ansiReset
	shown := append([]string{above}, body[start:min(start+window, len(body))]...)
	if start+window < len(body) && window < room {
		shown = append(shown, ansiGray+"  ↓ more"+ansiReset)
	}
	return append(append(shown, ""), keys...)
}

var ansiSequence = regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]|\x1b\\][^\x1b]*\x1b\\\\")

func stripANSI(s string) string { return ansiSequence.ReplaceAllString(s, "") }

// visibleWidth counts the cells a styled line takes.
// A combining mark takes no cell of its own, which counts the marks under a picture's placeholder cells
// (icons.go) right.
func visibleWidth(s string) int {
	n := 0
	for _, r := range stripANSI(s) {
		if !unicode.Is(unicode.Mn, r) {
			n++
		}
	}
	return n
}

func padRight(s string, width int) string {
	return s + strings.Repeat(" ", max(width-visibleWidth(s), 0))
}

// clipANSI cuts a styled line to width cells, keeping its escape sequences.
func clipANSI(line string, width int) string {
	if width <= 0 || visibleWidth(line) <= width {
		return line
	}
	var out strings.Builder
	visible := 0
	kept := false
	for i := 0; i < len(line); {
		if loc := ansiSequence.FindStringIndex(line[i:]); loc != nil && loc[0] == 0 {
			out.WriteString(line[i : i+loc[1]])
			i += loc[1]
			continue
		}
		r, size := utf8.DecodeRuneInString(line[i:])
		switch {
		case unicode.Is(unicode.Mn, r):
			// A combining mark goes with the character before it, kept or not.
			if kept {
				out.WriteRune(r)
			}
		case visible < width:
			out.WriteRune(r)
			visible++
			kept = true
		default:
			kept = false
		}
		i += size
	}
	return out.String()
}

// wrapWords breaks text into lines of at most width cells, at its spaces.
func wrapWords(text string, width int) []string {
	var lines []string
	line := ""
	for _, word := range strings.Fields(text) {
		if line != "" && visibleWidth(line)+1+visibleWidth(word) > width {
			lines = append(lines, line)
			line = word
			continue
		}
		if line != "" {
			line += " "
		}
		line += word
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}

// Every page has the same shape:
//
//	◆ Title
//	  what it is about, in gray, wrapped to the page
//
//	  the page's body: options, an input, a code
//	  a red line saying what went wrong, when something did
//
//	  key hints

// measure is how wide running text is set in a page this wide: never so wide that it is hard to read.
func measure(width int) int { return max(min(width, 78), 20) }

// pageHead is a page's title and the gray lines under it. A detail that starts with two spaces is
// something to copy, a command or a link: it stands out, and breaks only where the page ends.
func pageHead(title string, details []string, width int) []string {
	lines := []string{ansiMint + "◆" + ansiReset + " " + ansiBold + title + ansiReset}
	for _, d := range details {
		switch {
		case d == "":
			lines = append(lines, "")
		case strings.HasPrefix(d, "  "):
			for rest := []rune(strings.TrimSpace(d)); len(rest) > 0; {
				n := min(len(rest), max(width-2, 20))
				lines = append(lines, "  "+ansiCyan+string(rest[:n])+ansiReset)
				rest = rest[n:]
			}
		default:
			for _, l := range wrapWords(d, measure(width-2)) {
				lines = append(lines, "  "+ansiGray+l+ansiReset)
			}
		}
	}
	return lines
}

// hintLine is a page's keys on one line, each key bright and what it does gray.
func hintLine(hints ...string) string {
	parts := make([]string, len(hints))
	for i, hint := range hints {
		key, what, _ := strings.Cut(hint, " ")
		parts[i] = ansiReset + ansiBold + key + ansiReset + ansiGray + " " + what
	}
	return "  " + ansiGray + strings.Join(parts, " · ") + ansiReset + keysMark
}

// withHint ends a page with one blank line and its key hints.
func withHint(lines []string, problem string, hints ...string) []string {
	for len(lines) > 0 && strings.TrimSpace(stripANSI(lines[len(lines)-1])) == "" {
		lines = lines[:len(lines)-1]
	}
	if problem != "" {
		lines = append(lines, "")
		for _, l := range wrapWords(problem, 74) {
			lines = append(lines, "  "+ansiRed+l+ansiReset)
		}
	}
	return append(lines, "", hintLine(hints...))
}

func cursorMark(on bool) string {
	if on {
		return ansiMint + "❯ " + ansiReset
	}
	return "  "
}

// infoPage says something and waits for enter: the welcome, and the last look before setup changes
// anything.
type infoPage struct {
	title   string
	details []string
	// body is drawn as it is, under the details.
	body func(width int) []string
	// button is what enter does, like "Get Started".
	button, esc string
}

func (p *infoPage) lines(width int) []string {
	lines := pageHead(p.title, p.details, width)
	if p.body != nil {
		lines = append(append(lines, ""), p.body(width)...)
	}
	lines = append(lines, "", focused(cursorMark(true)+ansiBold+ansiMint+p.button+" →"+ansiReset, true))
	return withHint(lines, "", "enter "+strings.ToLower(p.button), "esc "+firstNonEmptyString(p.esc, "back"))
}

func (p *infoPage) key(k keyPress) nav {
	if k.name == "enter" {
		return navNext
	}
	return navStay
}

// option is one line of a choice page.
type option struct {
	label string
	// note follows the label in green, like "Recommended"; desc explains the option on the lines under it.
	note, desc string
}

// choicePage asks one question. Arrows and enter choose, as does typing an option's number.
type choicePage struct {
	title   string
	details []string
	options []option
	cursor  int
	// problem is a red line under the options: why the last choice did not work.
	problem string
	// esc names what esc does here: "back", or "quit" on setup's first page.
	esc string
}

func (p *choicePage) lines(width int) []string {
	lines := append(pageHead(p.title, p.details, width), "")
	// One line an option: its label, then its note and desc in a column after the longest label.
	left := 0
	for _, o := range p.options {
		left = max(left, utf8.RuneCountInString(o.label))
	}
	for i, o := range p.options {
		number := fmt.Sprintf("[%d]", i+1)
		label := number + " " + o.label
		if i == p.cursor {
			label = ansiMint + number + ansiReset + " " + ansiBold + o.label + ansiReset
		}
		line := cursorMark(i == p.cursor) + label
		if o.note != "" || o.desc != "" {
			line += strings.Repeat(" ", left-utf8.RuneCountInString(o.label)+3)
		}
		if o.note != "" {
			line += ansiGreen + o.note + ansiReset
		}
		if o.desc != "" {
			line += ansiGray + o.desc + ansiReset
		}
		lines = append(lines, focused(line, i == p.cursor))
	}
	return withHint(lines, p.problem, "↑↓ move", "enter confirm", "esc "+firstNonEmptyString(p.esc, "back"))
}

func (p *choicePage) key(k keyPress) nav {
	switch {
	case k.name == "up" || k.text == "k":
		p.cursor = (p.cursor + len(p.options) - 1) % len(p.options)
	case k.name == "down" || k.text == "j" || k.name == "tab":
		p.cursor = (p.cursor + 1) % len(p.options)
	case k.name == "enter":
		return navNext
	case k.text != "" && k.text[0] >= '1' && int(k.text[0]-'1') < len(p.options):
		p.cursor = int(k.text[0] - '1')
		return navNext
	}
	return navStay
}

// inputPage asks for one line of text.
type inputPage struct {
	title   string
	details []string
	value   []rune
	// placeholder shows, dimmed, while nothing is typed.
	placeholder string
	masked      bool
	// validate says what is wrong with what was typed, for the page to show; "" when nothing is.
	validate func(string) string
	problem  string
	// esc is what esc does, for the key hints: "back" unless the page says otherwise.
	esc string
}

func (p *inputPage) text() string { return strings.TrimSpace(string(p.value)) }

func (p *inputPage) lines(width int) []string {
	lines := append(pageHead(p.title, p.details, width), "")
	shown := string(p.value)
	if p.masked {
		shown = strings.Repeat("•", len(p.value))
	}
	// A value too long for the page shows its end, where typing happens.
	if room := max(width-6, 8); len([]rune(shown)) > room {
		r := []rune(shown)
		shown = ansiGray + "…" + ansiReset + ansiCyan + string(r[len(r)-room+1:])
	}
	field := ansiCyan + shown + ansiReset + ansiMint + "▏" + ansiReset
	if len(p.value) == 0 && p.placeholder != "" {
		field = ansiMint + "▏" + ansiReset + ansiDim + p.placeholder + ansiReset
	}
	lines = append(lines, focused(cursorMark(true)+field, true))
	return withHint(lines, p.problem, "enter confirm", "esc "+firstNonEmptyString(p.esc, "back"))
}

func (p *inputPage) key(k keyPress) nav {
	switch k.name {
	case "text":
		p.value = append(p.value, []rune(k.text)...)
		p.problem = ""
	case "backspace":
		if len(p.value) > 0 {
			p.value = p.value[:len(p.value)-1]
		}
	case "ctrl-u":
		p.value = nil
	case "enter":
		if p.validate != nil {
			if p.problem = p.validate(p.text()); p.problem != "" {
				return navStay
			}
		}
		return navNext
	}
	return navStay
}

// checkItem is one line of a checklist page.
type checkItem struct {
	// heading starts a group with a bold title above this item.
	heading string
	// agent is the harness whose mark is drawn between the box and the label (agentMark).
	agent, label string
	// note follows the label in gray.
	note    string
	checked bool
	// was is whether the item was checked when the page opened, for a page that counts changes.
	was bool
	// locked items show their state and cannot be changed; action items do something on enter instead
	// of being checked, like "Add a folder".
	locked, action bool
	// uncounted items are options beside the list, like what to give the harnesses: the page's count of
	// what tab submits leaves them out.
	uncounted bool
}

// checkPage is a list to check off. enter acts on the line under the cursor and never leaves the page
// for the next: it checks or unchecks an item (as do space and x), and runs an action item, which
// picked then names. tab submits the page from any line.
type checkPage struct {
	title   string
	details []string
	items   []*checkItem
	cursor  int
	// noun names what the items are, like "Agent": the page then says above its keys what tab submits,
	// like "Submit 3 Agents". Without it that line has the page's verb alone.
	noun string
	// changes makes that line count the items whose box is not as the page opened, in place of the
	// ones checked: for a page of things that are on or off already, like "Save 2 Changes".
	changes bool
	// changed is called after a line is checked or unchecked, on a page whose lines depend on each other.
	changed func()
	// below draws under the list: what the checked items add up to.
	below   func(width int) []string
	problem string
	// confirm is what tab does and leaves what esc does, for the key hints.
	confirm, leaves string
	picked          int
}

func (p *checkPage) lines(width int) []string {
	lines := pageHead(p.title, p.details, width)
	labelWidth := 0
	for _, it := range p.items {
		labelWidth = max(labelWidth, visibleWidth(it.label))
	}
	for i, it := range p.items {
		switch {
		case it.heading != "":
			lines = append(lines, "", "  "+ansiBold+it.heading+ansiReset)
		case i == 0, it.action && !p.items[i-1].action:
			// A line that does something stands apart from the ones to check.
			lines = append(lines, "")
		}
		label := padRight(it.label, labelWidth)
		on := i == p.cursor
		switch {
		case on:
			label = ansiBold + label + ansiReset
		case !it.checked && !it.action:
			label = ansiGray + label + ansiReset
		}
		line := cursorMark(on) + checkBox(it) + " "
		if m := agentMark(it.agent); m != "" {
			line += m
		}
		line += label
		if room := width - visibleWidth(line) - 2; it.note != "" && room > 8 {
			// A note too long for the line ends in an ellipsis: what matters is at its start.
			line += "  " + ansiGray + truncateRunes(it.note, room) + ansiReset
		}
		lines = append(lines, focused(strings.TrimRight(line, " "), on))
	}
	if p.below != nil {
		if more := p.below(width); len(more) > 0 {
			lines = append(append(lines, ""), more...)
		}
	}
	// What tab would submit now, under the list.
	lines = append(lines, "", "  "+ansiBold+ansiMint+p.submitLabel()+" →"+ansiReset+ansiGray+"  tab"+ansiReset+pinMark)
	enter := "enter select"
	if len(p.items) == 0 {
		enter = ""
	} else if it := p.items[p.cursor]; it.action {
		enter = "enter " + strings.ToLower(strings.TrimSuffix(it.label, "…"))
	} else if it.locked {
		enter = ""
	}
	hints := []string{"↑↓ move", enter, "tab " + p.verb(), "esc " + firstNonEmptyString(p.leaves, "back")}
	return withHint(lines, p.problem, slices.DeleteFunc(hints, func(h string) bool { return h == "" })...)
}

// verb is what tab does on the page: "submit", or the page's own word for it.
func (p *checkPage) verb() string { return firstNonEmptyString(p.confirm, "submit") }

// submitLabel says what tab would submit now, like "Submit 3 Agents": the
// page's verb and how many of its items are checked, or on a page that counts changes how many are
// not as it opened. Uncounted items, and items the page cannot change, are left out. A page with no
// noun for its items has the verb alone.
func (p *checkPage) submitLabel() string {
	verb := p.verb()
	verb = strings.ToUpper(verb[:1]) + verb[1:]
	if p.noun == "" {
		return verb
	}
	n := 0
	for _, it := range p.items {
		switch {
		case it.action, it.uncounted, it.locked:
		case p.changes && it.checked != it.was, !p.changes && it.checked:
			n++
		}
	}
	noun := p.noun
	if n != 1 {
		noun += "s"
	}
	return verb + fmt.Sprintf(" %d ", n) + noun
}

// checkBox is an item's box, one cell: filled or empty. A line that cannot be checked or unchecked
// has no box: a plain check for one that is on whatever the page says, a plus for one that does
// something.
func checkBox(it *checkItem) string {
	switch {
	case it.action:
		return ansiMint + "+" + ansiReset
	case it.checked && it.locked:
		return ansiGreen + "✓" + ansiReset
	case it.checked:
		return ansiMint + "■" + ansiReset
	}
	return ansiGray + "□" + ansiReset
}

func (p *checkPage) key(k keyPress) nav {
	if k.name == "tab" || len(p.items) == 0 && k.name == "enter" {
		// With nothing to select, enter has only this to do.
		p.picked = -1
		return navNext
	}
	if len(p.items) == 0 {
		return navStay
	}
	switch it := p.items[p.cursor]; {
	case k.name == "up" || k.text == "k":
		p.cursor = (p.cursor + len(p.items) - 1) % len(p.items)
	case k.name == "down" || k.text == "j":
		p.cursor = (p.cursor + 1) % len(p.items)
	case k.name != "enter" && k.text != " " && k.text != "x":
	case it.action:
		p.picked = p.cursor
		return navNext
	case !it.locked:
		it.checked = !it.checked
		p.problem = ""
		if p.changed != nil {
			p.changed()
		}
	}
	return navStay
}

// The questions of the launcher and uploads wizard (`cdrop setup launcher`): each is one page,
// and leaves its answer in the checklist.

func (t *tui) choose(title, desc string, options []string, def int) (int, error) {
	p := &choicePage{title: title, cursor: def, esc: "cancel"}
	if desc != "" {
		p.details = []string{desc}
	}
	for _, o := range options {
		p.options = append(p.options, option{label: o})
	}
	if t.run(p) != navNext {
		return p.cursor, errAborted
	}
	t.step(title, title+"  "+ansiGray+options[p.cursor]+ansiReset)
	return p.cursor, nil
}

func (t *tui) ask(title, desc, def string, validate func(string) error) (string, error) {
	return t.askFor(title, desc, def, validate, false)
}

func (t *tui) secret(title, desc string, validate func(string) error) (string, error) {
	return t.askFor(title, desc, "", validate, true)
}

func (t *tui) askFor(title, desc, def string, validate func(string) error, masked bool) (string, error) {
	p := &inputPage{title: title, value: []rune(def), masked: masked, esc: "cancel"}
	if validate != nil {
		p.validate = func(v string) string {
			if err := validate(v); err != nil {
				return err.Error()
			}
			return ""
		}
	}
	if desc != "" {
		p.details = []string{desc}
	}
	if t.run(p) != navNext {
		return "", errAborted
	}
	shown := p.text()
	if masked {
		// A few dots, however long the secret: a key's length is nobody's business, and a long one fills the screen.
		shown = strings.Repeat("•", min(len([]rune(shown)), 8))
	}
	t.step(title, title+"  "+ansiGray+shown+ansiReset)
	return p.text(), nil
}

func (t *tui) confirm(title, desc string, def bool) (bool, error) {
	cur := 1
	if def {
		cur = 0
	}
	i, err := t.choose(title, desc, []string{"Yes", "No"}, cur)
	return i == 0, err
}

// note leaves a line under the checklist.
func (t *tui) note(text string) {
	t.after = append(t.after, strings.Split(text, "\n")...)
}

func (t *tui) runWork(title string, work func() error) error {
	_, err := t.wait(func(frame string, width int) []string {
		return append(pageHead(title, nil, width), "", "  "+ansiMint+frame+ansiReset+" "+ansiGray+"working…"+ansiReset)
	}, func(context.Context) error { return work() })
	if err != nil {
		t.step(title, "✗ "+title+": "+oneLine(err))
	} else {
		t.step(title, title)
	}
	return err
}
