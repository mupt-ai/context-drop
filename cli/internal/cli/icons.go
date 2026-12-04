package cli

import (
	"bytes"
	"embed"
	"encoding/base64"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
)

// Setup's pages draw real pictures where the terminal can: each agent's logo beside it, and the drop
// (icons/drop.svg) in place of the Braille one. They go by kitty's graphics protocol, in its Unicode placeholder
// form: the picture is sent once, and the cells it covers are characters (U+10EEEE, with marks under them
// saying which row and column of the picture each one is, colored with the picture's ID). So a page
// drawing them is still lines of text that clip, pad, and scroll as before. Kitty, Ghostty, and Rex can;
// a terminal that does not answer the question asked when setup opens gets the Braille mark and the
// symbols in harnessMarks, as before. CONTEXT_DROP_ICONS=0 asks for those anyway.

//go:embed icons/*.png
var iconFiles embed.FS

// picture is an embedded PNG shown over a box of cells.
type picture struct {
	file       string
	id         uint32 // the terminal's ID for it, small enough to be a 24-bit color
	cols, rows int
}

// Pictures' IDs start at 0x434400 ("CD"), out of the way of small IDs other programs pick.
var (
	agentPictures = map[string]picture{
		"claude":   {"claude", 0x434401, 2, 1},
		"codex":    {"codex", 0x434402, 2, 1},
		"pi":       {"pi", 0x434403, 2, 1},
		"opencode": {"opencode", 0x434404, 2, 1},
		"muse":     {"muse", 0x434405, 2, 1},
		"agy":      {"agy", 0x434406, 2, 1},
	}
	// The drop is sent once for each Braille mark it stands in for in the title panel, at that mark's
	// size.
	dropPictures = map[int]picture{
		len(markLarge):  {"drop", 0x434411, markWidth(markLarge), len(markLarge)},
		len(markMedium): {"drop", 0x434412, markWidth(markMedium), len(markMedium)},
	}
	// lockupDrop is the drop beside the title over a page (titleLockup), in place of markSmall: 8 by 4
	// cells, about square in a cell twice as tall as it is wide, with an even number of rows so the
	// title's two lines sit at its middle.
	lockupDrop = picture{"drop", 0x434413, 8, 4}
)

// pictures is whether the terminal setup draws on has been sent the pictures and shows them.
var (
	picturesMu sync.Mutex
	picturesOn bool
)

func showingPictures() bool {
	picturesMu.Lock()
	defer picturesMu.Unlock()
	return picturesOn
}

// picturesWanted reports whether to ask the terminal at all: not when asked not to, and not in terminals
// known to answer yes but not to draw placeholders.
func picturesWanted() bool {
	switch strings.ToLower(os.Getenv("CONTEXT_DROP_ICONS")) {
	case "0", "false", "no", "off":
		return false
	}
	if os.Getenv("TERM") == "dumb" || os.Getenv("KONSOLE_VERSION") != "" {
		return false
	}
	return os.Getenv("TERM_PROGRAM") != "WezTerm"
}

// graphicsQuery asks whether the terminal takes kitty's pictures, then asks for its attributes (DA1),
// which every terminal answers: an answer to the first before the second is a yes.
const graphicsQuery = "\x1b_Gi=4474001,s=1,v=1,a=q,t=d,f=24;AAAA\x1b\\\x1b[c"

// sendPictures sends every picture to the terminal with a virtual placement over its box, so the
// placeholder cells show it. q=2 keeps the terminal from answering, which would read as keys.
func sendPictures(out io.Writer) error {
	var all []picture
	for _, p := range agentPictures {
		all = append(all, p)
	}
	for _, p := range dropPictures {
		all = append(all, p)
	}
	all = append(all, lockupDrop)
	var b bytes.Buffer
	for _, p := range all {
		data, err := iconFiles.ReadFile("icons/" + p.file + ".png")
		if err != nil {
			return err
		}
		enc := base64.StdEncoding.EncodeToString(data)
		for i := 0; i < len(enc); i += 4096 {
			chunk := enc[i:min(i+4096, len(enc))]
			more := 0
			if i+4096 < len(enc) {
				more = 1
			}
			if i == 0 {
				fmt.Fprintf(&b, "\x1b_Ga=t,f=100,t=d,i=%d,q=2,m=%d;%s\x1b\\", p.id, more, chunk)
			} else {
				fmt.Fprintf(&b, "\x1b_Gm=%d;%s\x1b\\", more, chunk)
			}
		}
		fmt.Fprintf(&b, "\x1b_Ga=p,U=1,i=%d,c=%d,r=%d,q=2\x1b\\", p.id, p.cols, p.rows)
	}
	_, err := out.Write(b.Bytes())
	return err
}

