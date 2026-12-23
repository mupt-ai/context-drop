package agents

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A message typed into a pane goes into the input box its user types in. Pasted after a half-written
// prompt, it would join the prompt, and its Enter would submit both, so a message waits for the box to be
// empty, and for the messages to the same pane that came before it.

// holdFor is how long a message waits, counted from when the send reached this machine
// (SendOptions.Began). The org's server gives a machine 60 seconds to answer and cannot tell it that it
// gave up, so the wait ends well before that: a message its sender was told had failed is never typed later.
var holdFor = 20 * time.Second

// holdEvery is how often a waiting message looks again.
var holdEvery = time.Second

// holdForBox returns once a message may be typed into s's pane: s still runs there, no earlier message is
// being typed, and its input box has just been seen empty. A box that cannot be read holds nothing up, so
// an agent that draws one in a way this does not know is reached as if there were no such check. release
// lets the next message in.
func holdForBox(ctx context.Context, env *Env, m multiplexer, s Session, began time.Time) (release func(), err error) {
	if began.IsZero() {
		began = time.Now()
	}
	first, leave := queueForPane(env, *s.Location)
	defer func() {
		if err != nil {
			leave()
		}
	}()
	look := func() boxState {
		screen, err := m.screen(ctx, env, *s.Location)
		if err != nil {
			return boxNone
		}
		return readBox(s.Agent, screen)
	}
	// Once a box was on the screen, one that is gone may have given way to a permission prompt, which the
	// message would answer: the message before this one can bring one up.
	for seen := false; ; {
		queued := !first()
		box := look()
		if !queued && (box == boxEmpty || box == boxUnread || box == boxNone && !seen) {
			if err := stillRuns(ctx, env, s); err != nil {
				return nil, err
			}
			if look() == box && ctx.Err() == nil {
				return leave, nil
			}
		}
		seen = seen || box != boxNone
		if time.Since(began)+holdEvery > holdFor {
			switch {
			case queued:
				return nil, fmt.Errorf("%s has other messages waiting to be typed into its input box; nothing of this one was typed, so send it again later", s.ID)
			case box == boxNone:
				return nil, fmt.Errorf("%s no longer shows its input box, and may be waiting at a permission prompt; nothing was typed, so send the message again later", s.ID)
			}
			return nil, fmt.Errorf("%s has unsent text in its input box, which someone may be writing; nothing was typed, so send the message again later", s.ID)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(holdEvery):
		}
	}
}

// queueForPane puts a message in the line for a pane, which messages from every process on this machine
// share. first reports whether the ones before it are done; release leaves the line. A place in it is a
// numbered file its process holds locked, so a process that dies gives its place up. Without a folder to
// keep the line in, a message goes ahead.
func queueForPane(env *Env, at Location) (first func() bool, release func()) {
	ahead := func() bool { return true }
	dir := filepath.Join(env.ContextDropHome(), "typing")
	if os.MkdirAll(dir, 0o700) != nil {
		return ahead, func() {}
	}
	// Places are given out one at a time, each locked before the next, so everyone sees the ones before
	// their own.
	door, err := lockFile(filepath.Join(dir, "lock"), syscall.LOCK_EX)
	if err != nil {
		return ahead, func() {}
	}
	defer door.Close()
	line := url.PathEscape(at.Mux+" "+at.Pane) + "."
	path := func(n int) string { return filepath.Join(dir, line+strconv.Itoa(n)) }
	taken := func() (places []int) {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if n, ok := strings.CutPrefix(e.Name(), line); ok {
				if n, err := strconv.Atoi(n); err == nil {
					places = append(places, n)
				}
			}
		}
		return places
	}
	mine := 1
	for _, n := range taken() {
		mine = max(mine, n+1)
	}
	place, err := lockFile(path(mine), syscall.LOCK_EX)
	if err != nil {
		return ahead, func() {}
	}
	first = func() bool {
		for _, n := range taken() {
			if n >= mine {
				continue
			}
			left, err := lockFile(path(n), syscall.LOCK_EX|syscall.LOCK_NB)
			if err != nil {
				return false
			}
			_ = os.Remove(path(n)) // its process died
			left.Close()
		}
		return true
	}
	return first, func() {
		_ = os.Remove(path(mine))
		place.Close()
	}
}

// lockFile opens path, making it if need be, and locks it until it is closed.
func lockFile(path string, how int) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// screenRows is how many rows are read from a multiplexer that returns the scrollback with the screen:
// more than a terminal has.
const screenRows = 200

// boxState is what an agent's input box holds.
type boxState int

const (
	boxNone   boxState = iota // no box was found
	boxUnread                 // there is one, but what is in it cannot be told
	boxEmpty
	boxDraft
)

