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
		if strings.Contains(strings.Join(strings.Fields(m.Text), ""), want) {
			if m.Time.IsZero() {
				return time.Now()
			}
			return m.Time
		}
	}
	return time.Time{}
}
