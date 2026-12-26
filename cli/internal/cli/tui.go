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

// Setup's screens are a conversation in the terminal's own scrollback: one question at a time, each
// left as its question and answer once answered, and all of it still there when setup ends.

const (
	ansiReset = "\x1b[0m"
	ansiBold  = "\x1b[1m"
	// ansiMint is the one accent, as on the console: the prompt's mark, the cursor, what is chosen.
	ansiMint   = "\x1b[38;5;121m"
	ansiCyan   = "\x1b[38;5;117m"
	ansiGreen  = "\x1b[38;5;114m"
	ansiGray   = "\x1b[38;5;245m"
	ansiSilver = "\x1b[38;5;250m"
	ansiRed    = "\x1b[38;5;203m"
)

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

// tui is setup at a terminal. It holds raw mode from its first page until close, and draws under what
// the terminal already shows.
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
	// done is what setup has answered and changed so far: shown above each page, and left on the
	// screen at the end.
	done []tuiStep
	// outro is a box of lines to end on, under outroTitle: where things stand and what to run next. end
	// is the word beside the corner that closes the line down the left edge, like "Done."; after is
	// printed under that once the terminal is given back.
	outroTitle string
	outro      []string
	end        string
	after      []string
	show       func(width int) []string
	// frame is the spinner's turn while a page waits, which is that page's mark.
	frame string
	// live is how many rows the last paint took: the next one starts that far up.
	live int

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

// tuiStep is something setup answered or did: text says what, and more, under it, how it came out. A
// text that starts with ✗ is something that failed.
type tuiStep struct {
	key, text string
	more      []string
}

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
	// The terminal's cursor is hidden: a page shows where it is itself.
	fmt.Fprint(t.out, "\x1b[?25l")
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
	// What was drawn stays on the screen, and so do the pictures on it.
	fmt.Fprint(t.out, "\x1b[?25h")
}

// close leaves what setup did on the screen: the heading, every answer, the box to end on when there is
// one, and the corner that ends the line.
func (t *tui) close() {
	if !t.opened {
		return
	}
	t.opened = false
	signal.Stop(t.winch)
	signal.Stop(t.stopped)
	close(t.stopped)
	lines := t.head()
	for _, s := range t.done {
		lines = append(lines, s.lines(t.width())...)
	}
	if t.outroTitle != "" {
		lines = append(lines, flowNote(t.outroTitle, t.outro)...)
	}
	end := ansiGray + "└" + ansiReset
	if t.end != "" {
		end += "  " + t.end
	}
	t.show = nil
	t.paint(append(lines, flowEdge, end))
	fmt.Fprint(t.out, "\r\n")
	t.giveBack()
	for _, line := range t.after {
		fmt.Fprintln(t.out, line)
	}
}

