package agents

import (
	"strings"
	"time"
)

// A message is delivered when the agent's harness accepts it, but the agent takes it in only later:
// at its next tool call (Claude Code, Pi), or once its turn ends (Codex). It is taken in when it shows
// up in the agent's transcript, which is how anyone can tell, in any harness.

// Receiver is the session whose transcript a message sent to s lands in: a Claude Code subagent's
// messages go to its parent (see Send).
func Receiver(idx Index, s Session) Session {
	if s.Subagent && s.Agent == Claude {
		if p, ok := idx.Parent(s); ok {
			return p
		}
	}
	return s
}

// shortMessage is how many characters a message may have to be matched whole: a shorter one ("ok",
// "hi") also turns up inside other prompts, such as the sender line every message from an agent opens with.
const shortMessage = 40

// withoutSender drops the sender line a message from an agent or person opens with, which is the same
// words on every message, and anything before it that a harness adds (a forwarding note).
func withoutSender(text string) string {
	i := strings.Index(text, "[context-drop]")
	if i < 0 {
		return text
	}
	if nl := strings.IndexByte(text[i:], '\n'); nl >= 0 {
		return text[i+nl:]
	}
	return ""
}

// seenSlack allows for transcripts that record a prompt a little before Send returned, or to the second.
const seenSlack = 2 * time.Second

// TakenIn returns when a transcript first shows text as a prompt, at or after since (when it was
// delivered), or the zero time while it does not. Wrapping (a sender line, a forwarding note) and
// spacing don't matter; a message with no time counts whenever it was. Unlike sentMatches, the whole
// text must be there: messages from one Slack thread all open the same way.
func TakenIn(msgs []Message, text string, since time.Time) time.Time {
	want := strings.Join(strings.Fields(text), "")
	if want == "" {
		return time.Time{}
	}
	from := since.Add(-seenSlack)
	for _, m := range msgs {
		if m.Role != "user" || (!m.Time.IsZero() && m.Time.Before(from)) {
			continue
		}
		// Without spaces: a terminal can join the lines of a pasted message.
		// A short message must be the whole prompt once the sender line is off: "ok" is inside many.
		got := strings.Join(strings.Fields(withoutSender(m.Text)), "")
		if got == want || (len(want) >= shortMessage && strings.Contains(got, want)) {
			if m.Time.IsZero() {
				return time.Now()
			}
			return m.Time
		}
	}
	return time.Time{}
}
