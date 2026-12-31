package agents

import (
	"regexp"
	"strings"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// A message is delivered when the agent's harness accepts it, but the agent takes it in only later:
// at its next tool call (Claude Code, Pi), or once its turn ends (Codex). It is taken in when it shows
// up in the agent's transcript, which is how anyone can tell, in any harness.

// Receiver is the session whose transcript a message sent to s lands in: a Claude Code subagent's
// messages go to its parent (see Send).
func Receiver(idx Index, s Session) Session {
	if s.Subagent && s.Agent == agentapi.Claude {
		if p, ok := idx.Parent(s); ok {
			return p
		}
	}
	return s
}

// shortMessage is how many characters a message may have to be matched whole: a shorter one ("ok",
// "hi") also turns up inside other prompts, such as the sender line every message from an agent opens with.
const shortMessage = 40

// isMessage reports whether a prompt, without spaces, is the message want: the whole prompt, or the end
// of it after the sender line a message from an agent or person opens with (SenderLine), whatever a
// harness put before that (a forwarding note). The sender line has no line break to go by, since a
// terminal joins a typed message's lines. A long message may also sit anywhere in the prompt. A short
// one ("ok", "hi") must not: it turns up inside other prompts, the sender line's own words among them.
func isMessage(got, want string) bool {
	switch {
	case got == want:
		return true
	case len(want) >= shortMessage:
		return strings.Contains(got, want)
	case !strings.HasSuffix(got, want):
		return false
	}
	// What comes before it must end with the sender line itself, not with another message's words.
	return senderEnd.MatchString(got[:len(got)-len(want)])
}

// senderEnd matches a prompt, without spaces, that ends with a sender line (SenderLine): one that says how to
// answer, which ends `cdrop send ID "..."`, or one that ends with the sender's name (a name with a dot in it
// never matches, and its short messages are never confirmed, which is the safe way to be wrong).
var senderEnd = regexp.MustCompile(`\[context-drop\]((Agent|Fromaperson)[^\[]*cdropsend[^"\s]+"\.\.\."|(From|Notfrom)aperson[^.\[]*\.)$`)

// seenSlack allows for transcripts that record a prompt a little before Send returned, or to the second.
const seenSlack = 2 * time.Second

// TakenIn returns when a transcript first shows text as a prompt, at or after since (when it was
// delivered), or the zero time while it does not. Wrapping (a sender line, a forwarding note) and
// spacing don't matter; a message with no time counts whenever it was. Unlike sentMatches, the whole
// text must be there: messages from one conversation all open the same way.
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
		if isMessage(strings.Join(strings.Fields(m.Text), ""), want) {
			if m.Time.IsZero() {
				return time.Now()
			}
			return m.Time
		}
	}
	return time.Time{}
}
