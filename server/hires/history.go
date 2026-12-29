package hires

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	// legacyHistoryBudget bounds the total serialized JSON size of imported prior turns.
	legacyHistoryBudget = 32 << 10
	// legacyEntryMaxBytes bounds a single imported message so one huge turn cannot starve newer context.
	legacyEntryMaxBytes = 8 << 10
)

// Old journals have opaque names. Only derive names from the verified member
// and the current direct sender. Never enumerate other conversations by user.
// An archived shared conversation starts empty, including its imports.
func (c hire) previous(j job) []string {
	if j.Callback != "" || !j.Direct || j.Grant != nil || j.App != nil || j.OrgKey != "" || j.Requester == "" || j.MemberSince == "" || c.baseInputScope(j) != j.Scope {
		return nil
	}
	var scopes []string
	for _, sender := range []string{"", "website", j.Sender} {
		old := c.inputScope(job{Requester: j.Requester, MemberSince: j.MemberSince, Sender: sender})
		if !c.Imported[old] && slices.Contains(c.Scopes, old) && !slices.Contains(scopes, old) && !slices.ContainsFunc(c.Pending, func(p job) bool { return p.Scope == old }) {
			scopes = append(scopes, old)
		}
	}
	return scopes
}

// trimUTF8 shortens s to at most limit bytes on a valid UTF-8 rune boundary.
func trimUTF8(s string, limit int) string {
	s = strings.ToValidUTF8(s, "")
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit] + "…"
}

// Include recent text as quoted data inside the model-only envelope. The
// durable input ID makes replay idempotent. Never replay tools or attachments.
func (r *runner) withHistory(ctx context.Context, c hire, token string, j job, text string) (string, error) {
	if !strings.HasPrefix(text, "<message ") {
		return text, nil
	}
	end := strings.Index(text, "</message>\n")
	if end < 0 {
		return text, nil
	}
	var lines []transcriptEntry
	for _, scope := range c.previous(j) {
		reader := job{Requester: j.Requester, MemberSince: j.MemberSince, Sender: "previous/" + j.ID}
		entries, err := r.readLog(ctx, c, token, reader, scope)
		if err != nil {
			return "", err
		}
		for _, e := range entries {
			if e.Role != "user" && e.Role != "assistant" {
				continue
			}
			body := strings.TrimSpace(trimUTF8(e.Text, legacyEntryMaxBytes))
			if body == "" {
				continue
			}
			lines = append(lines, transcriptEntry{Role: e.Role, Text: body, Time: e.Time})
		}
	}
	if len(lines) == 0 {
		return text, nil
	}
	slices.SortStableFunc(lines, func(a, b transcriptEntry) int { return a.Time.Compare(b.Time) })
	// Keep a contiguous suffix of the most recent messages within budget.
	budget := legacyHistoryBudget
	var quoted []json.RawMessage
	for i := len(lines) - 1; i >= 0; i-- {
		b, err := json.Marshal(lines[i])
		if err != nil || len(b) > budget {
			break
		}
		budget -= len(b)
		quoted = append(quoted, b)
	}
	if len(quoted) == 0 {
		return text, nil
	}
	slices.Reverse(quoted)
	data, _ := json.Marshal(quoted)
	return text[:end] + "<previous_messages>" + string(data) + "</previous_messages>" + text[end:], nil
}

// stripEnvelope removes a leading server-generated <message> or <agent_report> envelope from user entries.
func stripEnvelope(text string) string {
	switch {
	case strings.HasPrefix(text, "<message "):
		if _, body, ok := strings.Cut(text, "</message>\n"); ok {
			return body
		}
	case strings.HasPrefix(text, "<agent_report "):
		if _, body, ok := strings.Cut(text, "</agent_report>\n"); ok {
			return body
		}
	}
	return text
}

// isConsoleTurn reports whether a user entry's leading server envelope belongs to the hire console
// (a direct console message or a delegated agent report returning to the console).
func isConsoleTurn(text string) bool {
	if header, _, ok := strings.Cut(text, "</message>\n"); ok && strings.HasPrefix(header, "<message ") {
		var m struct {
			Source  string `xml:"source,attr"`
			ReplyTo string `xml:"reply_to,attr"`
		}
		return xml.Unmarshal([]byte(header+"</message>"), &m) == nil && m.Source == "web" && m.ReplyTo == "console"
	}
	if header, _, ok := strings.Cut(text, "</agent_report>\n"); ok && strings.HasPrefix(header, "<agent_report ") {
		var r struct {
			ReportTo string `xml:"report_to,attr"`
		}
		return xml.Unmarshal([]byte(header+"</agent_report>"), &r) == nil && r.ReportTo == "console"
	}
	return false
}

// A page can start in the middle of any turn. Show nothing until a server
// envelope identifies a console input or console-bound agent report. Its tools and answers follow it.
func consoleOnly(entries []transcriptEntry) []transcriptEntry {
	out := entries[:0]
	visible := false
	for _, e := range entries {
		if e.Role == "user" {
			visible = isConsoleTurn(e.Text)
		}
		if visible {
			out = append(out, e)
		}
	}
	return out
}
