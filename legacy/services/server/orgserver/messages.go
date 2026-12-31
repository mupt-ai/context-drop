package orgserver

import (
	"cmp"
	"fmt"
	"regexp"
	"strings"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

// Messages are what the org's members said to each other through Context Drop, whatever carried it: every
// message to or from a person or an app with a key to one hire, and every message and question one agent sent
// another. The rows addressed to a person, or an app's key, are their inbox. What a machine or a mod sends an agent is not kept, as nobody in particular said it.
//
// Unlike the activity log, these rows hold what was said, so they are kept a shorter time (MessagesKept).

const messageSchema = `
CREATE TABLE IF NOT EXISTS messages (
	id TEXT PRIMARY KEY,
	org TEXT NOT NULL,
	conv TEXT NOT NULL,
	at BIGINT NOT NULL,
	kind TEXT NOT NULL,
	sender TEXT NOT NULL,
	sender_name TEXT NOT NULL,
	sender_kind TEXT NOT NULL,
	sender_main TEXT NOT NULL,
	recipient TEXT NOT NULL,
	recipient_name TEXT NOT NULL,
	recipient_kind TEXT NOT NULL,
	recipient_main TEXT NOT NULL,
	reader TEXT NOT NULL,
	other_reader TEXT NOT NULL,
	human BOOLEAN NOT NULL,
	reply_to TEXT NOT NULL,
	thread TEXT NOT NULL,
	body TEXT NOT NULL,
	answer TEXT NOT NULL,
	answer_at BIGINT NOT NULL,
	batch TEXT NOT NULL,
	batch_size INTEGER NOT NULL,
	via TEXT NOT NULL,
	error_code TEXT NOT NULL,
	error TEXT NOT NULL,
	receipt TEXT NOT NULL,
	read_at BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS messages_conv ON messages(org, conv, id);
CREATE INDEX IF NOT EXISTS messages_org ON messages(org, id);
CREATE INDEX IF NOT EXISTS messages_inbox ON messages(org, recipient, id);
CREATE INDEX IF NOT EXISTS messages_batch ON messages(org, batch)`

// Before the members redesign, chat_messages held only the org's shared agent
// conversations. Preserve their IDs so old links and browser read positions
// still work. On fresh installations the empty table makes the same migration
// work on SQLite and Postgres. The copy and drop share the schema transaction.
const migrateAgentChat = `
CREATE TABLE IF NOT EXISTS chat_messages AS SELECT * FROM messages WHERE FALSE;
INSERT INTO messages (id, org, conv, at, kind, sender, sender_name, sender_kind, sender_main,
    recipient, recipient_name, recipient_kind, recipient_main, reader, other_reader, human,
    reply_to, thread, body, answer, answer_at, batch, batch_size, via, error_code, error, receipt, read_at)
SELECT id, org, conv, at, kind, sender, sender_name, sender_kind, sender_main,
    recipient, recipient_name, recipient_kind, recipient_main, '', '', FALSE,
    '', '', body, answer, answer_at, batch, batch_size, via, error_code, error, receipt, read_at
FROM chat_messages WHERE kind IN ('send', 'ask') AND sender LIKE '%/%' AND recipient LIKE '%/%'
ON CONFLICT (id) DO NOTHING;
DROP TABLE chat_messages`

// goneSchema drops what messages, links, and keys replaced. It held what people and agents said, which
// nothing would sweep any more.
const goneSchema = `
DROP TABLE IF EXISTS receipts;
DROP TABLE IF EXISTS api_keys;
DROP TABLE IF EXISTS api_sends;
DELETE FROM extension_state WHERE name = 'api' OR name LIKE 'agents-api/%';
DELETE FROM extension_log WHERE name LIKE 'api/%' OR name LIKE 'agents-api/%'`

// DefaultMessagesKept is how long a server keeps messages unless it is told otherwise, and the longest one
// told to keep none holds a message its person has not read.
const DefaultMessagesKept = 30 * 24 * time.Hour

// Kinds of message.
const (
	kindSend = "send"
	kindAsk  = "ask"
	// kindDone tells an app that a hire is done with its message, or, with an error, gave up on it.
	kindDone = "done"
)

// What a member is when it is no agent; an agent's kind is its harness.
const (
	kindPerson  = "person"
	kindMachine = "machine"
	kindMod     = "mod"
	kindApp     = "app"
)

// Member is who a message is from or to: an agent's org ID, a person's ID, an app's key, or for a sender that is
// none of them, the name of its machine or mod. The name and kind are the ones it had when the message was sent, so the
// conversation still reads after an agent's session has ended.
type Member struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	Kind string `json:"kind,omitempty"`
	// main is the agent a subagent runs in, however deep, and empty for any other. It is kept with a
	// message, as a subagent is soon gone.
	main string
}

