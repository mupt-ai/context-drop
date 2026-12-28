package orgserver

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
)

// Messages are what the org's members said to each other through Context Drop, whatever carried it: every
// message to or from a person, and every message and question one agent sent another. The rows addressed to a
// person are their inbox. What a machine or a mod sends an agent is not kept, as nobody in particular said it.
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

// goneSchema drops what messages, links, and keys replaced. It held what people and agents said, which
// nothing would sweep any more.
const goneSchema = `
DROP TABLE IF EXISTS chat_messages;
DROP TABLE IF EXISTS receipts;
DROP TABLE IF EXISTS api_keys;
DELETE FROM extension_state WHERE name = 'api';
DELETE FROM extension_log WHERE name LIKE 'api/%'`

// DefaultMessagesKept is how long a server keeps messages unless it is told otherwise, and the longest one
// told to keep none holds a message its person has not read.
const DefaultMessagesKept = 30 * 24 * time.Hour

// Kinds of message.
const (
	kindSend = "send"
	kindAsk  = "ask"
)

// What a member is when it is no agent; an agent's kind is its harness.
const (
	kindPerson  = "person"
	kindMachine = "machine"
	kindMod     = "mod"
)

// Member is who a message is from or to: an agent's org ID, a person's ID, or for a sender that is neither, the
// name of its machine or mod. The name and kind are the ones it had when the message was sent, so the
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
	ID string `json:"id"`
	// Conv is the conversation it belongs to: the two members, whichever sent it.
	Conv string `json:"conv"`
	At   int64  `json:"at"` // Unix milliseconds
	// Kind is send, or ask for a question a copy of the recipient answered.
	Kind string `json:"kind"`
	From Member `json:"from"`
	To   Member `json:"to"`
	Text string `json:"text"`
	// Human is set when the server knows a person sent it (pool.Origin.Human).
	Human bool `json:"human,omitempty"`
	// ReplyTo is the message it answers, by its ID.
	ReplyTo string `json:"reply_to,omitempty"`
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
	Via   string      `json:"via,omitempty"`
	Error *pool.Error `json:"error,omitempty"`
	// Receipt is whether the recipient took a delivered message in: "waiting" while the server watches an
	// agent for it (see receipts.go), "read" once it did, at ReadAt, and "ended" for an agent that ended
	// first. It is empty when nobody can tell, and for a person who has not read it.
	Receipt string `json:"receipt,omitempty"`
	ReadAt  int64  `json:"read_at,omitempty"`
}

// conversationID names the conversation between two members, whichever of them is given first.
func conversationID(a, b string) string {
	sum := sha256.Sum256([]byte(min(a, b) + "\n" + max(a, b)))
	return hex.EncodeToString(sum[:8])
}

// messageID makes a message's ID. It starts with the time to the nanosecond, so IDs sort in the order
// the messages were kept.
func messageID(at time.Time) string { return fmt.Sprintf("%016x%s", at.UnixNano(), newID()) }

// kindOfSession is the agent kind each session ID prefix stands for, for an agent presence no longer
// lists.
var kindOfSession = map[string]string{"cc": "claude", "cx": "codex", "pi": "pi", "oc": "opencode", "ag": "agy"}

