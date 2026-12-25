package agents

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/mupt-ai/dari/transcripts"
)

// transcriptTail is how many of a transcript's latest events are read for its messages.
const transcriptTail = 1000

// fileTranscript is the part of a Provider that reads its harness's transcripts from their files, which
// Dari's transcripts package knows the formats of.
type fileTranscript struct{}

// OpenTranscript opens a session's transcript as events; nil when nothing has been written yet.
func OpenTranscript(s Session, redact bool) (*transcripts.Reader, error) {
	file := transcripts.File{Harness: transcripts.Harness(s.Agent), Path: s.Transcript}
	if s.Agent == OpenCode {
		root, err := transcripts.Root(transcripts.OpenCode)
		if err != nil {
			return nil, err
		}
		file.Path, file.Session = root, s.NativeID
	}
	if file.Path == "" {
		return nil, nil
	}
	return transcripts.Open(file, transcripts.Options{SQLite: transcripts.SQLiteDriver("sqlite"), Redact: redact})
}

func (fileTranscript) Transcript(_ context.Context, _ *Env, s Session) ([]Message, error) {
	r, err := OpenTranscript(s, false)
	if r == nil || err != nil {
		return nil, err
	}
	events, err := r.Tail(transcriptTail)
	if err != nil {
		return nil, err
	}
	var msgs []Message
	pending := map[string]int{}
	for _, e := range events {
		switch e.Kind {
		case transcripts.KindMessage:
			switch e.From {
			case transcripts.FromSelf:
				msgs = appendMessage(msgs, "assistant", e.Text, e.Time)
			case transcripts.FromAgent:
				msgs = appendMessage(msgs, "user", ClaudePeerText(e.Text, e.Agent), e.Time)
			case transcripts.FromUser:
				msgs = appendMessage(msgs, "user", e.Text, e.Time)
			case transcripts.FromHarness:
				// Of the harness's own lines, this one says what a person did.
				if strings.HasPrefix(e.Text, "[Request interrupted by user") {
					msgs = appendMessage(msgs, "user", e.Text, e.Time)
				}
			}
		case transcripts.KindError:
			msgs = appendMessage(msgs, "assistant", e.Text, e.Time)
		case transcripts.KindToolCall:
			var input any
			_ = json.Unmarshal(e.Input, &input)
			msgs = appendTool(msgs, pending, e.Call, newTool(e.Tool, input), e.Time)
		case transcripts.KindToolResult:
			output := e.Text
			if s.Agent == Codex {
				output = codexOutput(output)
			}
			attachResult(msgs, pending, e.Call, output, e.Failed)
		case transcripts.KindCompaction:
			msgs = append(msgs, Message{Role: "compacted", Trigger: firstNonEmpty(e.Trigger, "auto"), Text: strings.TrimSpace(e.Text), Time: e.Time})
		}
	}
	return msgs, nil
}

// codexOutput is a command's output without the header Codex opens it with, which says how it ended.
func codexOutput(text string) string {
	head, body, ok := strings.Cut(text, "Output:\n")
	switch {
	case !ok:
		return text
	case strings.Contains(head, "Process running with session ID"):
		return "(still running) " + body
	}
	return body
}

// firstPrompt is the first thing a person asked of a session.
func firstPrompt(s Session) string {
	r, err := OpenTranscript(s, false)
	if r == nil || err != nil {
		return ""
	}
	for {
		e, err := r.Next()
		if err != nil {
			return ""
		}
		if e.Kind == transcripts.KindMessage && e.From == transcripts.FromUser {
			return e.Text
		}
	}
}
