package orgserver

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/server/db"
)

// How messages are read: the ones each reader may, a conversation or a search at a time.

const (
	// textShown is how much of a message a page of messages carries, in characters; the console asks
	// for the rest of a longer one when its reader opens it.
	textShown = 12000
	// textPreview is how much of its latest message a conversation in the list carries.
	textPreview = 280
	// messagePage is how many messages one look at a conversation returns, maxConversations how many
	// conversations the list holds, and maxFound how many messages a search finds.
	messagePage      = 60
	maxConversations = 300
	maxFound         = 50
	// foundShown is how much of a found message comes back around the words that matched.
	foundShown = 220
)

// Conversation is two members and what they have said to each other.
type Conversation struct {
	ID string `json:"id"`
	// A sent the first message; B is the other member.
	A       Member  `json:"a"`
	B       Member  `json:"b"`
	Count   int     `json:"count"`
	Unread  int     `json:"unread"` // messages to the reader they have yet to read
	Started int64   `json:"started"`
	Last    Message `json:"last"`
}

// messageColumns are a message's columns as readers select them, from the table or its alias t: the text
// and the answer cut to a length, each with whether there was more.
func messageColumns(t string) string {
	if t != "" {
		t += "."
	}
	return strings.ReplaceAll(`T.id, T.conv, T.at, T.kind, T.sender, T.sender_name, T.sender_kind, T.recipient, T.recipient_name, T.recipient_kind,
	substr(T.body, 1, ?), CASE WHEN length(T.body) > ? THEN 1 ELSE 0 END, substr(T.answer, 1, ?), CASE WHEN length(T.answer) > ? THEN 1 ELSE 0 END,
	T.human, T.reply_to, T.thread, T.answer_at, T.batch, T.batch_size, T.via, T.error_code, T.error, T.receipt, T.read_at, COALESCE((SELECT metadata FROM web_messages WHERE message_id = T.id), 'null')`, "T.", t)
}

// cutTo is messageColumns' arguments for showing at most n characters.
func cutTo(n int) []any { return []any{n, n, n, n} }

// readable is the condition that picks the messages of an org that reader may read, for every query that shows
// any: what anyone in the org may read, and what is theirs alone. An app's key reads only the latter. reader is a
// person's ID or a key's, or "" for anyone and anything else, such as a machine, an agent, or a hire. See
// readers. The console uses webPrefix with a person ID to require web provenance as well.
func readable(org, reader string) (cond string, args []any) {
	if user, web := strings.CutPrefix(reader, webPrefix); web {
		return `org = ? AND ? IN (reader, other_reader) AND ? IN (sender, recipient) AND id IN (SELECT message_id FROM web_messages)`, []any{org, user, user}
	}
	if strings.HasPrefix(reader, keyPrefix) {
		return `org = ? AND ? IN (reader, other_reader)`, []any{org, reader}
	}
	return `org = ? AND (reader = '' OR (? <> '' AND ? IN (reader, other_reader)))`, []any{org, reader, reader}
}

type scanner interface{ Scan(dest ...any) error }

// scanMessage reads one row of messageColumns, after any columns of the caller's own.
func scanMessage(row scanner, before ...any) (Message, error) {
	var m Message
	var cutText, cutAnswer int
	var code, msg, files string
	dest := append(before, &m.ID, &m.Conv, &m.At, &m.Kind, &m.From.ID, &m.From.Name, &m.From.Kind, &m.To.ID, &m.To.Name, &m.To.Kind,
		&m.Text, &cutText, &m.Answer, &cutAnswer, &m.Human, &m.ReplyTo, &m.Thread, &m.AnswerAt, &m.Batch, &m.BatchSize, &m.Via, &code, &msg, &m.Receipt, &m.ReadAt, &files)
	if err := row.Scan(dest...); err != nil {
		return m, err
	}
	if strings.HasPrefix(files, "{") {
		var meta webMetadata
		if err := json.Unmarshal([]byte(files), &meta); err != nil {
			return m, err
		}
		m.ClientID, m.Files = meta.ClientID, meta.Files
	} else if err := json.Unmarshal([]byte(files), &m.Files); err != nil {
		return m, err
	}
	m.Cut = cutText+cutAnswer > 0
	if code != "" {
		m.Error = &pool.Error{Code: code, Message: msg}
	}
	// A crash can interrupt delivery after saving but before recording the result.
	if m.Receipt == receiptSending && time.Since(time.UnixMilli(m.At)) >= handoffShown {
		m.Receipt = "unconfirmed"
	}
	m.Pending = m.Kind == kindAsk && m.AnswerAt == 0 && m.Error == nil && time.Since(time.UnixMilli(m.At)) < askShown
	return m, nil
}

// askShown is how long a question nobody has answered shows as still being answered: as long as the
// server waits for an answer. One left unanswered after that, as when the server stopped, never got one.
const askShown = pool.AskWait + time.Minute

const handoffShown = 2 * time.Minute