// members returns how to describe an org's people and agents in a message: an agent by what its machine reports now.
func (s *Server) members(org string) func(id string) Member {
	list, err := s.store.Agents(org)
	if err != nil {
		s.log.Warn("presence", "err", err)
	}
	known := make(map[string]pool.Agent, len(list))
	for _, a := range list {
		known[a.ID] = a
	}
	return func(id string) Member {
		if pool.IsPersonID(id) {
			return Member{ID: id, Name: s.store.nameOf(id), Kind: kindPerson}
		}
		out := Member{ID: id}
		// Bounded, so reports that name each other as roots end.
		for at, n := known[id], len(known); n > 0 && at.Role == pool.RoleSubagent && at.Root != ""; n-- {
			at = known[at.Root]
			if at.Role == pool.RoleMain {
				out.main = at.ID
			}
		}
		if a, ok := known[id]; ok {
			out.Kind = a.Kind
			out.Name = clip(strings.Join(strings.Fields(cmp.Or(a.Name, a.AgentType)), " "), 80)
		}
		if _, session, ok := pool.SplitID(id); ok && out.Kind == "" {
			out.Kind = kindOfSession[session[:2]]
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

// readers are who alone may read a message: the people at its ends, or else the people whose hires at its
// ends keep what they say and hear to themselves. With only one of them it is both, and both are empty for a
// message anyone in the org may read, which is what readableBy goes by.
func (s *Server) readers(org string, m Message) (reader, other string, err error) {
	var a, b string
	if m.From.Kind == kindPerson {
		a = m.From.ID
	}
	if m.To.Kind == kindPerson {
		b = m.To.ID
	}
	if a+b == "" {
		if a, err = s.privateTo(org, m.From.ID); err != nil {
			return "", "", err
		}
		if b, err = s.privateTo(org, m.To.ID); err != nil {
			return "", "", err
		}
	}
	return cmp.Or(a, b), cmp.Or(b, a), nil
}

// privateTo is the person who alone reads what an agent says and hears, or "" when anyone in the org may.
func (s *Server) privateTo(org, agent string) (string, error) {
	machine, _, ok := pool.SplitID(agent)
	if !ok || !pool.IsAgentMachine(machine) {
		return "", nil
	}
	for _, e := range s.Extensions {
		if k, ok := e.(sdk.Keeper); ok {
			if who, err := k.PrivateTo(org, machine); who != "" || err != nil {
				return who, err
			}
		}
	}
	return "", nil
}

// keepMessage keeps a message and returns its ID, or "" when it was not kept. One to a person always is, for
// them to read; one to an agent, when a person or an agent sent it and the server keeps messages.
func (s *Server) keepMessage(org string, m Message) (string, error) {
	_, _, fromAgent := pool.SplitID(m.From.ID)
	if m.To.Kind != kindPerson && (!s.keepsMessages() || m.From.Kind != kindPerson && !fromAgent) {
		return "", nil
	}
	reader, other, err := s.readers(org, m)
	if err != nil {
		return "", err
	}
	// The ID is made when the message is kept, not when it was sent, so a reader that asks for what is
	// newer than the last message it saw never misses one that took a while to deliver.
	at := time.Now()
	m.ID, m.At, m.Conv = messageID(at), at.UnixMilli(), conversationID(m.From.ID, m.To.ID)
	var code, msg string
	if m.Error != nil {
		code, msg = m.Error.Code, m.Error.Message
	}
	_, err = s.store.db.Exec(`INSERT INTO messages (id, org, conv, at, kind, sender, sender_name, sender_kind, sender_main,
			recipient, recipient_name, recipient_kind, recipient_main, reader, other_reader, human, reply_to,
			body, answer, answer_at, batch, batch_size, via, error_code, error, receipt, read_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, org, m.Conv, m.At, m.Kind, m.From.ID, m.From.Name, m.From.Kind, m.From.main,
		m.To.ID, m.To.Name, m.To.Kind, m.To.main, reader, other, m.Human, m.ReplyTo,
		m.Text, m.Answer, m.AnswerAt, m.Batch, m.BatchSize, m.Via, code, msg, m.Receipt, m.ReadAt)
	if err != nil {
		return "", err
	}
	s.store.changed.Store(true)
	return m.ID, nil
}

// keepSent keeps a message that was handed to an agent as text, or refused, as res says, and returns its ID. It
// watches for the agent to take the text in, for the extension that delivered it (ext and w, empty when none
// did) as well (see receipts.go). A failure is logged: the message itself has gone where it was going.
func (s *Server) keepSent(org string, m Message, text string, res pool.SendResult, ext string, w sdk.Watch) string {
	m.Via, m.Error = res.Via, res.Error
	watched := m.Kind == kindSend && res.Error == nil && res.At > 0
	if watched {
		m.Receipt = receiptWaiting
	}
	id, err := s.keepMessage(org, m)
	if err != nil {
		s.log.Warn("keeping a message", "org", org, "err", err)
	}
	if watched && (id != "" || ext != "") && !s.watch(org, m.To.ID, text, res, ext, w, id) && id != "" {
		_, _ = s.store.db.Exec(`UPDATE messages SET receipt = '' WHERE org = ? AND id = ?`, org, id)
	}
	return id
}

// answerMessage adds to a kept question what it came back with: the answer, or why there is none.
func (s *Server) answerMessage(org, id, answer string, perr *pool.Error) {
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

// sweepMessages forgets messages older than kept. A server that keeps none has only what people have yet to
// read, which it holds for DefaultMessagesKept at most.
func (s *Store) sweepMessages(kept time.Duration) error {
	if kept > 0 {
		_, err := s.db.Exec(`DELETE FROM messages WHERE at < ?`, time.Now().Add(-kept).UnixMilli())
		return err
	}
	_, err := s.db.Exec(`DELETE FROM messages WHERE at < ? OR read_at > 0 OR recipient_kind <> ?`, time.Now().Add(-DefaultMessagesKept).UnixMilli(), kindPerson)
	return err
}
