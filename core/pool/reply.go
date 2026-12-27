package pool

import "strings"

// Reply finds the answer to a delivered message: the entries from the last
// user entry holding the message's opening words, once an assistant or error
// entry follows it. Agents wrap and reflow delivered text (a sender line,
// relay instructions, pane line breaks), so only the opening words are matched,
// ignoring whitespace.
func Reply(entries []Entry, sent string) ([]Entry, bool) { return ReplyAfter(entries, sent, 0) }

// CountSent counts the user entries that hold the opening words of sent.
func CountSent(entries []Entry, sent string) int {
	n := 0
	for _, e := range entries {
		if isSent(e, sent) {
			n++
		}
	}
	return n
}

func isSent(e Entry, sent string) bool {
	needle := []rune(squash(sent))
	if len(needle) > 60 {
		needle = needle[:60]
	}
	return e.Type == "user" && strings.Contains(squash(e.Text), string(needle))
}

// ReplyAfter is Reply for a message that earlier entries may already hold: prior is how many did before
// it was sent (CountSent), and only a match beyond them is the message.
func ReplyAfter(entries []Entry, sent string, prior int) ([]Entry, bool) {
	if CountSent(entries, sent) <= prior {
		return nil, false
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if !isSent(entries[i], sent) {
			continue
		}
		for _, e := range entries[i+1:] {
			if e.Type == "assistant" || e.Type == "error" {
				return entries[i:], true
			}
		}
		return nil, false
	}
	return nil, false
}

func squash(s string) string { return strings.Join(strings.Fields(s), " ") }