// step records something setup answered or changed. A step recorded again under the same key replaces
// the earlier one, so going back over a question never leaves two answers.
func (t *tui) step(key, text string, more ...string) {
	for i, s := range t.done {
		if s.key == key {
			t.done[i].text, t.done[i].more = text, more
			return
		}
	}
	t.done = append(t.done, tuiStep{key, text, more})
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

// run shows a page until a key sends setup somewhere else. Only keys pressed once the page is up
// answer it: whatever was typed while setup was busy between pages is dropped, as on a waiting page.
func (t *tui) run(p page) nav {
	t.open()
	t.show, t.frame = p.lines, ""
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
	defer func() { t.frame = "" }()
	for i := 0; ; i++ {
		frame := flowFrames[i%len(flowFrames)]
		t.frame, t.show = frame, func(width int) []string { return body(frame, width) }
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

// The layout. Setup is a conversation in the terminal's own scrollback, under what was there: nothing
// takes over the screen. Everything hangs off one line down the left edge:
//
//	┌  Context Drop
//	│  what this is doing
//	│
//	◇  Something answered
//	│  the answer
//	│
//	◆  The question now
//	│
//	│  ● an answer
//	│  ○ another
//	│
//	│  the keys
//	└
//
// The heading, what was answered so far, and the page showing are drawn again in place for every key, so
// going back over a question takes its answer off the screen. When setup ends they stay where they are.

// gutter is how many cells the line down the left edge takes, with the two after it.
const gutter = 3

const ansiYellow = "\x1b[38;5;221m"

var (
	flowEdge = ansiGray + "│" + ansiReset
	// flowFrames are the turns of the mark of a page that waits.
	flowFrames = []string{"◒", "◐", "◓", "◑"}
)

// width is how wide a page's lines may be, beside the line down the left edge. No line reaches the
// terminal's last cell, where it would wrap and the count of rows be wrong.
func (t *tui) width() int { return max(t.cols-1-gutter, 20) }

// draw lays out the heading, what was answered, and the page, and paints them over what it painted
// last. On a terminal too short for all of it the page comes first: it scrolls to the line under the
// cursor, and the oldest answers give way to a line saying how many there were.
func (t *tui) draw() {
	if t.show == nil {
		return
	}
	room := max(t.rows-1, 7)
	head := t.head()
	if room-len(head) < 7 {
		// A terminal this short has room for the page alone.
		head = nil
	}
	page := window(t.dress(t.show(t.width())), room-len(head))
	t.paint(slices.Concat(head, t.answers(room-len(head)-len(page)), page))
}

// head is the heading every screen starts with.
func (t *tui) head() []string {
	lines := []string{"", ansiGray + "┌" + ansiReset + "  " + ansiBold + "Context Drop" + ansiReset}
	if t.subtitle != "" {
		lines = append(lines, flowEdge+"  "+ansiGray+t.subtitle+ansiReset)
	}
	return lines
}

// lines are a step as it is kept on the screen: what was answered or done, and under it how.
func (s tuiStep) lines(width int) []string {
	mark, text := ansiGreen+"◇", s.text
	if rest, failed := strings.CutPrefix(text, "✗ "); failed {
		mark, text = ansiRed+"■", rest
	}
	lines := []string{flowEdge}
	for i, l := range wrapWords(text, width) {
		if i == 0 {
			lines = append(lines, mark+ansiReset+"  "+l+ansiReset)
		} else {
			lines = append(lines, flowEdge+"  "+l+ansiReset)
		}
	}
	for _, more := range s.more {
		for _, l := range wrapWords(more, width) {
			lines = append(lines, flowEdge+"  "+ansiGray+l+ansiReset)
		}
	}
	return lines
}

// answers are the steps so far in room rows: all of them when they fit, else the latest under a line
// saying how many came before.
func (t *tui) answers(room int) []string {
	var steps [][]string
	total := 0
	for _, s := range t.done {
		steps = append(steps, s.lines(t.width()))
		total += len(steps[len(steps)-1])
	}
	skipped := 0
	for total > room && len(steps) > 0 {
		if skipped == 0 {
			room -= 2 // the line that says so
		}
		total -= len(steps[0])
		steps = steps[1:]
		skipped++
	}
	var lines []string
	if skipped > 0 && room >= 0 {
		lines = append(lines, flowEdge, fmt.Sprintf("%s◇  %d earlier%s", ansiGray, skipped, ansiReset))
	}
	return append(lines, slices.Concat(steps...)...)
}

// problemMark marks a line saying what is wrong with an answer: the page it is on turns yellow. It is
// an escape sequence that shows nothing, as the marks below are.
const problemMark = "\x1b[25m"

// focusMark marks the lines scrolling keeps in view: what is under the cursor.
const focusMark = "\x1b[28m"

// keysMark marks a page's line of keys, which stays at its foot when the page scrolls.
const keysMark = "\x1b[27m"

func focused(line string, on bool) string {
	if on {
		return line + focusMark
	}
	return line
}

// dress sets a page beside the line down the left edge: its title after its mark, the rest under it,
// and a corner where it ends. The mark is a diamond, the spinner on a page that waits, and a warning
// on a page that says what is wrong with an answer, which is yellow down to its corner.
func (t *tui) dress(page []string) []string {
	for len(page) > 0 && strings.TrimSpace(stripANSI(page[len(page)-1])) == "" {
		page = page[:len(page)-1]
	}
	if len(page) == 0 {
		return nil
	}
	tint, mark := ansiMint, firstNonEmptyString(t.frame, "◆")
	if slices.ContainsFunc(page, func(l string) bool { return strings.Contains(l, problemMark) }) {
		tint, mark = ansiYellow, firstNonEmptyString(t.frame, "▲")
	}
	lines := []string{flowEdge, tint + mark + ansiReset + "  " + page[0]}
	for _, l := range page[1:] {
		if strings.TrimSpace(stripANSI(l)) == "" {
			lines = append(lines, tint+"│"+ansiReset)
			continue
		}
		lines = append(lines, tint+"│"+ansiReset+"  "+l)
	}
	return append(lines, tint+"└"+ansiReset)
}

// window fits a dressed page taller than room: its title stays at the top and its keys at the foot,
// and between them is the part of it around the line under the cursor, with a line saying so where
// more is above or below.
func window(page []string, room int) []string {
	if len(page) <= room {
		return page
	}
	// Its blank lines go before anything there is to read does.
	blank := func(l string) bool { return strings.TrimSpace(stripANSI(l)) == "│" }
	page = slices.Concat(page[:1], slices.DeleteFunc(slices.Clone(page[1:]), blank))
	if len(page) <= room {
		return page
	}
	top, foot := 2, 1
	if len(page) > 3 && strings.Contains(page[len(page)-2], keysMark) {
		foot = 2
	}
	space := room - top - foot
	if space < 3 {
		return page[max(len(page)-room, 0):]
	}
	body := page[top : len(page)-foot]
	first, last := -1, -1
	for i, l := range body {
		if strings.Contains(l, focusMark) {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	// The cursor's line is never the first or last shown where that one says more is beyond it.
	start := min(max(last-(space-2), 0), max(first-1, 0))
	start = max(min(start, len(body)-space), 0)
	shown := slices.Clone(body[start : start+space])
	if start > 0 {
		shown[0] = flowEdge + "  " + ansiGray + "↑ more" + ansiReset
	}
	if start+space < len(body) {
		shown[len(shown)-1] = flowEdge + "  " + ansiGray + "↓ more" + ansiReset
	}
	return slices.Concat(page[:top], shown, page[len(page)-foot:])
}

// paint draws lines over what it drew last: up to the first of those, then each line and nothing after
// it. Raw mode turns off output processing, so lines end in \r\n.
func (t *tui) paint(lines []string) {
	var b strings.Builder
	b.WriteString("\x1b[?2026h")
	if t.live > 1 {
		fmt.Fprintf(&b, "\x1b[%dA", t.live-1)
	}
	b.WriteString("\r")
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

// flowNote is a box of lines to read at the end, joined to the line down the left edge.
func flowNote(title string, body []string) []string {
	w := visibleWidth(title)
	for _, l := range body {
		w = max(w, visibleWidth(l))
	}
	gray := func(s string) string { return ansiGray + s + ansiReset }
	lines := []string{flowEdge, ansiGreen + "◇" + ansiReset + "  " + ansiBold + title + ansiReset + " " + gray(strings.Repeat("─", w+1-visibleWidth(title))+"╮")}
	for _, l := range append(append([]string{""}, body...), "") {
		lines = append(lines, flowEdge+"  "+padRight(l, w)+ansiReset+"  "+flowEdge)
	}
	return append(lines, gray("├"+strings.Repeat("─", w+4)+"╯"))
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

// Every page has the same shape, which draw sets beside the line down the left edge:
//
//	Title
//	what it is about, in gray, wrapped to the page
//	the page's body: options, an input, a code
//	a yellow line saying what went wrong, when something did
//	key hints

// measure is how wide running text is set in a page this wide: never so wide that it is hard to read.
func measure(width int) int { return max(min(width, 78), 20) }

// pageHead is a page's title and the gray lines under it. A detail that starts with two spaces is
// something to copy, a command or a link: it stands out, and breaks only where the page ends.
func pageHead(title string, details []string, width int) []string {
	lines := []string{ansiBold + title + ansiReset}
	for _, d := range details {
		switch {
		case d == "":
			lines = append(lines, "")
		case strings.HasPrefix(d, "  "):
			for rest := []rune(strings.TrimSpace(d)); len(rest) > 0; {
				n := min(len(rest), max(width, 20))
				lines = append(lines, ansiCyan+string(rest[:n])+ansiReset)
				rest = rest[n:]
			}
		default:
			for _, l := range wrapWords(d, measure(width)) {
				lines = append(lines, ansiGray+l+ansiReset)
			}
		}
	}
	return append(lines, "")
}

// hintLine is a page's keys on one line, each key bright and what it does gray.
func hintLine(hints ...string) string {
	var parts []string
	for _, hint := range hints {
		if hint == "" {
			continue
		}
		key, what, _ := strings.Cut(hint, " ")
		parts = append(parts, ansiSilver+key+ansiReset+ansiGray+" "+what)
	}
	return ansiGray + strings.Join(parts, ansiGray+" • ") + ansiReset + keysMark
}

// withHint ends a page with what is wrong with the last answer, when something is, and its key hints.
func withHint(lines []string, problem string, hints ...string) []string {
	for len(lines) > 1 && strings.TrimSpace(stripANSI(lines[len(lines)-1])) == "" {
		lines = lines[:len(lines)-1]
	}
	if problem != "" {
		lines = append(lines, "")
		for _, l := range wrapWords(problem, 74) {
			lines = append(lines, ansiYellow+l+ansiReset+problemMark)
		}
	}
	return append(lines, "", hintLine(hints...))
}

// infoPage says something and waits for enter: what a machine is set up with, and the last look before
// setup changes anything.
type infoPage struct {
	title   string
	details []string
	// body is drawn as it is, under the details.
	body func(width int) []string
	// button is what enter does, like "Set Up".
	button, esc string
}

func (p *infoPage) lines(width int) []string {
	lines := pageHead(p.title, p.details, width)
	if p.body != nil {
		lines = append(lines, p.body(width)...)
	}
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
	// note and desc follow the label, in a column of their own: "recommended", or what the option means.
	note, desc string
}

// choicePage asks one question. Arrows and enter choose, as does typing an option's number.
type choicePage struct {
	title   string
	details []string
	options []option
	cursor  int
	// across sets a short pair of answers on one line, like yes and no.
	across bool
	// problem is a yellow line under the options: why the last choice did not work.
	problem string
	// esc names what esc does here: "back", or "quit" on setup's first page.
	esc string
}

func (p *choicePage) lines(width int) []string {
	lines := pageHead(p.title, p.details, width)
	var row []string
	labels := 0
	for _, o := range p.options {
		labels = max(labels, visibleWidth(o.label))
	}
	for i, o := range p.options {
		line := ansiGray + "○ " + o.label + ansiReset
		if i == p.cursor {
			line = ansiMint + "●" + ansiReset + " " + o.label
		}
		if hint := strings.TrimSpace(o.note + " " + o.desc); hint != "" && !p.across {
			line += strings.Repeat(" ", labels-visibleWidth(o.label)+3) + ansiGray + hint + ansiReset
		}
		row = append(row, focused(line, i == p.cursor))
	}
	move := "↑↓ move"
	if p.across {
		row, move = []string{strings.Join(row, ansiGray+" / "+ansiReset)}, "←→ move"
	}
	return withHint(append(lines, row...), p.problem, move, "enter confirm", "esc "+firstNonEmptyString(p.esc, "back"))
}

func (p *choicePage) key(k keyPress) nav {
	switch {
	case k.name == "up" || k.name == "left" || k.text == "k":
		p.cursor = (p.cursor + len(p.options) - 1) % len(p.options)
	case k.name == "down" || k.name == "right" || k.text == "j" || k.name == "tab":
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
	lines := pageHead(p.title, p.details, width)
	shown := []rune(string(p.value))
	if p.masked {
		shown = []rune(strings.Repeat("•", len(p.value)))
	}
	// A value too long for the page shows its end, where typing happens.
	if room := max(width-2, 8); len(shown) > room {
		shown = append([]rune("…"), shown[len(shown)-room+1:]...)
	}
	// The caret is a cell in reverse: the terminal's own cursor is hidden.
	field := string(shown) + "\x1b[7m \x1b[27m"
	if len(p.value) == 0 && p.placeholder != "" {
		r := []rune(p.placeholder)
		field = "\x1b[7m" + string(r[:1]) + "\x1b[27m" + ansiGray + string(r[1:]) + ansiReset
	}
	return withHint(append(lines, focused(field, true)), p.problem, "enter confirm", "esc "+firstNonEmptyString(p.esc, "back"))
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
	// what enter submits leaves them out.
	uncounted bool
}

// checkPage is a list to check off. space checks or unchecks the line under the cursor (as does x), and
// enter submits the page as it stands, as tab does from any line. On an action item enter runs it
// instead, and picked then names it.
type checkPage struct {
	title   string
	details []string
	items   []*checkItem
	cursor  int
	// noun names what the items are, like "Agent": the keys then say what enter submits, like
	// "submit 3 agents". Without it they have the page's verb alone.
	noun string
	// changes makes that count the items whose box is not as the page opened, in place of the ones
	// checked: for a page of things that are on or off already, like "save 2 changes".
	changes bool
	// changed is called after a line is checked or unchecked, on a page whose lines depend on each other.
	changed func()
	// below draws under the list: what the checked items add up to.
	below   func(width int) []string
	problem string
	// confirm is what enter does and leaves what esc does, for the key hints.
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
			if i > 0 {
				lines = append(lines, "")
			}
			lines = append(lines, ansiBold+it.heading+ansiReset)
		case i > 0 && it.action && !p.items[i-1].action:
			// A line that does something stands apart from the ones to check.
			lines = append(lines, "")
		}
		label := padRight(it.label, labelWidth)
		on := i == p.cursor
		box := checkBox(it)
		switch {
		case on:
			label = ansiBold + label + ansiReset
			if !it.checked && !it.action {
				box = ansiMint + "◻" + ansiReset
			}
		case !it.action:
			label = ansiGray + label + ansiReset
		}
		line := box + " " + agentMark(it.agent) + label
		if room := width - visibleWidth(line) - 2; it.note != "" && room > 8 {
			// A note too long for the line ends in an ellipsis: what matters is at its start.
			line += "  " + ansiGray + truncateRunes(it.note, room) + ansiReset
		}
		lines = append(lines, focused(strings.TrimRight(line, " "), on))
	}
	if p.below != nil {
		lines = append(lines, p.below(width)...)
	}
	hints := []string{"↑↓ move", "space check", "enter " + strings.ToLower(p.submitLabel())}
	if len(p.items) == 0 {
		hints = hints[2:]
	} else if it := p.items[p.cursor]; it.action {
		hints = []string{"↑↓ move", "enter " + strings.ToLower(strings.TrimSuffix(it.label, "…")), "tab " + strings.ToLower(p.submitLabel())}
	}
	return withHint(lines, p.problem, append(hints, "esc "+firstNonEmptyString(p.leaves, "back"))...)
}

// verb is what enter does on the page: "submit", or the page's own word for it.
func (p *checkPage) verb() string { return firstNonEmptyString(p.confirm, "submit") }

// submitLabel says what enter would submit now, like "Submit 3 Agents": the page's verb and how many of
// its items are checked, or on a page that counts changes how many are not as it opened. Uncounted
// items, and items the page cannot change, are left out. A page with no noun for its items has the verb
// alone.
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
		return ansiMint + "◼" + ansiReset
	}
	return ansiGray + "◻" + ansiReset
}

func (p *checkPage) key(k keyPress) nav {
	if len(p.items) == 0 {
		if k.name == "tab" || k.name == "enter" {
			p.picked = -1
			return navNext
		}
		return navStay
	}
	switch it := p.items[p.cursor]; {
	case k.name == "up" || k.text == "k":
		p.cursor = (p.cursor + len(p.items) - 1) % len(p.items)
	case k.name == "down" || k.text == "j":
		p.cursor = (p.cursor + 1) % len(p.items)
	case k.name == "enter" && it.action:
		p.picked = p.cursor
		return navNext
	case k.name == "enter" || k.name == "tab":
		p.picked = -1
		return navNext
	case (k.text == " " || k.text == "x") && !it.action && !it.locked:
		it.checked = !it.checked
		p.problem = ""
		if p.changed != nil {
			p.changed()
		}
	}
	return navStay
}

// The questions of the launcher and uploads wizard (`cdrop setup launcher`): each is one page,
// and leaves its answer on the terminal.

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
	t.step(title, title, options[p.cursor])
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
	t.step(title, title, shown)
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

// note leaves a line under everything, once setup ends.
func (t *tui) note(text string) {
	t.after = append(t.after, strings.Split(text, "\n")...)
}

func (t *tui) runWork(title string, work func() error) error {
	_, err := t.wait(func(frame string, width int) []string {
		return pageHead(title, nil, width)
	}, func(context.Context) error { return work() })
	if err != nil {
		t.step(title, "✗ "+title+": "+oneLine(err))
	} else {
		t.step(title, title)
	}
	return err
}
