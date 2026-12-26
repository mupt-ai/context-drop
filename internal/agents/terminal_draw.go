package agents

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// vtTokens cuts what a program writes to a terminal into control strings, control sequences (their
// parameters and final byte), other escapes, and characters.
var vtTokens = regexp.MustCompile(`(?s)` + osc + "|" + controlString + `|\x1b\[([0-?]*)[ -/]*([@-~])|\x1b[ -/]*[0-~]|.`)

// drawn is what a terminal of this size shows once raw is written to it. A program that owns the screen
// redraws parts of it in place, so what it wrote in order is not what is on it. Only what reading text takes
// is followed: where the cursor goes and what is cleared.
func drawn(raw string, rows, cols int) string {
	blank := func() []rune { return slices.Repeat([]rune{' '}, cols) }
	screen := make([][]rune, rows)
	for i := range screen {
		screen[i] = blank()
	}
	row, col := 0, 0
	down := func() {
		if row++; row == rows {
			screen, row = append(screen[1:], blank()), rows-1
		}
	}
	for _, m := range vtTokens.FindAllStringSubmatch(raw, -1) {
		if m[2] != "" {
			first, second, _ := strings.Cut(m[1], ";")
			n, _ := strconv.Atoi(first)
			other, _ := strconv.Atoi(second)
			switch m[2] {
			case "H", "f":
				row, col = n-1, other-1
			case "A":
				row -= max(n, 1)
			case "B":
				row += max(n, 1)
			case "C":
				col += max(n, 1)
			case "D":
				col -= max(n, 1)
			case "G":
				col = n - 1
			case "d":
				row = n - 1
			case "J":
				if n == 0 {
					copy(screen[row][col:], blank())
				}
				for i := range screen {
					if n >= 2 || n == 0 && i > row {
						screen[i] = blank()
					}
				}
			case "K":
				switch n {
				case 0:
					copy(screen[row][col:], blank())
				case 1:
					copy(screen[row][:col+1], blank())
				default:
					screen[row] = blank()
				}
			}
			row, col = min(max(row, 0), rows-1), min(max(col, 0), cols-1)
			continue
		}
		switch r, _ := utf8.DecodeRuneInString(m[0]); {
		case r == '\r':
			col = 0
		case r == '\n':
			down()
		case r == '\b':
			col = max(col-1, 0)
		case !unicode.IsControl(r):
			if col >= cols {
				col = 0
				down()
			}
			screen[row][col] = r
			col++
		}
	}
	lines := make([]string, rows)
	for i, l := range screen {
		lines[i] = strings.TrimRight(string(l), " ")
	}
	return strings.Join(lines, "\n")
}
