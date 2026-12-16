package cli

import (
	"io"
	"slices"
	"strings"
	"testing"
)

// rows is what a terminal shows after everything written to it: enough of one to follow an inline
// setup, which moves up over its own lines and erases from there.
type rows struct {
	lines [][]rune
	row   int
	col   int
}

func (s *rows) Write(p []byte) (int, error) {
	text := []rune(string(p))
	for i := 0; i < len(text); i++ {
		switch r := text[i]; {
		case r == '\r':
			s.col = 0
		case r == '\n':
			s.row++
		case r == 0x1b && i+1 < len(text) && text[i+1] == '[':
			j := i + 2
			for j < len(text) && (text[j] < 0x40 || text[j] > 0x7e) {
				j++
			}
			arg := 0
			for _, d := range text[i+2 : j] {
				if d >= '0' && d <= '9' {
					arg = arg*10 + int(d-'0')
				}
			}
			switch text[j] {
			case 'A':
				s.row = max(s.row-arg, 0)
			case 'K':
				if s.row < len(s.lines) {
					s.lines[s.row] = s.lines[s.row][:min(s.col, len(s.lines[s.row]))]
				}
			case 'J':
				if s.row < len(s.lines) {
					s.lines[s.row] = s.lines[s.row][:min(s.col, len(s.lines[s.row]))]
					s.lines = s.lines[:s.row+1]
				}
			}
			i = j
		default:
			for s.row >= len(s.lines) {
				s.lines = append(s.lines, nil)
			}
			line := s.lines[s.row]
			for len(line) <= s.col {
				line = append(line, ' ')
			}
			line[s.col] = r
			s.lines[s.row] = line
			s.col++
		}
	}
	return len(p), nil
}

func (s *rows) shown() []string {
	var out []string
	for _, l := range s.lines {
		out = append(out, strings.TrimRight(string(l), " "))
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return out
}

// An inline setup draws each page under what it kept of the pages before. Going back to a question
// takes its answer, and the page after it, off the screen, and leaves what was above them.
func TestGoingBackTakesAnAnswerOffAnInlineScreen(t *testing.T) {
	keys, keyboard := io.Pipe()
	defer keyboard.Close()
	term := &rows{}
	ui := &tui{in: keys, out: term, cols: 40, rows: 24, inline: true, wake: make(chan struct{}, 1)}
	defer ui.close()
	first := []string{"│", "◆  First?", "│  ● a", "│  ○ b", "└"}
	second := []string{"│", "◆  Second?", "│  ● c", "└"}

	ui.keep("┌  Setup")
	ui.paint(first)
	// The page draws again in place as its keys are pressed.
	ui.paint(first)
	ui.keep("│", "◇  First?", "│  a")
	ui.paint(second)
	want := slices.Concat([]string{"┌  Setup", "│", "◇  First?", "│  a"}, second)
	if got := term.shown(); !slices.Equal(got, want) {
		t.Fatalf("after one answer the screen shows\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	ui.rewind(1)
	ui.paint(first)
	want = slices.Concat([]string{"┌  Setup"}, first)
	if got := term.shown(); !slices.Equal(got, want) {
		t.Fatalf("after going back the screen shows\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
