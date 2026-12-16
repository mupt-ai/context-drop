package cli

import (
	"strings"
)

// The pages of an inline setup (tui_inline.go). Everything hangs off one line down the left edge, and a
// page is a few rows of it:
//
//	│
//	◆  The question
//	│  what it is about, in gray
//	│  ● an answer
//	│  ○ another
//	│  the keys
//	└
//
// Once answered it is kept as its question and the answer under it:
//
//	│
//	◇  The question
//	│  the answer

// flowFrames are the turns of the mark of a page that waits.
var flowFrames = []string{"◒", "◐", "◓", "◑"}

const ansiYellow = "\x1b[38;5;221m"

var flowEdge = ansiGray + "│" + ansiReset

// flowMark is a page's mark and its title beside it.
func flowMark(mark, title string) string { return mark + ansiReset + "  " + title + ansiReset }

// flowDone is something answered or done, for keeping: what it was, and under it lines saying how it
// came out, in gray.
func flowDone(title string, answers ...string) []string {
	lines := []string{flowEdge, flowMark(ansiGreen+"◇", title)}
	for _, a := range answers {
		lines = append(lines, flowEdge+"  "+ansiGray+a+ansiReset)
	}
	return lines
}

// flowPage is a live page: its title, and its body beside the line, which is tint's color down to the
// corner that ends it.
func flowPage(tint, mark, title string, body []string) []string {
	lines := []string{flowEdge, flowMark(tint+mark, ansiBold+title)}
	for _, l := range body {
		lines = append(lines, strings.TrimRight(tint+"│"+ansiReset+"  "+l, " "))
	}
	return append(lines, tint+"└"+ansiReset)
}

// flowKeys is a page's keys on one line.
func flowKeys(hints ...string) string {
	parts := make([]string, 0, len(hints))
	for _, hint := range hints {
		if hint == "" {
			continue
		}
		key, what, _ := strings.Cut(hint, " ")
		parts = append(parts, ansiSilver+key+ansiReset+ansiGray+" "+what)
	}
	return ansiGray + strings.Join(parts, ansiGray+" • ") + ansiReset
}

// flowText is running text under a title, in gray, wrapped to the terminal.
func flowText(details []string, width int) []string {
	var lines []string
	for _, d := range details {
		for _, l := range wrapWords(d, max(width-4, 20)) {
			lines = append(lines, ansiGray+l+ansiReset)
		}
	}
	return lines
}

// flowLink is a link to click or copy.
func flowLink(url string) string {
	return "\x1b]8;;" + url + "\x1b\\" + ansiMint + "\x1b[4m" + url + ansiReset + "\x1b]8;;\x1b\\"
}

// flowNote is a box of lines to read at the end, joined to the line down the left edge.
func flowNote(title string, body []string) []string {
	w := visibleWidth(title)
	for _, l := range body {
		w = max(w, visibleWidth(l))
	}
	gray := func(s string) string { return ansiGray + s + ansiReset }
	lines := []string{flowEdge, flowMark(ansiGreen+"◇", ansiBold+title) + " " + gray(strings.Repeat("─", w+1-visibleWidth(title))+"╮")}
	for _, l := range append(append([]string{""}, body...), "") {
		lines = append(lines, flowEdge+"  "+padRight(l, w)+"  "+flowEdge)
	}
	return append(lines, gray("├"+strings.Repeat("─", w+4)+"╯"))
}

// askChoice asks one question with one answer. Arrows and enter choose.
type askChoice struct {
	title   string
	details []string
	options []option
	cursor  int
	// across sets a short pair of answers on one line, like yes and no.
	across bool
	// esc names what esc does here: "back" unless the page says otherwise.
	esc string
}

func (p *askChoice) lines(width int) []string {
	body := flowText(p.details, width)
	var row []string
	for i, o := range p.options {
		line := ansiGray + "○ " + o.label + ansiReset
		if i == p.cursor {
			line = ansiMint + "●" + ansiReset + " " + o.label
		}
		if hint := firstNonEmptyString(o.note, o.desc); hint != "" && !p.across {
			line += ansiGray + " (" + hint + ")" + ansiReset
		}
		row = append(row, line)
	}
	move := "↑↓ move"
	if p.across {
		row, move = []string{strings.Join(row, ansiGray+" / "+ansiReset)}, "←→ move"
	}
	body = append(append(body, row...), flowKeys(move, "enter confirm", "esc "+firstNonEmptyString(p.esc, "back")))
	return flowPage(ansiMint, "◆", p.title, body)
}

func (p *askChoice) key(k keyPress) nav {
	switch {
	case k.name == "up" || k.name == "left" || k.text == "k" || k.text == "h":
		p.cursor = (p.cursor + len(p.options) - 1) % len(p.options)
	case k.name == "down" || k.name == "right" || k.text == "j" || k.text == "l" || k.name == "tab":
		p.cursor = (p.cursor + 1) % len(p.options)
	case k.name == "enter":
		return navNext
	case k.text != "" && k.text[0] >= '1' && int(k.text[0]-'1') < len(p.options):
		p.cursor = int(k.text[0] - '1')
		return navNext
	}
	return navStay
}

