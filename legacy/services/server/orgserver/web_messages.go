package orgserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/services/server/db"
)

// Only the console and replies to its server-issued addresses create these rows.
// Keep bytes out of list, search, and live refresh queries.
const webMessageSchema = `CREATE TABLE IF NOT EXISTS web_messages (
 message_id TEXT PRIMARY KEY, org TEXT NOT NULL, metadata TEXT NOT NULL, payload TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS web_send_keys (
 message_id TEXT PRIMARY KEY, org TEXT NOT NULL, client_id TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS web_typing (
 org TEXT NOT NULL,
 agent TEXT NOT NULL,
 conv TEXT NOT NULL,
 user_id TEXT NOT NULL,
 message_id TEXT NOT NULL,
 started_at BIGINT NOT NULL,
 seen_working BOOLEAN NOT NULL,
 PRIMARY KEY (org, agent)
)`
const webPrefix = "web:"

// Until handoff finishes the worker needs an address, but delivery is unconfirmed.
const receiptSending = "sending"

// On an unconfirmed claim this marker distinguishes timeout from an in-flight
// POST. claimOnce returns a message ID only for a confirmed delivery.
const webTimedOut = "timeout"

var webKey = regexp.MustCompile(`^[a-f0-9]{32}$`)

func (s *Store) finishWebSend(once string, timedOut bool) {
	if timedOut {
		// Release successors while keeping this claim unconfirmed. A timeout
		// is terminal for ordering but must never allow another delivery.
		_, _ = s.db.Exec("UPDATE sent_once SET message = ? WHERE id = ?", webTimedOut, once)
	}
	topic := "web/" + once
	s.signals.wake(topic)
	if s.db.PG {
		_, _ = s.db.Exec("SELECT pg_notify(?, ?)", relayChannel, "signal|"+topic)
	}
}

func webOnce(sender, id string) string { return "web\x00" + sender + "\x00" + id }

func (s *Store) orderWebSend(ctx context.Context, org, sender, recipient string, m Message) *agentapi.Error {
	previous := m.after
	if previous == "" && isAgent(recipient) {
		var err error
		previous, err = s.pendingWebSend(org, sender, recipient, m.ClientID)
		if err != nil {
			return agentapi.Errorf("unavailable", "could not check pending messages")
		}
	}
	if previous == "" {
		return nil
	}
	return s.awaitWebSend(ctx, hash(org+"\x00"+webOnce(sender, previous)+"\x00"+recipient))
}

// A reload, another tab or an old linked page can hide a pending handoff
// from the browser. Look only in the signed-in sender's own web conversation.
func (s *Store) pendingWebSend(org, sender, recipient, current string) (string, error) {
	cond, args := readable(org, webPrefix+sender)
	var key string
	// An existing attempt fixes the upper bound for a retry. A draft that
	// never reached the server joins the tail on its first admission.
	err := s.db.QueryRow(`WITH attempts AS (
        SELECT id, (SELECT client_id FROM web_send_keys WHERE message_id = id) AS client_id, receipt, at FROM messages
        WHERE `+cond+` AND conv = ? AND sender = ? AND recipient = ?
    )
    SELECT client_id FROM attempts WHERE client_id IS NOT NULL AND receipt = ? AND at > ?
        AND NOT EXISTS (SELECT 1 FROM attempts prior WHERE prior.client_id = ? AND prior.id <= attempts.id)
    ORDER BY id DESC LIMIT 1`, append(args, conversationID(sender, recipient), sender, recipient, receiptSending, time.Now().Add(-handoffShown).UnixMilli(), current)...).Scan(&key)
	if db.NoRows(err) {
		return "", nil
	}
	return key, err
}