// Message is one message as the console shows it.
type Message struct {
	plan     *agentapi.WebPlan
	web      bool
	after    string
	ClientID string `json:"client_id,omitempty"`
	uploads  []webFile
	Files    []webFile `json:"files,omitempty"`
	ID       string    `json:"id"`
	// Conv is the conversation it belongs to: the two members, whichever sent it.
	Conv string `json:"conv"`
	At   int64  `json:"at"` // Unix milliseconds
	// Kind is send, ask for a question a copy of the recipient answered, or done from a hire to an app.
	Kind string `json:"kind"`
	From Member `json:"from"`
	To   Member `json:"to"`
	Text string `json:"text"`
	// Human is set when the server knows a person sent it (agentapi.Origin.Human).
	Human bool `json:"human,omitempty"`
	// ReplyTo is the message it answers, by its ID.
	ReplyTo string `json:"reply_to,omitempty"`
	// Thread is an app's own name for the conversation with a hire that the message is in.
	Thread string `json:"thread,omitempty"`
	// Answer is what a question came back with, and AnswerAt when. Pending is set while it is still
	// being answered.
	Answer   string `json:"answer,omitempty"`
	AnswerAt int64  `json:"answer_at,omitempty"`
	Pending  bool   `json:"pending,omitempty"`
	// Cut is set when Text or Answer is only the start of it.
	Cut bool `json:"cut,omitempty"`
	// Batch names the group send a message was part of, and BatchSize how many members it went to.
	Batch     string `json:"batch,omitempty"`
	BatchSize int    `json:"batch_size,omitempty"`
	// Via is how it was delivered; Error is why it was not.
	Via   string          `json:"via,omitempty"`
	Error *agentapi.Error `json:"error,omitempty"`
	// Receipt is "sending" during web handoff or "unconfirmed" if it timed out, then whether the recipient took a delivered message in: "waiting" while the server watches an
	// agent for it (see receipts.go), "read" once it did, at ReadAt, and "ended" for an agent that ended
	// first. It is empty when nobody can tell, and for a person who has not read it.
	Receipt string `json:"receipt,omitempty"`
	ReadAt  int64  `json:"read_at,omitempty"`
}

// conversationID names the conversation between two members, whichever of them is given first.
func conversationID(a, b string) string { return agentapi.ConversationID(a, b) }

// messageID makes a message's ID. It starts with the time to the nanosecond, so IDs sort in the order
// the messages were kept.
func messageID(at time.Time) string { return fmt.Sprintf("%016x%s", at.UnixNano(), newID()) }

var messageIDShape = regexp.MustCompile(`^[0-9a-f]{40}$`)

// members returns how to describe an org's people and agents in a message: an agent by what its machine reports now.
func (s *Server) members(org string) func(id string) Member {
	list, err := s.store.Agents(org)
	if err != nil {
		s.log.Warn("presence", "err", err)
	}
	known := make(map[string]agentapi.Agent, len(list))
	for _, a := range list {
		known[a.ID] = a
	}
	return func(id string) Member {
		if agentapi.IsPersonID(id) {
			return Member{ID: id, Name: s.store.nameOf(id), Kind: kindPerson}
		}
		out := Member{ID: id}
		// Bounded, so reports that name each other as roots end.
		for at, n := known[id], len(known); n > 0 && at.Role == agentapi.RoleSubagent && at.Root != ""; n-- {
			at = known[at.Root]
			if at.Role == agentapi.RoleMain {
				out.main = at.ID
			}
		}
		if a, ok := known[id]; ok {
			out.Kind = a.Kind
			out.Name = clip(strings.Join(strings.Fields(cmp.Or(a.Name, a.AgentType)), " "), 80)
		}
		if _, session, ok := agentapi.SplitID(id); ok && out.Kind == "" {
			out.Kind = agentapi.KindOf(session)
		}
		return out
	}
}

// clip cuts s to at most n characters.
func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// keepsMessages reports whether this server keeps messages, beyond the ones people have yet to read.
func (s *Server) keepsMessages() bool { return s.MessagesKept > 0 }

// alone is id when it is a person's or an app's key, who alone read what they send and get, and else "".
func alone(id string) string {
	if agentapi.IsPersonID(id) || strings.HasPrefix(id, keyPrefix) {
		return id
	}
	return ""
}

// readers are who alone may read a message: the people and apps at its ends. With only one of them it is reader, and
// reader is empty for a message anyone in the org may read (see readable).
func readers(m Message) (reader, other string) {
	a, b := alone(m.From.ID), alone(m.To.ID)
	return cmp.Or(a, b), b
}

// keepMessage keeps a message and returns its ID, or "" when it was not kept. One to a person or an app always is,
// for them to read; one to an agent, when one of them or an agent sent it and the server keeps messages.
func (s *Server) keepMessage(org string, m Message) (string, error) {
	if alone(m.To.ID) == "" && !(s.keepsMessages() && (alone(m.From.ID) != "" || isAgent(m.From.ID))) {
		return "", nil
	}
	reader, other := readers(m)
	var id string
	var err error
	if m.web {
		id, err = s.store.saveWebMessage(org, m, reader, other)
	} else {
		id, err = insertMessage(s.store.db, org, m, reader, other)
	}
	if err == nil {
		s.store.changed.Store(true)
	}
	return id, err
}