// askItem is one box of an askMulti.
type askItem struct {
	// agent is the harness whose mark is drawn before the label.
	agent, label, note string
	on                 bool
}

// askMulti asks which of several things: space checks one, enter takes them as they stand.
type askMulti struct {
	title   string
	details []string
	items   []*askItem
	cursor  int
	// verb is what enter does with n boxes checked, for the keys; esc is what esc does, "back" unless
	// the page says otherwise.
	verb func(n int) string
	esc  string
}

func (p *askMulti) checked() []*askItem {
	var on []*askItem
	for _, it := range p.items {
		if it.on {
			on = append(on, it)
		}
	}
	return on
}

func (p *askMulti) lines(width int) []string {
	body := flowText(p.details, width)
	left := 0
	for _, it := range p.items {
		left = max(left, visibleWidth(it.label))
	}
	for i, it := range p.items {
		box, label := ansiGray+"◻"+ansiReset, ansiGray+it.label+ansiReset
		if it.on {
			box = ansiMint + "◼" + ansiReset
		}
		if i == p.cursor {
			label = ansiBold + it.label + ansiReset
			if !it.on {
				box = ansiMint + "◻" + ansiReset
			}
		}
		line := box + " " + agentMark(it.agent) + label
		if it.note != "" {
			line += strings.Repeat(" ", left-visibleWidth(it.label)+3) + ansiGray + it.note + ansiReset
		}
		body = append(body, line)
	}
	// Esc is not named when enter does the same.
	verb, esc := p.verb(len(p.checked())), firstNonEmptyString(p.esc, "back")
	if esc == verb {
		esc = ""
	} else {
		esc = "esc " + esc
	}
	body = append(body, flowKeys("↑↓ move", "space check", "enter "+verb, esc))
	return flowPage(ansiMint, "◆", p.title, body)
}

func (p *askMulti) key(k keyPress) nav {
	switch {
	case k.name == "up" || k.text == "k":
		p.cursor = (p.cursor + len(p.items) - 1) % len(p.items)
	case k.name == "down" || k.text == "j" || k.name == "tab":
		p.cursor = (p.cursor + 1) % len(p.items)
	case k.text == " " || k.text == "x":
		p.items[p.cursor].on = !p.items[p.cursor].on
	case k.text == "a":
		all := len(p.checked()) < len(p.items)
		for _, it := range p.items {
			it.on = all
		}
	case k.name == "enter":
		return navNext
	}
	return navStay
}

// askText asks for one line of text.
type askText struct {
	title       string
	details     []string
	value       []rune
	placeholder string
	// validate says what is wrong with what was typed; "" when nothing is.
	validate func(string) string
	problem  string
}

func (p *askText) text() string { return strings.TrimSpace(string(p.value)) }

func (p *askText) lines(width int) []string {
	body := flowText(p.details, width)
	shown := []rune(string(p.value))
	if room := max(width-10, 8); len(shown) > room {
		shown = append([]rune("…"), shown[len(shown)-room+1:]...)
	}
	field := string(shown) + "\x1b[7m \x1b[27m"
	if len(p.value) == 0 && p.placeholder != "" {
		r := []rune(p.placeholder)
		field = "\x1b[7m" + string(r[:1]) + "\x1b[27m" + ansiGray + string(r[1:]) + ansiReset
	}
	body = append(body, field)
	if p.problem != "" {
		// What is wrong takes the place of the keys, and the page turns yellow until something is typed.
		lines := flowPage(ansiYellow, "▲", p.title, body)
		lines[len(lines)-1] += "  " + ansiYellow + p.problem + ansiReset
		return lines
	}
	return flowPage(ansiMint, "◆", p.title, append(body, flowKeys("enter confirm", "esc back")))
}

func (p *askText) key(k keyPress) nav {
	switch k.name {
	case "text":
		p.value = append(p.value, []rune(k.text)...)
		p.problem = ""
	case "backspace":
		if len(p.value) > 0 {
			p.value = p.value[:len(p.value)-1]
		}
		p.problem = ""
	case "ctrl-u":
		p.value, p.problem = nil, ""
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

// askEnter says something and waits for enter.
type askEnter struct {
	title string
	// body is drawn under the title as it is.
	body []string
	verb string
}

func (p *askEnter) lines(width int) []string {
	return flowPage(ansiMint, "◆", p.title, append(append([]string{}, p.body...),
		flowKeys("enter "+p.verb, "esc back")))
}

func (p *askEnter) key(k keyPress) nav {
	if k.name == "enter" {
		return navNext
	}
	return navStay
}

// flowWaiting is a page that waits on something: its mark turns. A page with keys ends in a corner, as
// one that asks does; one with none is setup working, and has no end to draw.
func flowWaiting(frame, title string, body []string, hints ...string) []string {
	if len(hints) > 0 {
		return flowPage(ansiMint, frame, title, append(append([]string{}, body...), flowKeys(hints...)))
	}
	lines := flowPage(ansiMint, frame, title, body)
	return lines[:len(lines)-1]
}
