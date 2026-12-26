package orgserver

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// The console's Messages page shows what the org's agents said to each other: every message and question
// one agent sent another through Context Drop, as a conversation between the two. Only agents are in it.
// A message from a person at a terminal, from a mod, or from someone on Slack or Linear is not kept
// here, and neither is anything an agent sends to people: that lives where the people are.
//
// Unlike the activity log, these rows hold what was said, so they are kept a shorter time (ChatKept),
// and a server can keep none.

const chatSchema = `
CREATE TABLE IF NOT EXISTS chat_messages (
	id TEXT PRIMARY KEY,
	org TEXT NOT NULL,
	conv TEXT NOT NULL,
	at BIGINT NOT NULL,
	kind TEXT NOT NULL,
	sender TEXT NOT NULL,
	sender_name TEXT NOT NULL,
	sender_kind TEXT NOT NULL,
	recipient TEXT NOT NULL,
	recipient_name TEXT NOT NULL,
	recipient_kind TEXT NOT NULL,
	body TEXT NOT NULL,
	answer TEXT NOT NULL,
	answer_at BIGINT NOT NULL,
	batch TEXT NOT NULL,
	batch_size INTEGER NOT NULL,
	via TEXT NOT NULL,
	error_code TEXT NOT NULL,
	error TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS chat_messages_conv ON chat_messages(org, conv, id);
CREATE INDEX IF NOT EXISTS chat_messages_org ON chat_messages(org, id);
CREATE INDEX IF NOT EXISTS chat_messages_batch ON chat_messages(org, batch)`

const (
	// DefaultChatKept is how long a server keeps messages between agents unless it is told otherwise.
	DefaultChatKept = 30 * 24 * time.Hour
	// chatShown is how much of a message a page of messages carries, in characters; the console asks
	// for the rest of a longer one when its reader opens it.
	chatShown = 12000
	// chatPreview is how much of its latest message a conversation in the list carries.
	chatPreview = 280
	// chatPage is how many messages one look at a conversation returns, and chatConversations how many
	// conversations the list holds.
	chatPage          = 60
	chatConversations = 300
	chatFound         = 50
	// chatSnippet is how much of a found message comes back around the words that matched.
	chatSnippet = 220
)

// Kinds of message.
const (
	chatSend = "send"
	chatAsk  = "ask"
)

// ChatAgent is an agent as a message names it: its ID, and the name and kind it had when the message
// was sent, so the conversation still reads after the session has ended.
type ChatAgent struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	Kind string `json:"kind,omitempty"`
}

// ChatMessage is one message an agent sent another.
type ChatMessage struct {
	ID string `json:"id"`
	// Conv is the conversation it belongs to: the two agents, whichever sent it.
	Conv string `json:"conv"`
	At   int64  `json:"at"` // Unix milliseconds
	// Kind is send, or ask for a question a copy of the recipient answered.
	Kind string    `json:"kind"`
	From ChatAgent `json:"from"`
	To   ChatAgent `json:"to"`
	Text string    `json:"text"`
	// Answer is what a question came back with, and AnswerAt when. Pending is set while it is still
	// being answered.
	Answer   string `json:"answer,omitempty"`
	AnswerAt int64  `json:"answer_at,omitempty"`
	Pending  bool   `json:"pending,omitempty"`
	// Cut is set when Text or Answer is only the start of it.
	Cut bool `json:"cut,omitempty"`
	// Batch names the group send a message was part of, and BatchSize how many agents it went to.
	Batch     string `json:"batch,omitempty"`
	BatchSize int    `json:"batch_size,omitempty"`
	// Via is how it was delivered; Error is why it was not.
	Via   string      `json:"via,omitempty"`
	Error *pool.Error `json:"error,omitempty"`
	// Receipt is whether the recipient took a delivered message in: "waiting" while the server watches
	// for it, "read" once it did, at ReadAt, and "ended" for a recipient that ended first. It is empty
	// when nobody can tell, as on a machine with an older version.
	Receipt string `json:"receipt,omitempty"`
	ReadAt  int64  `json:"read_at,omitempty"`
}