// insertMessage writes a message that reader and other alone may read, or anyone when they are empty.
func insertMessage(q querier, org string, m Message, reader, other string) (string, error) {
	// The ID is made when the message is kept, not when it was sent, so a reader that asks for what is
	// newer than the last message it saw never misses one that took a while to deliver.
	at := time.Now()
	m.ID, m.At, m.Conv = cmp.Or(m.ID, messageID(at)), at.UnixMilli(), conversationID(m.From.ID, m.To.ID)
	var code, msg string
	if m.Error != nil {
		code, msg = m.Error.Code, m.Error.Message
	}
	_, err := q.Exec(`INSERT INTO messages (id, org, conv, at, kind, sender, sender_name, sender_kind, sender_main,
			recipient, recipient_name, recipient_kind, recipient_main, reader, other_reader, human, reply_to, thread,
			body, answer, answer_at, batch, batch_size, via, error_code, error, receipt, read_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, org, m.Conv, m.At, m.Kind, m.From.ID, m.From.Name, m.From.Kind, m.From.main,
		m.To.ID, m.To.Name, m.To.Kind, m.To.main, reader, other, m.Human, m.ReplyTo, m.Thread,
		m.Text, m.Answer, m.AnswerAt, m.Batch, m.BatchSize, m.Via, code, msg, m.Receipt, m.ReadAt)
	return m.ID, err
}

// keepSent keeps a message that was handed to an agent as text, or refused, as res says, and returns its ID. It
// watches for the agent to take the text in, for the extension that delivered it (ext and w, empty when none
// did) as well (see receipts.go). A failure is logged: the message itself has gone where it was going.
func (s *Server) keepSent(org string, m Message, text string, res agentapi.SendResult, ext string, w sdk.Watch) string {
	m.Via, m.Error, m.Receipt = res.Via, res.Error, ""
	watched := m.Kind == kindSend && res.Error == nil && res.At > 0
	if watched {
		m.Receipt = receiptWaiting
	}
	var id string
	var err error
	if m.web && m.ID != "" {
		id = m.ID
		var code, reason string
		if m.Error != nil {
			code, reason = m.Error.Code, m.Error.Message
		}
		// A fast worker can commit the input before handoff returns. Only
		// that commit proves a web hire read it, never an offer or queue removal.
		machine, _, _ := agentapi.SplitID(m.To.ID)
		if agentapi.IsAgentMachine(machine) {
			watched = false
		}
		err = s.store.exec("UPDATE messages SET via = ?, receipt = CASE WHEN read_at > 0 THEN receipt ELSE ? END, error_code = ?, error = ? WHERE org = ? AND id = ?", m.Via, m.Receipt, code, reason, org, id)
	} else {
		id, err = s.keepMessage(org, m)
	}
	if err != nil {
		s.log.Warn("keeping a message", "org", org, "err", err)
	}
	if watched && (id != "" || ext != "") && !s.watch(org, m.To.ID, text, res, ext, w, id) && id != "" {
		_, _ = s.store.db.Exec(`UPDATE messages SET receipt = '' WHERE org = ? AND id = ?`, org, id)
	}
	return id
}

// answerMessage adds to a kept question what it came back with: the answer, or why there is none.
func (s *Server) answerMessage(org, id, answer string, perr *agentapi.Error) {
	if id == "" {
		return
	}
	var code, msg string
	if perr != nil {
		code, msg = perr.Code, perr.Message
	}
	if _, err := s.store.db.Exec(`UPDATE messages SET answer = ?, answer_at = ?, error_code = ?, error = ? WHERE org = ? AND id = ?`,
		answer, time.Now().UnixMilli(), code, msg, org, id); err != nil {
		s.log.Warn("keeping an answer", "org", org, "err", err)
		return
	}
	s.store.changed.Store(true)
}

// sweepMessages forgets messages older than kept. A server that keeps none has only what people and apps have yet to
// read, which it holds for DefaultMessagesKept at most.
func (s *Store) sweepMessages(kept time.Duration) error {
	if err := s.deleteExpired(kept); err != nil {
		return err
	}
	if err := s.exec("DELETE FROM web_typing WHERE NOT EXISTS (SELECT 1 FROM messages WHERE id = message_id)"); err != nil {
		return err
	}
	if err := s.exec("DELETE FROM web_send_keys WHERE NOT EXISTS (SELECT 1 FROM messages WHERE id = message_id)"); err != nil {
		return err
	}
	return s.exec("DELETE FROM web_messages WHERE NOT EXISTS (SELECT 1 FROM messages WHERE id = message_id)")
}

func (s *Store) deleteExpired(kept time.Duration) error {
	if kept > 0 {
		_, err := s.db.Exec(`DELETE FROM messages WHERE at < ?`, time.Now().Add(-kept).UnixMilli())
		return err
	}
	_, err := s.db.Exec(`DELETE FROM messages WHERE at < ? OR read_at > 0 OR recipient_kind NOT IN (?, ?)`, time.Now().Add(-DefaultMessagesKept).UnixMilli(), kindPerson, kindApp)
	return err
}
