package orgserver

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

const (
	// hireActivityDefaultLast and hireActivityMaxLast bound the unified hire Activity timeline.
	hireActivityDefaultLast = 200
	hireActivityMaxLast     = 400
	// hireActivityMessageCap bounds how many retained messages are fetched to merge into Activity.
	hireActivityMessageCap = 400
	// nonWebMatchBefore and nonWebMatchAfter bound how far apart a retained non-web human message
	// and its corresponding transcript user entry may be when deduplicating.
	nonWebMatchBefore = 5 * time.Second
	nonWebMatchAfter  = 2 * time.Minute
)

// activityMessage is one retained message row with provenance metadata needed to merge it into hire Activity.
type activityMessage struct {
	Message
	reader        string
	senderMain    string
	recipientMain string
	web           bool
}

// hireActivityMessages returns the newest retained messages involving full (directly or via subagent root)
// that reader is allowed to see, oldest first. Private rows from before since are excluded.
func (s *Store) hireActivityMessages(org, reader, full string, since time.Time, limit int) ([]activityMessage, error) {
	if limit <= 0 {
		limit = hireActivityMessageCap
	}
	cond, may := readable(org, reader)
	args := append(cutTo(textShown), may...)
	args = append(args, kindSend, kindAsk, full, full, full, full, limit)
	rows, err := s.db.Query(`SELECT reader, sender_main, recipient_main,
		CASE WHEN EXISTS (SELECT 1 FROM web_messages WHERE message_id = messages.id) THEN 1 ELSE 0 END, `+messageColumns("")+`
		FROM messages WHERE `+cond+` AND kind IN (?, ?) AND (sender = ? OR recipient = ? OR sender_main = ? OR recipient_main = ?)
		ORDER BY id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []activityMessage
	for rows.Next() {
		var row activityMessage
		var isWeb int
		var err error
		if row.Message, err = scanMessage(rows, &row.reader, &row.senderMain, &row.recipientMain, &isWeb); err != nil {
			return nil, err
		}
		row.web = isWeb != 0
		if row.reader != "" && (since.IsZero() || beforeMembership(row.Message, since)) {
			continue
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.Reverse(out)
	return out, nil
}

// beforeMembership reports whether a retained message predates the viewer's current membership epoch.
func beforeMembership(m Message, since time.Time) bool {
	sinceMS := since.UnixMilli()
	if m.At < sinceMS {
		return true
	}
	if m.At == sinceMS && messageIDShape.MatchString(m.ID) {
		return m.ID < fmt.Sprintf("%016x", since.UnixNano())
	}
	return false
}

// parseMemberSince parses org_members.added_at into a UTC timestamp.
func parseMemberSince(since string) (time.Time, bool) {
	if since == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, since); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse(time.RFC3339, since); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}

// sourceLabel maps a verified source identifier to a user-facing label without hardcoding extension names.
func (s *Server) sourceLabel(org, source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "":
		return ""
	case "web", "website", "console":
		return "Console"
	case "api":
		return "API"
	case "browser":
		return "Browser"
	case "app":
		return "App"
	case "agents":
		return ""
	}
	if b, ok := s.registry().Get(org, source); ok {
		if title := strings.TrimSpace(b.Manifest().DisplayTitle()); title != "" {
			return title
		}
	}
	if b, ok := s.registry().Get("", source); ok {
		if title := strings.TrimSpace(b.Manifest().DisplayTitle()); title != "" {
			return title
		}
	}
	r := []rune(strings.TrimSpace(source))
	if len(r) == 0 {
		return ""
	}
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}

var hireOpeningRE = regexp.MustCompile(`^\[\d{4}-\d\d-\d\d \d\d:\d\d [^\]]+\] (?:From agent \S+?\.|From |Not from )[^\n]*\n\n`)
var leadingMentionRE = regexp.MustCompile(`^<@[^>\s]+>\s*`)

func stripHireHeading(text string) string {
	if loc := hireOpeningRE.FindStringIndex(text); loc != nil {
		return text[loc[1]:]
	}
	return text
}

// matchNonWebText returns how strongly a transcript user prompt matches a retained non-web human message.
// Lower scores are stronger matches; -1 means no match.
func matchNonWebText(promptBody, msgText string) int {
	msgText = strings.TrimSpace(msgText)
	if msgText == "" {
		return -1
	}
	body := strings.TrimSpace(stripHireHeading(promptBody))
	if body == msgText {
		return 0
	}
	if strings.HasSuffix(body, "\n"+msgText) || strings.HasSuffix(body, ": "+msgText) {
		return 1
	}
	if stripped := strings.TrimSpace(leadingMentionRE.ReplaceAllString(msgText, "")); stripped != "" && stripped != msgText {
		if body == stripped || strings.HasSuffix(body, "\n"+stripped) || strings.HasSuffix(body, " "+stripped) {
			return 2
		}
	}
	return -1
}

type activityItem struct {
	entry       agentapi.Entry
	at          time.Time
	sourceOrder int // 0 = transcript, 1 = retained message
	seq         int
}

func parseEntryTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC()
	}
	return time.Time{}
}

func messageTimestamp(m Message) time.Time {
	if messageIDShape.MatchString(m.ID) {
		if ns, err := strconv.ParseInt(m.ID[:16], 16, 64); err == nil && ns/1e6 == m.At {
			return time.Unix(0, ns).UTC()
		}
	}
	if m.At == 0 {
		return time.Time{}
	}
	return time.UnixMilli(m.At).UTC()
}

func peerLabel(m Member) string {
	if isAgent(m.ID) && m.Name != "" && m.Name != m.ID {
		return m.Name + " (" + m.ID + ")"
	}
	return cmp.Or(m.Name, m.ID)
}

func joinMeta(parts ...string) string {
	var kept []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, " · ")
}

func failedText(text string, perr *agentapi.Error) string {
	reason := strings.TrimSpace(perr.Message)
	if reason == "" {
		reason = perr.Code
	}
	if strings.TrimSpace(text) == "" {
		return reason
	}
	return text + "\n\nFailed: " + reason
}

// mergeHireActivity combines the hire's authorized transcript entries with authorized retained messages
// into one chronological, deduplicated, bounded timeline.
func (s *Server) mergeHireActivity(org, viewer, full string, since time.Time, transcript []agentapi.Entry, last int) ([]agentapi.Entry, error) {
	msgs, err := s.store.hireActivityMessages(org, viewer, full, since, hireActivityMessageCap)
	if err != nil {
		return nil, err
	}

	// Index transcript entries for exact website ID deduplication and 1-to-1 non-web matching.
	webIDs := map[string]bool{}
	type userPrompt struct {
		idx  int
		at   time.Time
		text string
	}
	var nonWebPrompts []userPrompt
	items := make([]activityItem, 0, len(transcript)+len(msgs))
	for i, e := range transcript {
		if e.MessageID != "" {
			webIDs[e.MessageID] = true
		}
		at := parseEntryTime(e.Time)
		if e.Type == "user" && e.MessageID == "" && !at.IsZero() {
			nonWebPrompts = append(nonWebPrompts, userPrompt{idx: i, at: at, text: e.Text})
		}
		e.From = s.sourceLabel(org, e.From)
		e.MessageID = ""
		items = append(items, activityItem{entry: e, at: at, sourceOrder: 0, seq: i})
	}

	// Match non-web inbound human messages 1-to-1 against transcript user prompts by strongest text
	// match and closest timestamp so duplicates are removed without deleting repeated distinct texts.
	type candidate struct {
		msgIdx    int
		promptIdx int
		score     int
		delta     time.Duration
	}
	var candidates []candidate
	for i, m := range msgs {
		if m.web || !m.Human || m.Kind != kindSend || m.Error != nil || m.To.ID != full || viewer == "" || m.From.ID != viewer {
			continue
		}
		mAt := messageTimestamp(m.Message)
		if mAt.IsZero() {
			continue
		}
		for pIdx, p := range nonWebPrompts {
			diff := p.at.Sub(mAt)
			if diff < -nonWebMatchBefore || diff > nonWebMatchAfter {
				continue
			}
			score := matchNonWebText(p.text, m.Text)
			if score < 0 {
				continue
			}
			delta := diff
			if delta < 0 {
				delta = -delta
			}
			candidates = append(candidates, candidate{msgIdx: i, promptIdx: pIdx, score: score, delta: delta})
		}
	}
	slices.SortFunc(candidates, func(a, b candidate) int {
		return cmp.Or(
			cmp.Compare(a.score, b.score),
			cmp.Compare(a.delta, b.delta),
			cmp.Compare(a.msgIdx, b.msgIdx),
			cmp.Compare(a.promptIdx, b.promptIdx),
		)
	})
	dedupedMsg := make([]bool, len(msgs))
	usedPrompt := make([]bool, len(nonWebPrompts))
	for _, c := range candidates {
		if dedupedMsg[c.msgIdx] || usedPrompt[c.promptIdx] {
			continue
		}
		dedupedMsg[c.msgIdx] = true
		usedPrompt[c.promptIdx] = true
	}

	msgSeq := 0
	addMsg := func(e agentapi.Entry, at time.Time) {
		if !at.IsZero() {
			e.Time = at.UTC().Format(time.RFC3339Nano)
		}
		items = append(items, activityItem{entry: e, at: at, sourceOrder: 1, seq: msgSeq})
		msgSeq++
	}

	for i, m := range msgs {
		if webIDs[m.ID] || dedupedMsg[i] {
			continue
		}
		fromHire := m.From.ID == full || m.senderMain == full
		toHire := m.To.ID == full || m.recipientMain == full
		if !fromHire && !toHire {
			continue
		}
		src := ""
		switch {
		case m.web:
			src = "Console"
		case s.sourceLabel(org, m.Via) != "":
			src = s.sourceLabel(org, m.Via)
		case m.From.Kind != kindPerson && m.To.Kind != kindPerson:
			src = "Agent"
		}
		at := messageTimestamp(m.Message)

		switch m.Kind {
		case kindSend:
			if fromHire {
				label := joinMeta(src, "to "+peerLabel(m.To))
				if m.Error != nil {
					addMsg(agentapi.Entry{Type: "error", From: label, Text: failedText(m.Text, m.Error)}, at)
				} else {
					addMsg(agentapi.Entry{Type: "assistant", From: label, Text: m.Text}, at)
				}
			} else {
				label := joinMeta(src, "from "+peerLabel(m.From))
				if m.Error != nil {
					addMsg(agentapi.Entry{Type: "error", From: label, Text: failedText(m.Text, m.Error)}, at)
				} else {
					addMsg(agentapi.Entry{Type: "user", From: label, Text: m.Text}, at)
				}
			}
		case kindAsk:
			if fromHire {
				addMsg(agentapi.Entry{Type: "assistant", From: joinMeta(src, "ask to "+peerLabel(m.To)), Text: m.Text}, at)
			} else {
				addMsg(agentapi.Entry{Type: "user", From: joinMeta(src, "ask from "+peerLabel(m.From)), Text: m.Text}, at)
			}
			answerAt := at
			if m.AnswerAt > 0 {
				answerAt = time.UnixMilli(m.AnswerAt).UTC()
			}
			switch {
			case m.Error != nil:
				dir := "ask from " + peerLabel(m.From)
				if fromHire {
					dir = "ask to " + peerLabel(m.To)
				}
				addMsg(agentapi.Entry{Type: "error", From: joinMeta(src, dir), Text: failedText("", m.Error)}, answerAt)
			case m.Answer != "":
				if fromHire {
					addMsg(agentapi.Entry{Type: "user", From: joinMeta(src, "answer from "+peerLabel(m.To)), Text: m.Answer}, answerAt)
				} else {
					addMsg(agentapi.Entry{Type: "assistant", From: joinMeta(src, "answer to "+peerLabel(m.From)), Text: m.Answer}, answerAt)
				}
			}
		}
	}

	slices.SortFunc(items, func(a, b activityItem) int {
		return cmp.Or(
			a.at.Compare(b.at),
			cmp.Compare(a.sourceOrder, b.sourceOrder),
			cmp.Compare(a.seq, b.seq),
		)
	})

	entries := make([]agentapi.Entry, len(items))
	for i, item := range items {
		entries[i] = item.entry
	}
	entries = agentapi.KeepLast(entries, last, func(e agentapi.Entry) bool { return e.Type != "tool" && e.Type != "compacted" })
	if entries == nil {
		entries = []agentapi.Entry{}
	}
	return entries, nil
}
