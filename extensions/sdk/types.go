package sdk

import (
	"fmt"
	"strings"
)

// HeaderApproval is the HTTP header carrying an owner-approval handshake or poll secret.
const HeaderApproval = "X-Context-Drop-Approval"

// Approval is a request for an owner to approve one change, in the browser.
type Approval struct {
	// Code is what the owner checks against the terminal, like ABCD-EFGH, and URL the page they approve on.
	Code string `json:"code"`
	URL  string `json:"url"`
	// Poll is the secret the machine waits with, and then sends the change again with.
	Poll string `json:"poll"`
}

// Error is a structured failure returned by extension and org server operations.
type Error struct {
	Code    string `json:"code"` // offline, not_found, ended, unsupported, timeout, ...
	Message string `json:"message"`
	// Approval comes with approval_required, when the caller asked for one.
	Approval *Approval `json:"approval,omitempty"`
	// Mux and Pane come with a start_failed whose agent was opened but did not appear in time.
	Mux  string `json:"mux,omitempty"`
	Pane string `json:"pane,omitempty"`
}

func (e *Error) Error() string { return e.Message }

// Errorf builds an Error with code and formatted message.
func Errorf(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// SendResult is one target's outcome when sending a message.
type SendResult struct {
	ID        string `json:"id"`
	Delivered bool   `json:"delivered"`
	Via       string `json:"via,omitempty"`
	// DeliveryMethod is the agent transport actually used, when the daemon reports it.
	DeliveryMethod string `json:"delivery_method,omitempty"`
	// FallbackReason is a bounded category, present only when the send used an alternative route.
	FallbackReason string `json:"fallback_reason,omitempty"`
	// TS is the timestamp of a posted message, when the provider assigns one.
	TS string `json:"ts,omitempty"`
	// At is when an agent's machine delivered the message, in Unix milliseconds by its clock.
	At int64 `json:"at,omitempty"`
	// Message is the message's ID, when the server keeps it, and Reason why one that waits for a person
	// (neither Delivered nor an Error) reached none of the places they are notified.
	Message string `json:"message,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Error   *Error `json:"error,omitempty"`
}

// Attachment is a file a person's message came with, as the extension that took the message names it: Source
// is the extension, and Ref says to it alone which file, in which message, through which install. It is
// not where the file is kept. Name, Type and Size are what the event said of it, for notes.
type Attachment struct {
	Source string `json:"source"`
	Ref    string `json:"ref"`
	Name   string `json:"name,omitempty"`
	Type   string `json:"type,omitempty"`
	Size   int64  `json:"size,omitempty"`
}

// DefaultStyle is how agents are told to write to people in an org that hasn't said.
const DefaultStyle = "Make each message stand on its own: what you are doing, what you need, and the options."

// StyleNote is what an agent about to write to people is told about how: the org's words, else DefaultStyle.
func StyleNote(style string) string {
	if style = strings.TrimSpace(style); style != "" {
		return "This org says how to write to its people:\n" + style
	}
	return DefaultStyle
}

// WithStyle appends the org's style note to a person's message when the org has set one.
func WithStyle(text, style string) string {
	if strings.TrimSpace(style) == "" {
		return text
	}
	return text + "\n\n" + StyleNote(style)
}