// LatestMessage returns the ID of the newest message a reader may read and how many there are. seen changes whenever a
// reader's copy of the org's messages would: a message was kept or swept, a question was answered, or
// one stopped waiting for an answer, or a message was taken in or stopped being watched.
func (s *Store) LatestMessage(org, reader string) (latest string, total int, seen string, err error) {
	var answered, waiting, read, watched, sending, expired int64
	cond, args := readable(org, reader)
	err = s.db.QueryRow(`SELECT COALESCE(max(id), ''), count(*), COALESCE(max(answer_at), 0),
		COALESCE(sum(CASE WHEN kind = ? AND answer_at = 0 AND error_code = '' AND at > ? THEN 1 ELSE 0 END), 0),
		COALESCE(max(read_at), 0), COALESCE(sum(CASE WHEN receipt = ? THEN 1 ELSE 0 END), 0),
		COALESCE(sum(CASE WHEN receipt = ? THEN 1 ELSE 0 END), 0),
		COALESCE(sum(CASE WHEN receipt = ? AND at <= ? THEN 1 ELSE 0 END), 0)
		FROM messages WHERE `+cond, append([]any{kindAsk, time.Now().Add(-askShown).UnixMilli(), receiptWaiting, receiptSending, receiptSending, time.Now().Add(-handoffShown).UnixMilli()}, args...)...).Scan(&latest, &total, &answered, &waiting, &read, &watched, &sending, &expired)
	return latest, total, fmt.Sprintf("%s.%d.%d.%d.%d.%d.%d.%d", latest, total, answered, waiting, read, watched, sending, expired), err
}

// Conversations returns the conversations a reader may read, the one with the newest message first. The console
// lists these; an older one is still read by its ID.
func (s *Store) Conversations(org, reader string) ([]Conversation, error) {
	return s.conversations(org, reader, "")
}

// Conversation returns one conversation, or nil when none of its messages are kept.
func (s *Store) Conversation(org, reader, conv string) (*Conversation, error) {
	if conv == "" {
		return nil, nil
	}
	found, err := s.conversations(org, reader, conv)
	if err != nil || len(found) == 0 {
		return nil, err
	}
	return &found[0], nil
}