// Concurrent POSTs can reach different replicas in reverse order. Only overlapping
// sends carry a predecessor. Wait for queue admission, never for a turn or reply.
func (s *Store) awaitWebSend(ctx context.Context, key string) *agentapi.Error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	wake, stop := s.signals.watch("web/" + key)
	defer stop()
	for {
		var done bool
		err := s.db.QueryRow("SELECT delivered OR message = ? FROM sent_once WHERE id = ?", webTimedOut, key).Scan(&done)
		if err == nil && done {
			return nil
		}
		if err != nil && !db.NoRows(err) {
			return agentapi.Errorf("unavailable", "could not check the earlier message")
		}
		select {
		case <-ctx.Done():
			return agentapi.Errorf("busy", "Earlier message not confirmed. Retry in order.")
		case <-wake:
		}
	}
}

const (
	maxWebFiles     = 4
	maxWebFileBytes = 10 << 20
	// maxWebSendBody fits up to maxWebFileBytes of base64-encoded files (~13.33 MB),
	// maxAPIText, and JSON framing while staying well below Cloud Run's 32 MB HTTP/1.1 cap.
	maxWebSendBody = 16 << 20
)

type webFile struct {
	Name string `json:"name"`
	Data []byte `json:"data,omitempty"`
	Text string `json:"text,omitempty"`
	Type string `json:"type,omitempty"`
	Size int    `json:"size,omitempty"`
}

func decodeWebSend(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxWebSendBody)).Decode(v); err != nil && !errors.Is(err, io.EOF) {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("request too large; attach up to four nonempty files, %d MB total", maxWebFileBytes>>20))
			return false
		}
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
		return false
	}
	return true
}

func webMessage(text string, files []webFile) (Message, *agentapi.Error) {
	m := Message{Text: text, web: true, uploads: files}
	names := map[string]bool{}
	total := 0
	for i := range files {
		f := &files[i]
		if f.Text != "" && f.Data == nil {
			f.Data = []byte(f.Text)
			f.Text = ""
		}
		total += len(f.Data)
		if names[f.Name] || len(files) > maxWebFiles || total > maxWebFileBytes || len(f.Data) == 0 || f.Text != "" || len(f.Name) > 200 || strings.TrimSpace(f.Name) == "" || strings.ContainsAny(f.Name, "/\\\r\n\x00") {
			return Message{}, agentapi.Errorf("bad_request", "attach up to four nonempty files with simple names, %d MB total", maxWebFileBytes>>20)
		}
		names[f.Name] = true
		f.Type = http.DetectContentType(f.Data)
		if utf8.Valid(f.Data) && bytes.IndexByte(f.Data, 0) < 0 {
			f.Type = "text/plain"
		}
		f.Size = len(f.Data)
		m.Files = append(m.Files, webFile{Name: f.Name, Type: f.Type, Size: f.Size})
	}
	if len(files) > 0 && strings.TrimSpace(text) == "" {
		m.Text = files[0].Name
	}
	return m, checkText(m.Text)
}

// webSendHash computes the exact SHA-256 of json.Marshal([]any{m.Text, m.ReplyTo, m.uploads, m.plan})
// while streaming base64 file bytes so rolling upgrades preserve sent_once hashes without extra multi-MB buffers.
func webSendHash(m Message) string {
	h := sha256.New()
	writeJSON := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = h.Write(b)
	}
	_, _ = h.Write([]byte("["))
	writeJSON(m.Text)
	_, _ = h.Write([]byte(","))
	writeJSON(m.ReplyTo)
	_, _ = h.Write([]byte(","))
	if m.uploads == nil {
		_, _ = h.Write([]byte("null"))
	} else {
		_, _ = h.Write([]byte("["))
		for i, f := range m.uploads {
			if i > 0 {
				_, _ = h.Write([]byte(","))
			}
			_, _ = h.Write([]byte(`{"name":`))
			writeJSON(f.Name)
			if len(f.Data) > 0 {
				_, _ = h.Write([]byte(`,"data":"`))
				enc := base64.NewEncoder(base64.StdEncoding, h)
				_, _ = enc.Write(f.Data)
				_ = enc.Close()
				_, _ = h.Write([]byte(`"`))
			}
			if f.Text != "" {
				_, _ = h.Write([]byte(`,"text":`))
				writeJSON(f.Text)
			}
			if f.Type != "" {
				_, _ = h.Write([]byte(`,"type":`))
				writeJSON(f.Type)
			}
			if f.Size != 0 {
				_, _ = h.Write([]byte(`,"size":`))
				_, _ = h.Write([]byte(strconv.Itoa(f.Size)))
			}
			_, _ = h.Write([]byte("}"))
		}
		_, _ = h.Write([]byte("]"))
	}
	_, _ = h.Write([]byte(","))
	writeJSON(m.plan)
	_, _ = h.Write([]byte("]"))
	return hex.EncodeToString(h.Sum(nil))
}