// chatWaiting is the receipt of a message the server is watching (see receipts.go).
const chatWaiting = "waiting"

// Conversation is two agents and what they have said to each other.
type Conversation struct {
	ID string `json:"id"`
	// A sent the first message; B is the other agent.
	A       ChatAgent   `json:"a"`
	B       ChatAgent   `json:"b"`
	Count   int         `json:"count"`
	Started int64       `json:"started"`
	Last    ChatMessage `json:"last"`
}

// conversationID names the conversation between two agents, whichever of them is given first.
func conversationID(a, b string) string {
	if b < a {
		a, b = b, a
	}
	sum := sha256.Sum256([]byte(a + "\n" + b))
	return hex.EncodeToString(sum[:8])
}

// chatID makes a message's ID. It starts with the time to the nanosecond, so IDs sort in the order
// the messages were sent.
func chatID(at time.Time) string { return fmt.Sprintf("%016x%s", at.UnixNano(), newID()) }

// kindOfSession is the agent kind each session ID prefix stands for, for an agent presence no longer
// lists.
var kindOfSession = map[string]string{"cc": "claude", "cx": "codex", "pi": "pi", "oc": "opencode", "ag": "agy"}

// chatAgents returns how to describe an org's agents in a message: by what their machines report now.
func (s *Server) chatAgents(org string) func(id string) ChatAgent {
	list, err := s.store.Agents(org)
	if err != nil {
		s.log.Warn("presence", "err", err)
	}
	known := make(map[string]pool.Agent, len(list))
	for _, a := range list {
		known[a.ID] = a
	}
	return func(id string) ChatAgent {
		out := ChatAgent{ID: id}
		if a, ok := known[id]; ok {
			out.Kind = a.Kind
			name := a.Name
			if name == "" {
				name = a.AgentType
			}
			out.Name = clip(strings.Join(strings.Fields(name), " "), 80)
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

// keepsChat reports whether this server keeps messages between agents.
func (s *Server) keepsChat() bool { return s.ChatKept > 0 }

// keepMessage stores a message one agent sent another and returns its ID, or "" when it was not kept.
// A failure is logged: the message itself was already delivered or refused.
func (s *Server) keepMessage(org string, m ChatMessage) string {
	if !s.keepsChat() {
		return ""
	}
	// The ID is made when the message is kept, not when it was sent, so a reader that asks for what is
	// newer than the last message it saw never misses one that took a while to deliver.
	at := time.Now()
	m.ID, m.At, m.Conv = chatID(at), at.UnixMilli(), conversationID(m.From.ID, m.To.ID)
	var code, msg string
	if m.Error != nil {
		code, msg = m.Error.Code, m.Error.Message
	}
	main := s.mainAgents(org)
	_, err := s.store.db.Exec(`INSERT INTO chat_messages (id, org, conv, at, kind, sender, sender_name, sender_kind,
			recipient, recipient_name, recipient_kind, body, answer, answer_at, batch, batch_size, via, error_code, error, receipt, read_at, sender_main, recipient_main)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, org, m.Conv, m.At, m.Kind, m.From.ID, m.From.Name, m.From.Kind, m.To.ID, m.To.Name, m.To.Kind,
		m.Text, m.Answer, m.AnswerAt, m.Batch, m.BatchSize, m.Via, code, msg, m.Receipt, m.ReadAt, main(m.From.ID), main(m.To.ID))
	if err != nil {
		s.log.Warn("keeping a message", "org", org, "err", err)
		return ""
	}
	s.store.changed.Store(true)
	return m.ID
}

// mainAgents says which agent each of an org's subagents runs in, however deep, and nothing for any
// other ID. It is kept with a message, as a subagent is soon gone.
func (s *Server) mainAgents(org string) func(id string) string {
	list, err := s.store.Agents(org)
	if err != nil {
		s.log.Warn("presence", "err", err)
	}
	parent := map[string]string{}
	for _, a := range list {
		if a.Role != pool.RoleMain {
			parent[a.ID] = a.Root
		}
	}
	return func(id string) string {
		top := id
		// Bounded, so reports that name each other as parents end.
		for range len(parent) {
			if parent[top] == "" {
				break
			}
			top = parent[top]
		}
		if top == id {
			return ""
		}
		return top
	}
}

// keepSent keeps a message one agent sent another, as keepMessage does, and watches for the recipient
// to take it in when its machine can tell (see receipts.go).
func (s *Server) keepSent(org string, m ChatMessage, res pool.SendResult) string {
	watched := m.Kind == chatSend && res.Error == nil && res.At > 0
	if watched {
		m.Receipt = chatWaiting
	}
	id := s.keepMessage(org, m)
	if watched && id != "" && !s.watch(org, m.To.ID, m.Text, res, "", extensionapi.Watch{}, id) {
		_, _ = s.store.db.Exec(`UPDATE chat_messages SET receipt = '' WHERE org = ? AND id = ?`, org, id)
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
	if _, err := s.store.db.Exec(`UPDATE chat_messages SET answer = ?, answer_at = ?, error_code = ?, error = ? WHERE org = ? AND id = ?`,
		answer, time.Now().UnixMilli(), code, msg, org, id); err != nil {
		s.log.Warn("keeping an answer", "org", org, "err", err)
		return
	}
	s.store.changed.Store(true)
}

// sweepChat forgets messages older than kept; a server that keeps none forgets them all.
func (s *Store) sweepChat(kept time.Duration) error {
	_, err := s.db.Exec(`DELETE FROM chat_messages WHERE at < ?`, time.Now().Add(-kept).UnixMilli())
	return err
}

// handleRecordMessages keeps messages a machine's agents sent each other on that machine. Those are
// delivered there, without passing through the server, so the machine's CLI reports them once they are
// sent; it reports only agents the machine shares with the org. A machine speaks only for its own
// agents: both ends of every message are put under its name.
func (s *Server) handleRecordMessages(w http.ResponseWriter, r *http.Request, c caller) {
	if !machinesOnly(w, c) {
		return
	}
	var in pool.SentReport
	if !decode(w, r, &in) {
		return
	}
	from := c.machine + "/" + in.Agent
	if _, _, ok := pool.SplitID(from); !ok {
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("%q is not an agent's session ID like cc-1234abcd", in.Agent))
		return
	}
	if in.Kind != chatSend && in.Kind != chatAsk {
		writeError(w, http.StatusBadRequest, "bad_request", "kind is send or ask")
		return
	}
	if strings.TrimSpace(in.Text) == "" || len(in.To) == 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "a report names a message and who it went to")
		return
	}
	describe := s.chatAgents(c.org)
	batch := ""
	if len(in.To) > 1 {
		batch = newID()
	}
	kept, reached := 0, 0
	for _, to := range in.To {
		id := c.machine + "/" + to.ID
		if _, _, ok := pool.SplitID(id); !ok || id == from {
			continue
		}
		m := ChatMessage{Kind: in.Kind, From: describe(from), To: describe(id), Text: in.Text, Via: to.Via, Error: to.Error}
		if in.Kind == chatAsk && to.Error == nil {
			m.Answer, m.AnswerAt = in.Answer, time.Now().UnixMilli()
		}
		if batch != "" {
			m.Batch, m.BatchSize = batch, len(in.To)
		}
		if s.keepSent(c.org, m, to) != "" {
			kept++
		}
		s.recordMessage(r, c.org, from, id, in.Kind, to.Error)
		if to.Error == nil {
			reached++
		}
	}
	// A question is no message: it was put to a copy of the agent, which the agent itself never hears.
	if in.Kind == chatSend {
		s.trackSent(r.Context(), sentMessage{org: c.org, from: partyAgent, to: partyAgent, via: viaLocal, reached: reached})
	}
	writeJSON(w, http.StatusOK, map[string]int{"kept": kept})
}

// chatColumns are a message's columns as readers select them, from the table or its alias t: the text
// and the answer cut to a length, each with whether there was more.
func chatColumns(t string) string {
	if t != "" {
		t += "."
	}
	return strings.ReplaceAll(`T.id, T.conv, T.at, T.kind, T.sender, T.sender_name, T.sender_kind, T.recipient, T.recipient_name, T.recipient_kind,
	substr(T.body, 1, ?), CASE WHEN length(T.body) > ? THEN 1 ELSE 0 END, substr(T.answer, 1, ?), CASE WHEN length(T.answer) > ? THEN 1 ELSE 0 END,
	T.answer_at, T.batch, T.batch_size, T.via, T.error_code, T.error, T.receipt, T.read_at`, "T.", t)
}

// chatCut is chatColumns' arguments for showing at most n characters.
func chatCut(n int) []any { return []any{n, n, n, n} }

type scanner interface{ Scan(dest ...any) error }

// scanChat reads one row of chatColumns, after any columns of the caller's own.
func scanChat(row scanner, before ...any) (ChatMessage, error) {
	var m ChatMessage
	var cutText, cutAnswer int
	var code, msg string
	dest := append(before, &m.ID, &m.Conv, &m.At, &m.Kind, &m.From.ID, &m.From.Name, &m.From.Kind, &m.To.ID, &m.To.Name, &m.To.Kind,
		&m.Text, &cutText, &m.Answer, &cutAnswer, &m.AnswerAt, &m.Batch, &m.BatchSize, &m.Via, &code, &msg, &m.Receipt, &m.ReadAt)
	if err := row.Scan(dest...); err != nil {
		return m, err
	}
	m.Cut = cutText+cutAnswer > 0
	if code != "" {
		m.Error = &pool.Error{Code: code, Message: msg}
	}
	m.Pending = m.Kind == chatAsk && m.AnswerAt == 0 && m.Error == nil && time.Since(time.UnixMilli(m.At)) < askShown
	return m, nil
}

// askShown is how long a question nobody has answered shows as still being answered: as long as the
// server waits for an answer. One left unanswered after that, as when the server stopped, never got one.
const askShown = pool.AskWait + time.Minute

// ChatLatest returns the ID of an org's newest message and how many it has. seen changes whenever a
// reader's copy of the org's messages would: a message was kept or swept, a question was answered, or
// one stopped waiting for an answer, or a message was taken in or stopped being watched.
func (s *Store) ChatLatest(org string) (latest string, total int, seen string, err error) {
	var answered, waiting, read, unread int64
	err = s.db.QueryRow(`SELECT COALESCE(max(id), ''), count(*), COALESCE(max(answer_at), 0),
		COALESCE(sum(CASE WHEN kind = ? AND answer_at = 0 AND error_code = '' AND at > ? THEN 1 ELSE 0 END), 0),
		COALESCE(max(read_at), 0), COALESCE(sum(CASE WHEN receipt = ? THEN 1 ELSE 0 END), 0)
		FROM chat_messages WHERE org = ?`, chatAsk, time.Now().Add(-askShown).UnixMilli(), chatWaiting, org).Scan(&latest, &total, &answered, &waiting, &read, &unread)
	return latest, total, fmt.Sprintf("%s.%d.%d.%d.%d.%d", latest, total, answered, waiting, read, unread), err
}

// Conversations returns an org's conversations, the one with the newest message first. The console
// lists these; an older one is still read by its ID.
func (s *Store) Conversations(org string) ([]Conversation, error) {
	return s.conversations(org, "")
}

// Conversation returns one conversation, or nil when none of its messages are kept.
func (s *Store) Conversation(org, conv string) (*Conversation, error) {
	if conv == "" {
		return nil, nil
	}
	found, err := s.conversations(org, conv)
	if err != nil || len(found) == 0 {
		return nil, err
	}
	return &found[0], nil
}

// conversations returns an org's newest conversations, or only the one named.
func (s *Store) conversations(org, conv string) ([]Conversation, error) {
	only := ""
	args := append(chatCut(chatPreview), org)
	if conv != "" {
		only = ` AND conv = ?`
		args = append(args, conv)
	}
	rows, err := s.db.Query(`SELECT c.n, f.at, f.sender, `+chatColumns("m")+`
		FROM (SELECT conv, count(*) AS n, min(id) AS first_id, max(id) AS last_id FROM chat_messages WHERE org = ?`+only+` GROUP BY conv) c
		JOIN chat_messages m ON m.id = c.last_id
		JOIN chat_messages f ON f.id = c.first_id
		ORDER BY m.id DESC LIMIT ?`, append(args, chatConversations)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Conversation{}
	for rows.Next() {
		var c Conversation
		var starter string
		if c.Last, err = scanChat(rows, &c.Count, &c.Started, &starter); err != nil {
			return nil, err
		}
		// Each agent is named as the latest message names it; whoever sent the first one comes first.
		c.ID, c.A, c.B = c.Last.Conv, c.Last.From, c.Last.To
		if c.B.ID == starter {
			c.A, c.B = c.B, c.A
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// chatWindow says which messages of a conversation to return: the newest, or those on one side of a
// message, or those around it.
type chatWindow struct {
	before, after, around string
}

// ChatMessages returns a page of a conversation, oldest first, and whether there are older and newer
// messages than the page holds. An empty conv is every conversation in the org.
func (s *Store) ChatMessages(org, conv string, win chatWindow) (msgs []ChatMessage, older, newer bool, err error) {
	page := func(cond, order string, limit int, arg string) ([]ChatMessage, bool, error) {
		q := `SELECT ` + chatColumns("") + ` FROM chat_messages WHERE org = ?`
		args := append(chatCut(chatShown), org)
		if conv != "" {
			q += ` AND conv = ?`
			args = append(args, conv)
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
		var out []ChatMessage
		for rows.Next() {
			m, err := scanChat(rows)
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
			for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
				out[i], out[j] = out[j], out[i]
			}
		}
		return out, more, rows.Err()
	}
	switch {
	case win.around != "":
		var first, rest []ChatMessage
		if first, older, err = page(`id < ?`, "DESC", chatPage/2, win.around); err != nil {
			return nil, false, false, err
		}
		if rest, newer, err = page(`id >= ?`, "ASC", chatPage/2, win.around); err != nil {
			return nil, false, false, err
		}
		msgs = append(first, rest...)
	case win.after != "":
		msgs, newer, err = page(`id > ?`, "ASC", chatPage, win.after)
	case win.before != "":
		msgs, older, err = page(`id < ?`, "DESC", chatPage, win.before)
	default:
		msgs, older, err = page("", "DESC", chatPage, "")
	}
	if msgs == nil {
		msgs = []ChatMessage{}
	}
	return msgs, older, newer, err
}

// ChatMessage returns one message whole.
func (s *Store) ChatMessage(org, id string) (ChatMessage, error) {
	m, err := scanChat(s.db.QueryRow(`SELECT `+chatColumns("")+` FROM chat_messages WHERE org = ? AND id = ?`,
		append(chatCut(1<<30), org, id)...))
	if err != nil {
		return m, fmt.Errorf("message %w", ErrNotFound)
	}
	return m, nil
}

// ChatBatch returns the messages of one group send: who it went to, and whether each got it.
func (s *Store) ChatBatch(org, batch string) ([]ChatMessage, error) {
	rows, err := s.db.Query(`SELECT `+chatColumns("")+` FROM chat_messages WHERE org = ? AND batch = ? ORDER BY id LIMIT 500`,
		append(chatCut(0), org, batch)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChatMessage{}
	for rows.Next() {
		m, err := scanChat(rows)
		if err != nil {
			return nil, err
		}
		m.Cut = false // only who and whether: the text is the message's own
		out = append(out, m)
	}
	return out, rows.Err()
}

// SearchChat returns the newest messages that hold q in what was said or in who said it, newest first.
// Each comes back as the part of it around the first match.
func (s *Store) SearchChat(org, q string) ([]ChatMessage, error) {
	return s.searchChat(org, q, "")
}

func (s *Store) searchChat(org, q, conv string) ([]ChatMessage, error) {
	q = strings.ToLower(strings.TrimSpace(q))
	if q == "" {
		return []ChatMessage{}, nil
	}
	like := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q) + "%"
	var where []string
	args := append(chatCut(1<<30), org)
	for _, col := range []string{"body", "answer", "sender_name", "recipient_name", "sender", "recipient"} {
		where = append(where, `lower(`+col+`) LIKE ? ESCAPE '\'`)
		args = append(args, like)
	}
	scope := ""
	if conv != "" {
		scope = " AND conv = ?"
		args = append(args, conv)
	}
	rows, err := s.db.Query(`SELECT `+chatColumns("")+` FROM chat_messages WHERE org = ? AND (`+strings.Join(where, " OR ")+`)`+scope+`
		ORDER BY id DESC LIMIT ?`, append(args, chatFound)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChatMessage{}
	for rows.Next() {
		m, err := scanChat(rows)
		if err != nil {
			return nil, err
		}
		// A match in the answer shows the answer; anything else shows the message.
		if !strings.Contains(strings.ToLower(m.Text), q) && strings.Contains(strings.ToLower(m.Answer), q) {
			m.Text = m.Answer
		}
		m.Text, m.Answer = around(m.Text, q, chatSnippet), ""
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

// handleWebChat lists the org's conversations, and says what every agent is doing now. The console asks
// again every couple of seconds with what it has seen (since), and gets the conversations only when
// they changed.
func (s *Server) handleWebChat(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	latest, total, seen, err := s.store.ChatLatest(org)
	if err != nil {
		storeError(w, err)
		return
	}
	agents, err := s.store.Agents(org)
	if err != nil {
		s.log.Warn("presence", "err", err)
	}
	status := make(map[string]string, len(agents))
	for _, a := range agents {
		status[a.ID] = a.Status
	}
	out := map[string]any{"seen": seen, "latest": latest, "total": total, "status": status}
	if r.URL.Query().Get("since") == seen {
		out["unchanged"] = true
		writeJSON(w, http.StatusOK, out)
		return
	}
	if out["conversations"], err = s.store.Conversations(org); err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// handleWebChatMessages returns a page of one conversation, or of all of them: the newest messages, or
// those before, after, or around a message. Opening a conversation, rather than reading on in one, also
// returns the conversation itself: the console's list holds only the newest ones, and a link or a search
// can lead to an older one.
func (s *Server) handleWebChatMessages(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	q := r.URL.Query()
	msgs, older, newer, err := s.store.ChatMessages(org, q.Get("conv"), chatWindow{before: q.Get("before"), after: q.Get("after"), around: q.Get("around")})
	if err != nil {
		storeError(w, err)
		return
	}
	out := map[string]any{"messages": msgs, "older": older, "newer": newer}
	if q.Get("before") == "" && q.Get("after") == "" {
		conv, err := s.store.Conversation(org, q.Get("conv"))
		if err != nil {
			storeError(w, err)
			return
		}
		if conv != nil {
			out["conversation"] = conv
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// handleWebChatMessage returns one message whole, however long.
func (s *Server) handleWebChatMessage(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	m, err := s.store.ChatMessage(org, r.URL.Query().Get("id"))
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// handleWebChatBatch returns who a group send went to.
func (s *Server) handleWebChatBatch(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	msgs, err := s.store.ChatBatch(org, r.URL.Query().Get("id"))
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs})
}

// handleWebChatSearch finds messages by what they say or who sent them.
func (s *Server) handleWebChatSearch(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	msgs, err := s.store.searchChat(org, r.URL.Query().Get("q"), r.URL.Query().Get("conv"))
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs})
}