// conversations returns the newest conversations, or only the one named.
func (s *Store) conversations(org, reader, conv string) ([]Conversation, error) {
	cond, may := readable(org, reader)
	args := append(append(cutTo(textPreview), strings.TrimPrefix(reader, webPrefix)), may...)
	if conv != "" {
		cond += ` AND conv = ?`
		args = append(args, conv)
	}
	rows, err := s.db.Query(`SELECT c.n, c.unread, f.at, f.sender, `+messageColumns("m")+`
		FROM (SELECT conv, count(*) AS n, min(id) AS first_id, max(id) AS last_id,
			sum(CASE WHEN recipient = ? AND read_at = 0 THEN 1 ELSE 0 END) AS unread FROM messages WHERE `+cond+` GROUP BY conv) c
		JOIN messages m ON m.id = c.last_id
		JOIN messages f ON f.id = c.first_id
		ORDER BY m.id DESC LIMIT ?`, append(args, maxConversations)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Conversation{}
	for rows.Next() {
		var c Conversation
		var starter string
		if c.Last, err = scanMessage(rows, &c.Count, &c.Unread, &c.Started, &starter); err != nil {
			return nil, err
		}
		// Each member is named as the latest message names it; whoever sent the first one comes first.
		c.ID, c.A, c.B = c.Last.Conv, c.Last.From, c.Last.To
		if c.B.ID == starter {
			c.A, c.B = c.B, c.A
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// messageWindow says which messages of a conversation to return: the newest, or those on one side of a
// message, or those around it, at most limit of them. thread keeps to one of an app's own conversations, and whole
// has long ones in full.
type messageWindow struct {
	before, after, around, thread string
	limit                         int
	whole                         bool
}

// Messages returns a page of a conversation, oldest first, and whether there are older and newer
// messages than the page holds. An empty conv is every conversation the reader may read.
func (s *Store) Messages(org, reader, conv string, win messageWindow) (msgs []Message, older, newer bool, err error) {
	page := func(cond, order string, limit int, arg string) ([]Message, bool, error) {
		may, args := readable(org, reader)
		q := `SELECT ` + messageColumns("") + ` FROM messages WHERE ` + may
		shown := textShown
		if win.whole {
			shown = 1 << 30
		}
		args = append(cutTo(shown), args...)
		if conv != "" {
			q += ` AND conv = ?`
			args = append(args, conv)
		}
		if win.thread != "" {
			q += ` AND thread = ?`
			args = append(args, win.thread)
		}
		if cond != "" {
			q += ` AND ` + cond
			args = append(args, arg)
		}
		rows, err := s.db.Query(q+` ORDER BY id `+order+` LIMIT ?`, append(args, limit+1)...)
		if err != nil {
			return nil, false, err
		}
		defer rows.Close()
		var out []Message
		for rows.Next() {
			m, err := scanMessage(rows)
			if err != nil {
				return nil, false, err
			}
			out = append(out, m)
		}
		more := len(out) > limit
		if more {
			out = out[:limit]
		}
		if order == "DESC" {
			slices.Reverse(out)
		}
		return out, more, rows.Err()
	}
	switch {
	case win.around != "":
		var first, rest []Message
		if first, older, err = page(`id < ?`, "DESC", win.limit/2, win.around); err != nil {
			return nil, false, false, err
		}
		if rest, newer, err = page(`id >= ?`, "ASC", win.limit/2, win.around); err != nil {
			return nil, false, false, err
		}
		msgs = append(first, rest...)
	case win.after != "":
		msgs, newer, err = page(`id > ?`, "ASC", win.limit, win.after)
	case win.before != "":
		msgs, older, err = page(`id < ?`, "DESC", win.limit, win.before)
	default:
		msgs, older, err = page("", "DESC", win.limit, "")
	}
	if msgs == nil {
		msgs = []Message{}
	}
	return msgs, older, newer, err
}

// Message returns one message whole.
func (s *Store) Message(org, reader, id string) (Message, error) {
	cond, args := readable(org, reader)
	m, err := scanMessage(s.db.QueryRow(`SELECT `+messageColumns("")+` FROM messages WHERE `+cond+` AND id = ?`,
		append(append(cutTo(1<<30), args...), id)...))
	if db.NoRows(err) {
		return m, fmt.Errorf("message %w", ErrNotFound)
	}
	return m, err
}

// Batch returns the messages of one group send: who it went to, and whether each got it.
func (s *Store) Batch(org, reader, batch string) ([]Message, error) {
	cond, args := readable(org, reader)
	rows, err := s.db.Query(`SELECT `+messageColumns("")+` FROM messages WHERE `+cond+` AND batch = ? ORDER BY id LIMIT 500`,
		append(append(cutTo(0), args...), batch)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Message{}
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		m.Cut = false // only who and whether: the text is the message's own
		out = append(out, m)
	}
	return out, rows.Err()
}

// Search returns the newest messages that hold q in what was said or in who said it, newest first.
// Each comes back as the part of it around the first match. An empty conv searches every conversation.
func (s *Store) Search(org, reader, q, conv string) ([]Message, error) {
	q = strings.ToLower(strings.TrimSpace(q))
	if q == "" {
		return []Message{}, nil
	}
	like := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q) + "%"
	var where []string
	cond, may := readable(org, reader)
	args := append(cutTo(1<<30), may...)
	for _, col := range []string{"body", "answer", "sender_name", "recipient_name", "sender", "recipient"} {
		where = append(where, `lower(`+col+`) LIKE ? ESCAPE '\'`)
		args = append(args, like)
	}
	scope := ""
	if conv != "" {
		scope, args = " AND conv = ?", append(args, conv)
	}
	rows, err := s.db.Query(`SELECT `+messageColumns("")+` FROM messages WHERE `+cond+` AND (`+strings.Join(where, " OR ")+`)`+scope+`
		ORDER BY id DESC LIMIT ?`, append(args, maxFound)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Message{}
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		// A match in the answer shows the answer; anything else shows the message.
		if !strings.Contains(strings.ToLower(m.Text), q) && strings.Contains(strings.ToLower(m.Answer), q) {
			m.Text = m.Answer
		}
		m.Text, m.Answer = around(m.Text, q, foundShown), ""
		m.Cut = true
		out = append(out, m)
	}
	return out, rows.Err()
}

// around returns about n characters of text around the first place q is in it, on one line, with an
// ellipsis where text was left out. Text without q gives its start.
func around(text, q string, n int) string {
	text = strings.Join(strings.Fields(text), " ")
	at := 0
	// Lowering a string keeps its count of characters, so a place in the lowered text is the same place
	// in the text.
	if low := strings.ToLower(text); strings.Contains(low, q) {
		at = utf8.RuneCountInString(low[:strings.Index(low, q)])
	}
	r := []rune(text)
	start := max(0, at-n/5)
	end := min(len(r), start+n)
	out := string(r[start:end])
	if start > 0 {
		out = "…" + out
	}
	if end < len(r) {
		out += "…"
	}
	return out
}

// Unread is how many messages to a person they have yet to read.
func (s *Store) Unread(org, userID string) (n int, err error) {
	cond, args := readable(org, userID)
	err = s.db.QueryRow(`SELECT count(*) FROM messages WHERE `+cond+` AND recipient = ? AND read_at = 0`, append(args, strings.TrimPrefix(userID, webPrefix))...).Scan(&n)
	return n, err
}

// MarkRead says that a person has read the messages to them from one to another, by their IDs: in one
// conversation, or with an empty conv in all of them. An empty first is the oldest.
func (s *Store) MarkRead(org, userID, conv, first, last string) error {
	cond, args := readable(org, userID)
	args = append([]any{time.Now().UnixMilli(), receiptRead}, args...)
	return s.exec(`UPDATE messages SET read_at = ?, receipt = ? WHERE `+cond+` AND recipient = ? AND read_at = 0 AND id >= ? AND id <= ? AND ? IN ('', conv)`,
		append(args, strings.TrimPrefix(userID, webPrefix), first, last, conv)...)
}