func (s *Store) saveWebMessage(org string, m Message, reader, other string) (id string, err error) {
	meta, err := json.Marshal(m.Files)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(m.uploads)
	if err != nil {
		return "", err
	}
	err = s.db.InTx(context.Background(), func(tx *db.Tx) error {
		var e error
		id, e = insertMessage(tx, org, m, reader, other)
		if e != nil {
			return e
		}
		_, e = tx.Exec("INSERT INTO web_messages (message_id, org, metadata, payload) VALUES (?, ?, ?, ?)", id, org, string(meta), string(data))
		if e == nil && m.ClientID != "" {
			// Keep web_messages readable by older servers during rolling upgrades.
			_, e = tx.Exec("INSERT INTO web_send_keys (message_id,org,client_id) VALUES (?,?,?)", id, org, m.ClientID)
		}
		return e
	})
	return
}

// webReply resolves only a web message addressed to this exact agent session.
func (s *Server) webReply(org, agent, user, id string) *agentapi.Error {
	if agentapi.IsPersonID(user) && messageIDShape.MatchString(id) {
		m, err := s.store.Message(org, webPrefix+user, id)
		if err == nil && m.From.ID == user && m.To.ID == agent && m.Human && m.Error == nil {
			return nil
		}
	}
	return agentapi.Errorf("not_found", "no web message to answer here")
}

// webReplyUser resolves the person who sent a web DM message to this exact coding agent session.
func (s *Server) webReplyUser(org, agent, id string) (string, *agentapi.Error) {
	if agent == "" || !messageIDShape.MatchString(id) {
		return "", agentapi.Errorf("not_found", "no web message to answer here")
	}
	var user string
	err := s.store.db.QueryRow(`SELECT sender FROM messages WHERE org = ? AND id = ? AND recipient = ? AND id IN (SELECT message_id FROM web_messages)`,
		org, id, agent).Scan(&user)
	if err != nil {
		return "", agentapi.Errorf("not_found", "no web message to answer here")
	}
	if perr := s.webReply(org, agent, user, id); perr != nil {
		return "", perr
	}
	return user, nil
}

const typingStartGrace = 15 * time.Second

// SetWebTyping records that a coding agent is handling a specific user's web DM message.
func (s *Store) SetWebTyping(org, agent, conv, userID, messageID string, seenWorking bool) {
	_, _ = s.db.Exec(`INSERT INTO web_typing (org, agent, conv, user_id, message_id, started_at, seen_working)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (org, agent) DO UPDATE SET
			conv = excluded.conv,
			user_id = excluded.user_id,
			message_id = excluded.message_id,
			started_at = excluded.started_at,
			seen_working = excluded.seen_working`,
		org, agent, conv, userID, messageID, time.Now().UnixMilli(), seenWorking)
}

// ClearWebTyping clears the active typing state for an agent (optionally scoped to one conversation).
func (s *Store) ClearWebTyping(org, agent, conv string) {
	if conv != "" {
		_, _ = s.db.Exec(`DELETE FROM web_typing WHERE org = ? AND agent = ? AND conv = ?`, org, agent, conv)
		return
	}
	_, _ = s.db.Exec(`DELETE FROM web_typing WHERE org = ? AND agent = ?`, org, agent)
}

// ClearMachineWebTyping clears active typing state for all agents on a disconnected or forgotten machine.
func (s *Store) ClearMachineWebTyping(org, machine string) {
	_, _ = s.db.Exec(`DELETE FROM web_typing WHERE org = ? AND agent LIKE ?`, org, machine+"/%")
}

