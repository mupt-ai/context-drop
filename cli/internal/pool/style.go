package pool

import "strings"

// An org can say how its agents write to people: on Slack, on Linear, wherever a message reaches a
// person and not an agent. Its owners set it in the dashboard, and `cdrop style` sets it from a
// machine. Agents are told it where they are about to write: in the send tool's description, and
// under each message a person sends them. Persistent agents are not: they have instructions of their
// own.

// DefaultStyle is how agents are told to write to people in an org that hasn't said.
const DefaultStyle = "Make each message stand on its own: what you are doing, what you need, and the options."

// StyleMax is how many characters an org's style may have. Every agent reads it at every tool list.
const StyleMax = 2000

// StyleRequest reads an org's style, or with Text sets it; an empty Text goes back to DefaultStyle.
type StyleRequest struct {
	Text *string `json:"text,omitempty"`
}

// StyleResult is an org's style: empty when it has none of its own.
type StyleResult struct {
	Text string `json:"text"`
}

// StyleNote is what an agent about to write to people is told about how: the org's words, else
// DefaultStyle.
func StyleNote(style string) string {
	if style = strings.TrimSpace(style); style != "" {
		return "This org says how to write to its people:\n" + style
	}
	return DefaultStyle
}

// WithStyle is a message from a person, as an agent other than a persistent one gets it, with the
// org's style under it. An org with none of its own leaves the message as it is.
func WithStyle(text, style string) string {
	if strings.TrimSpace(style) == "" {
		return text
	}
	return text + "\n\n" + StyleNote(style)
}