// forgetPictures deletes the pictures from the terminal: nothing shows them once setup's screen is gone.
func forgetPictures(out io.Writer) {
	var b strings.Builder
	for _, p := range agentPictures {
		fmt.Fprintf(&b, "\x1b_Ga=d,d=I,i=%d,q=2\x1b\\", p.id)
	}
	for _, p := range append(slices.Collect(maps.Values(dropPictures)), lockupDrop) {
		fmt.Fprintf(&b, "\x1b_Ga=d,d=I,i=%d,q=2\x1b\\", p.id)
	}
	_, _ = io.WriteString(out, b.String())
}

// placementMarks are the combining marks that number a placeholder cell's row and column, in kitty's
// order (its gen/rowcolumn-diacritics.txt): the nth is row or column n.
var placementMarks = []rune{
	0x0305, 0x030D, 0x030E, 0x0310, 0x0312, 0x033D, 0x033E, 0x033F, 0x0346, 0x034A, 0x034B, 0x034C,
	0x0350, 0x0351, 0x0352, 0x0357, 0x035B, 0x0363, 0x0364, 0x0365, 0x0366, 0x0367, 0x0368, 0x0369,
	0x036A, 0x036B, 0x036C, 0x036D, 0x036E, 0x036F, 0x0483, 0x0484,
}

// placeholderRows are a picture's cells as lines of text, one per row of its box.
func (p picture) placeholderRows() []string {
	color := fmt.Sprintf("\x1b[38;2;%d;%d;%dm", p.id>>16&0xff, p.id>>8&0xff, p.id&0xff)
	rows := make([]string, p.rows)
	for r := range rows {
		var b strings.Builder
		b.WriteString(color)
		for c := 0; c < p.cols; c++ {
			b.WriteRune(0x10EEEE)
			b.WriteRune(placementMarks[r])
			b.WriteRune(placementMarks[c])
		}
		b.WriteString(ansiReset)
		rows[r] = b.String()
	}
	return rows
}

// agentMark is an agent's mark and the space after it: its logo where the terminal shows pictures, else
// its symbol from harnessMarks. An agent with neither has none.
func agentMark(kind string) string {
	if p, ok := agentPictures[kind]; ok && showingPictures() {
		return p.placeholderRows()[0] + " "
	}
	if m, ok := harnessMarks[kind]; ok {
		return m + " "
	}
	return ""
}

// markRows are Context Drop's mark as lines, each padded to the mark's width: the drop where the
// terminal shows pictures, else the Braille rows in silver.
func markRows(mark []string) []string {
	if p, ok := dropPictures[len(mark)]; ok && showingPictures() {
		return p.placeholderRows()
	}
	rows := make([]string, len(mark))
	for i, row := range mark {
		rows[i] = ansiSilver + padRight(row, markWidth(mark)) + ansiReset
	}
	return rows
}

// terminalAnswers takes the terminal's answers to graphicsQuery out of what was read from it, which is
// otherwise keys. pending is what an earlier read ended partway into. It reports the graphics answer it
// found, if any, and whether the DA1 answer came, which ends the wait.
func terminalAnswers(pending, read []byte) (keys, rest []byte, graphicsOK, gotDA1 bool) {
	b := append(append([]byte(nil), pending...), read...)
	for i := 0; i < len(b); {
		if b[i] != 0x1b {
			keys = append(keys, b[i])
			i++
			continue
		}
		if i+1 < len(b) && b[i+1] == '_' {
			// An APC answer, from the graphics query: up to ST (ESC \).
			end := bytes.Index(b[i+1:], []byte("\x1b\\"))
			if end < 0 {
				if len(b)-i > 4096 {
					keys = append(keys, b[i:]...) // not an answer after all
					return keys, nil, graphicsOK, gotDA1
				}
				return keys, b[i:], graphicsOK, gotDA1
			}
			body := string(b[i+2 : i+1+end])
			if strings.HasPrefix(body, "G") && strings.HasSuffix(body, ";OK") {
				graphicsOK = true
			}
			i += end + 3
			continue
		}
		if i+2 < len(b) && b[i+1] == '[' && b[i+2] == '?' {
			// A DA1 answer: ESC [ ? digits and semicolons c.
			j := i + 3
			for j < len(b) && (b[j] >= '0' && b[j] <= '9' || b[j] == ';') {
				j++
			}
			if j == len(b) {
				return keys, b[i:], graphicsOK, gotDA1
			}
			if b[j] == 'c' {
				gotDA1 = true
				i = j + 1
				continue
			}
		}
		keys = append(keys, b[i])
		i++
	}
	return keys, nil, graphicsOK, gotDA1
}
