package cli

import (
	"strings"
	"testing"
	"unicode"

	"contextdrop.dev/context-drop/internal/agents"
)

func TestTerminalAnswersTakesOutTheAnswers(t *testing.T) {
	keys, rest, ok, da1 := terminalAnswers(nil, []byte("a\x1b_Gi=4474001;OK\x1b\\\x1b[?62;22cb"))
	if string(keys) != "ab" || rest != nil || !ok || !da1 {
		t.Fatalf("got keys %q rest %q ok %v da1 %v", keys, rest, ok, da1)
	}
}

func TestTerminalAnswersWithoutGraphics(t *testing.T) {
	_, _, ok, da1 := terminalAnswers(nil, []byte("\x1b[?1;2c"))
	if ok || !da1 {
		t.Fatalf("ok %v da1 %v", ok, da1)
	}
	_, _, ok, _ = terminalAnswers(nil, []byte("\x1b_Gi=4474001;ENOTSUPPORTED:no\x1b\\"))
	if ok {
		t.Fatal("an error answer counted as a yes")
	}
}

func TestTerminalAnswersAcrossReads(t *testing.T) {
	keys, rest, ok, _ := terminalAnswers(nil, []byte("x\x1b_Gi=44"))
	if string(keys) != "x" || string(rest) != "\x1b_Gi=44" || ok {
		t.Fatalf("first read: keys %q rest %q ok %v", keys, rest, ok)
	}
	keys, rest, ok, _ = terminalAnswers(rest, []byte("74001;OK\x1b\\y"))
	if string(keys) != "y" || rest != nil || !ok {
		t.Fatalf("second read: keys %q rest %q ok %v", keys, rest, ok)
	}
}

func TestTerminalAnswersKeepsKeys(t *testing.T) {
	for _, in := range []string{"\x1b", "\x1b[A", "q\r"} {
		keys, rest, _, _ := terminalAnswers(nil, []byte(in))
		if string(keys) != in || rest != nil {
			t.Fatalf("%q: keys %q rest %q", in, keys, rest)
		}
	}
}

func TestPlaceholdersTakeTheirBoxInCells(t *testing.T) {
	p := dropPictures[len(markLarge)]
	rows := p.placeholderRows()
	if len(rows) != len(markLarge) {
		t.Fatalf("%d rows, want %d", len(rows), len(markLarge))
	}
	for _, row := range rows {
		if w := visibleWidth(row); w != markWidth(markLarge) {
			t.Fatalf("row is %d cells, want %d", w, markWidth(markLarge))
		}
	}
	clipped := clipANSI(rows[3]+" tail", 5)
	if visibleWidth(clipped) != 5 || strings.Count(clipped, "\U0010EEEE") != 5 {
		t.Fatalf("clipped to %d cells with %d placeholders", visibleWidth(clipped), strings.Count(clipped, "\U0010EEEE"))
	}
	if n := strings.Count(clipped, string(placementMarks[3])); n < 5 {
		t.Fatalf("clipping lost the row marks: %d", n)
	}
}

func TestMarksFallBackWithoutPictures(t *testing.T) {
	if got := agentMark("claude"); got != harnessMarks["claude"]+" " {
		t.Fatalf("agentMark = %q", got)
	}
	if agentMark("nobody") != "" {
		t.Fatal("an unknown agent got a mark")
	}
	picturesOn = true
	defer func() { picturesOn = false }()
	if got := agentMark("claude"); visibleWidth(got) != 3 || !strings.Contains(got, "\U0010EEEE") {
		t.Fatalf("with pictures agentMark = %q", got)
	}
	if got := agentMark("nobody"); got != "" {
		t.Fatalf("an unknown agent got %q", got)
	}
}

func TestEveryPictureIsEmbedded(t *testing.T) {
	for kind, p := range agentPictures {
		if _, ok := harnessMarks[kind]; !ok {
			t.Errorf("%s has a picture but no symbol to fall back on", kind)
		}
		if _, err := iconFiles.ReadFile("icons/" + p.file + ".png"); err != nil {
			t.Error(err)
		}
	}
	for kind := range harnessMarks {
		if _, ok := agentPictures[kind]; !ok {
			t.Errorf("%s has no picture", kind)
		}
	}
	if len(dropPictures) != 2 {
		t.Fatal("two Braille marks are the same height")
	}
}

func TestLockupCentersTheTitleOnTheDrop(t *testing.T) {
	picturesOn = true
	defer func() { picturesOn = false }()
	lines := titleLockup("Agents on the network")
	if len(lines) != lockupDrop.rows+1 || lines[len(lines)-1] != "" {
		t.Fatalf("lockup is %q", lines)
	}
	for i, want := range []string{"", "Context Drop", "Agents on the network", ""} {
		text := strings.TrimSpace(strings.Map(func(r rune) rune {
			if r == 0x10EEEE || unicode.Is(unicode.Mn, r) {
				return -1
			}
			return r
		}, stripANSI(lines[i])))
		if text != want {
			t.Errorf("row %d says %q, want %q", i, text, want)
		}
	}
}

func TestSharePickerHeadsEachAgentType(t *testing.T) {
	sessions := byAgent([]agents.Session{{ID: "c1", Agent: "claude"}, {ID: "x1", Agent: "codex"}, {ID: "c2", Agent: "claude"}})
	var ids []string
	for _, s := range sessions {
		ids = append(ids, s.ID)
	}
	if strings.Join(ids, " ") != "c1 c2 x1" {
		t.Fatalf("order %v", ids)
	}
	headings := agentHeadings(sessions)
	if !strings.HasPrefix(headings[0], "Claude Code") || !strings.HasSuffix(headings[0], "· 2") {
		t.Fatalf("first heading %q", headings[0])
	}
	if headings[1] != "" || !strings.HasPrefix(headings[2], "Codex") {
		t.Fatalf("headings %q %q", headings[1], headings[2])
	}
}

func TestScrollingPageAtItsTopStartsUnderTheTitle(t *testing.T) {
	page := []string{"◆ Title"}
	for i := 0; i < 30; i++ {
		line := "item"
		if i == 0 {
			line += focusMark
		}
		page = append(page, line)
	}
	page = append(page, "", "keys")
	shown := scrollToFocus(page, 12)
	if shown[0] != "◆ Title" {
		t.Fatalf("first line %q, want the title", shown[0])
	}
	if len(shown) != 12 {
		t.Fatalf("%d lines, want all 12 rows", len(shown))
	}
	if !strings.Contains(shown[len(shown)-3], "↓ more") {
		t.Fatalf("no ↓ more line: %q", shown)
	}
}