// SyncWebTyping advances or clears thread-specific coding agent typing state on each presence report.
func (s *Store) SyncWebTyping(org, machine string, agents []agentapi.Agent) {
	rows, err := s.db.Query(`SELECT agent, started_at, seen_working FROM web_typing WHERE org = ? AND agent LIKE ?`, org, machine+"/%")
	if err != nil {
		return
	}
	type entry struct {
		agent       string
		startedAt   int64
		seenWorking bool
	}
	var tracked []entry
	for rows.Next() {
		var e entry
		if rows.Scan(&e.agent, &e.startedAt, &e.seenWorking) == nil {
			tracked = append(tracked, e)
		}
	}
	rows.Close()
	if len(tracked) == 0 {
		return
	}
	status := make(map[string]string, len(agents))
	for _, a := range agents {
		status[a.ID] = a.Status
	}
	cutoff := time.Now().Add(-typingStartGrace).UnixMilli()
	for _, e := range tracked {
		st, present := status[e.agent]
		switch {
		case present && st == agentapi.StatusWorking:
			if !e.seenWorking {
				_, _ = s.db.Exec(`UPDATE web_typing SET seen_working = TRUE WHERE org = ? AND agent = ?`, org, e.agent)
			}
		case !present, e.seenWorking, e.startedAt <= cutoff:
			_, _ = s.db.Exec(`DELETE FROM web_typing WHERE org = ? AND agent = ?`, org, e.agent)
		}
	}
}

// WebTypingFor returns convID -> originating message ID for coding agents actively working on userID's web DMs.
func (s *Store) WebTypingFor(org, userID string, liveStatus map[string]string) map[string]string {
	if userID == "" {
		return nil
	}
	rows, err := s.db.Query(`SELECT agent, conv, message_id FROM web_typing WHERE org = ? AND user_id = ?`, org, userID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out map[string]string
	for rows.Next() {
		var agent, conv, msgID string
		if rows.Scan(&agent, &conv, &msgID) == nil && liveStatus[agent] == agentapi.StatusWorking {
			if out == nil {
				out = map[string]string{}
			}
			out[conv] = msgID
		}
	}
	return out
}

func (s *Store) webFilesRaw(org, id string) ([]byte, error) {
	var raw string
	if err := s.db.QueryRow("SELECT payload FROM web_messages WHERE org = ? AND message_id = ?", org, id).Scan(&raw); err != nil {
		return nil, err
	}
	return []byte(raw), nil
}

func (s *Store) webFiles(org, id string) ([]webFile, error) {
	raw, err := s.webFilesRaw(org, id)
	if err != nil {
		return nil, err
	}
	var files []webFile
	err = json.Unmarshal(raw, &files)
	return files, err
}

func (s *Server) handleWebFiles(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	m, err := s.store.Message(org, c.reader(), r.PathValue("id"))
	if err != nil {
		storeError(w, err)
		return
	}
	raw, err := s.store.webFilesRaw(org, m.ID)
	if err != nil {
		storeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (s *Server) webAttachment(org, agent string, a agentapi.Attachment) (sdk.File, error) {
	user, id, _ := strings.Cut(a.Ref, "/")
	if err := s.webReply(org, agent, user, id); err != nil {
		return sdk.File{}, err
	}
	files, err := s.store.webFiles(org, id)
	if err != nil {
		return sdk.File{}, err
	}
	for _, f := range files {
		if f.Name == a.Name {
			return sdk.File{Data: f.Data, Type: f.Type}, nil
		}
	}
	return sdk.File{}, errors.New("attachment unavailable")
}

func (m Message) deliverWeb(in *agentapi.LocalSend) {
	in.Origin.Sender = "website"
	in.Origin.Direct = true
	in.WebPlan = m.plan
	in.ReplyTo = webPrefix + m.ID
	for _, f := range m.uploads {
		in.Attachments = append(in.Attachments, agentapi.Attachment{Source: "website", Ref: m.From.ID + "/" + m.ID, Name: f.Name, Type: f.Type, Size: int64(f.Size)})
	}
}