// readBox reads the input box off the screen of an agent whose messages are typed. Antigravity, Muse Code,
// and Pi all draw it at the bottom, between two lines as wide as each other, and the first two start it
// with a mark at the edge of the screen:
//
//	──────────────────────
//	> a half-written prompt
//	──────────────────────
//	  ● a task in the background
//	──────────────────────
//
// Antigravity lists what runs in the background below it, up to a line of its own. Both show a hint in an
// empty box, which only its style tells from a draft. Antigravity's has a color of its own, where typed text
// has the terminal's, or the mark's when it is a command such as /plan. Muse Code's has the color that the
// status line below the box starts with, or is dim where there are no colors.
func readBox(agent, screen string) boxState {
	rows := styledRows(screen)
	var lines []int // the last ones as wide as each other, from the bottom up
	for i := len(rows) - 1; i >= 0 && len(lines) < 4; i-- {
		if isRule(rows[i]) && (len(lines) == 0 || len(rows[i]) == len(rows[lines[0]])) {
			lines = append(lines, i)
		}
	}
	if len(lines) < 2 {
		return boxNone
	}
	bottom := lines[0]
	box := rows[lines[1]+1 : bottom]
	if agent != Pi {
		marked := false
		for i := 1; i < len(lines) && !marked; i++ {
			between := rows[lines[i]+1 : lines[i-1]]
			if marked = len(between) > 0 && len(between[0]) > 0 && between[0][0].r != ' '; marked {
				box, bottom = between, lines[i-1]
			}
		}
		if !marked && agent == Muse && len(box) > 0 {
			return boxDraft // one so long that the mark has scrolled away with its start
		}
		if !marked {
			return boxNone
		}
	}
	var typed []styledRune
	for _, row := range box {
		for _, c := range row {
			if c.r != ' ' {
				typed = append(typed, c)
			}
		}
	}
	switch {
	case len(box) == 0:
		return boxNone
	case len(typed) == 0:
		return boxEmpty
	case agent == Pi:
		return boxDraft
	}
	mark := typed[0]
	typed = typed[1:]
	switch {
	case mark.r == '!':
		return boxDraft // shell mode, where a message would run as a command
	case len(typed) == 0:
		return boxEmpty
	case agent == Antigravity && rows[bottom][0].color == "":
		return boxUnread // drawn without colors (NO_COLOR), so a hint looks like a draft
	}
	status := ""
	if bottom+1 < len(rows) && len(rows[bottom+1]) > 0 {
		status = rows[bottom+1][0].color
	}
	for _, c := range typed {
		hint := c.dim || c.color != "" && c.color == status
		if agent == Antigravity {
			hint = c.color != "" && c.color != mark.color
		}
		if !hint {
			return boxDraft
		}
	}
	return boxEmpty
}

// textStyle is how text on a screen is drawn: its color as the numbers that set it, or "" for the
// terminal's own, and whether it is dim.
type textStyle struct {
	color string
	dim   bool
}

// styledRune is a character on a screen.
type styledRune struct {
	r rune
	textStyle
}

// isRule reports whether a row is a line across the screen, which may have a title in it.
func isRule(row []styledRune) bool {
	return len(row) >= 10 && row[0].r == '─' && row[len(row)-1].r == '─'
}

var (
	screenControls = regexp.MustCompile(osc + "|" + controlString + `|\x1b[ -/]+[0-~]`)
	screenStyles   = regexp.MustCompile(`\x1b\[([0-?]*)[ -/]*([@-~])`)
)

// styledRows reads a screen given as text with escape sequences, each row without its trailing spaces.
func styledRows(screen string) [][]styledRune {
	screen = screenControls.ReplaceAllString(screen, "")
	var rows [][]styledRune
	var style textStyle
	for _, line := range strings.Split(screen, "\n") {
		var row []styledRune
		add := func(text string) {
			for _, r := range text {
				if r != '\r' {
					row = append(row, styledRune{r, style})
				}
			}
		}
		at := 0
		for _, m := range screenStyles.FindAllStringSubmatchIndex(line, -1) {
			add(line[at:m[0]])
			at = m[1]
			switch args := line[m[2]:m[3]]; line[m[4]] {
			case 'm':
				style = style.after(args)
			case 'C': // Rex moves over spaces instead of printing them
				n, _ := strconv.Atoi(args)
				add(strings.Repeat(" ", min(max(n, 1), 1000)))
			}
		}
		add(line[at:])
		for len(row) > 0 && row[len(row)-1].r == ' ' {
			row = row[:len(row)-1]
		}
		rows = append(rows, row)
	}
	return rows
}

// after is the style text has after a style sequence with these numbers, which may leave it as it was.
func (s textStyle) after(args string) textStyle {
	f := strings.FieldsFunc(args, func(r rune) bool { return r == ';' || r == ':' })
	if len(f) == 0 {
		return textStyle{} // a bare ESC [ m resets
	}
	for i := 0; i < len(f); i++ {
		n, _ := strconv.Atoi(f[i])
		switch {
		case n == 0:
			s = textStyle{}
		case n == 2 || n == 22:
			s.dim = n == 2
		case n == 39:
			s.color = ""
		case n >= 30 && n <= 37 || n >= 90 && n <= 97:
			s.color = f[i]
		case n == 38 || n == 48 || n == 58: // 5 and a number, or 2 and three
			end := i + 1
			if i+1 < len(f) && f[i+1] == "5" {
				end = i + 3
			} else if i+1 < len(f) && f[i+1] == "2" {
				end = i + 5
			}
			end = min(end, len(f))
			if n == 38 {
				s.color = strings.Join(f[i:end], ";")
			}
			i = end - 1
		}
	}
	return s
}
