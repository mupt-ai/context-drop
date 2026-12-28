package orgserver

import (
	"fmt"
	"net/http"
	"strconv"
)

// A person's own program reads the messages to them, and sends as them, with their API key. It is how someone
// is reached by an app of their own rather than a browser or Slack. An app with a key to one hire reads the hire's
// answers, and messages it, the same way.

// handleAPIMessages is a person's inbox, or an app's, oldest first. after, the ID of a message, says they have those up to it,
// which marks them read; without it they get the oldest they have not.
func (s *Server) handleAPIMessages(w http.ResponseWriter, r *http.Request, c apiCaller) {
	q := r.URL.Query()
	if q.Get("to") != "me" {
		writeError(w, http.StatusBadRequest, "bad_request", "to=me is the messages sent to you")
		return
	}
	limit := messagePage
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > messagePage {
			writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("limit is 1 to %d", messagePage))
			return
		}
		limit = n
	}
	if after := q.Get("after"); after != "" {
		if !messageIDShape.MatchString(after) {
			writeError(w, http.StatusBadRequest, "bad_request", "after is the ID of a message")
			return
		}
		if err := s.store.MarkRead(c.org, c.reader(), "", "", after); err != nil {
			storeError(w, err)
			return
		}
	}
	msgs, err := s.store.Inbox(c.org, c.reader(), limit+1)
	if err != nil {
		storeError(w, err)
		return
	}
	more := len(msgs) > limit
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs[:min(len(msgs), limit)], "more": more})
}

// handleAPISend sends as whoever's key it is: to whoever to names, or as the answer to a message to them.
func (s *Server) handleAPISend(w http.ResponseWriter, r *http.Request, c apiCaller) {
	var in struct {
		To      string `json:"to"`
		Text    string `json:"text"`
		ReplyTo string `json:"reply_to"`
		Thread  string `json:"thread"`
	}
	if !decode(w, r, &in) {
		return
	}
	a, err := s.keyAuthor(r, c)
	if err != nil {
		storeError(w, err)
		return
	}
	sent, perr := s.sendTo(r.Context(), a, in.To, Message{Text: in.Text, ReplyTo: in.ReplyTo, Thread: in.Thread}, c.once(r))
	if perr != nil {
		fail(w, perr)
		return
	}
	writeJSON(w, http.StatusOK, sent)
}

// Inbox is the oldest messages to a person or an app's key that they have not read, whole.
func (s *Store) Inbox(org, reader string, limit int) ([]Message, error) {
	cond, args := readable(org, reader)
	rows, err := s.db.Query(`SELECT `+messageColumns("")+` FROM messages WHERE `+cond+` AND recipient = ? AND read_at = 0 ORDER BY id LIMIT ?`,
		append(append(cutTo(1<<30), args...), reader, limit)...)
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
		out = append(out, m)
	}
	return out, rows.Err()
}
