package orgserver

import (
	"fmt"
	"net/http"
	"strconv"
)

// A person's own program reads the messages to them, and sends as them, with their API key. It is how someone
// is reached by an app of their own rather than a browser or Slack. An app with a key to one hire reads the hire's
// answers, and messages it, the same way.

// handleAPIMessages lists messages, oldest first, and says whether there are more.
//
//	?to=me       the ones to whoever's key it is that they have yet to read, from the oldest
//	?with=NAME   what they and a member said to each other, the newest page
//	?thread=NAME what an app and its hire said in one of the app's conversations, the newest page
//
// after, the ID of a message, goes on from there. In the inbox (to=me) that also says they have read up to it; before
// goes back from a message in the other two.
func (s *Server) handleAPIMessages(w http.ResponseWriter, r *http.Request, c apiCaller) {
	q := r.URL.Query()
	win := messageWindow{before: q.Get("before"), after: q.Get("after"), thread: q.Get("thread"), limit: messagePage}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > messagePage {
			writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("limit is 1 to %d", messagePage))
			return
		}
		win.limit = n
	}
	for _, id := range []string{win.before, win.after} {
		if id != "" && !messageIDShape.MatchString(id) {
			writeError(w, http.StatusBadRequest, "bad_request", "before and after take the ID of a message")
			return
		}
	}
	to, with := q.Get("to"), q.Get("with")
	var msgs []Message
	var more bool
	var err error
	switch {
	case to == "me" && with+win.thread+win.before == "":
		if win.after != "" {
			err = s.store.MarkRead(c.org, c.reader(), "", "", win.after)
		}
		if err == nil {
			msgs, err = s.store.Inbox(c.org, c.reader(), win.limit+1)
		}
		more = len(msgs) > win.limit
		msgs = msgs[:min(len(msgs), win.limit)]
	case to == "" && (with == "") != (win.thread == "") && (win.after == "" || win.before == ""):
		conv := ""
		if with != "" {
			ids, perr := s.resolve(c.org, c.user, with)
			if perr != nil || len(ids) != 1 {
				writeError(w, http.StatusNotFound, "not_found", "with takes the ID or name of one member")
				return
			}
			conv = conversationID(c.reader(), s.fullID(c.org, ids[0]))
		}
		var older, newer bool
		msgs, older, newer, err = s.store.Messages(c.org, c.reader(), conv, win)
		more = older || newer
	default:
		writeError(w, http.StatusBadRequest, "bad_request", "say which messages: to=me, with=MEMBER, or for an app's key thread=NAME, and go on with after or before")
		return
	}
	if err == nil {
		err = s.asMemberIDs(c.org, func(id func(string) string) {
			for i := range msgs {
				msgs[i].From.ID, msgs[i].To.ID = id(msgs[i].From.ID), id(msgs[i].To.ID)
			}
		})
	}
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs, "more": more})
}

// asMemberIDs has fn put the IDs the API gives agents in place of the ones their machines do. An agent that is gone
// keeps the latter, which every call takes too.
func (s *Server) asMemberIDs(org string, fn func(id func(string) string)) error {
	_, ids, err := s.store.APIAgents(org)
	if err == nil {
		fn(func(id string) string {
			if lasting := ids[id]; lasting != "" {
				return lasting
			}
			return id
		})
	}
	return err
}

// handleAPISend sends as whoever's key it is: to whoever to names, or as the answer to the message in the path.
func (s *Server) handleAPISend(w http.ResponseWriter, r *http.Request, c apiCaller) {
	var in struct {
		To     string `json:"to"`
		Text   string `json:"text"`
		Thread string `json:"thread"`
	}
	if !decode(w, r, &in) {
		return
	}
	a, err := s.keyAuthor(r, c)
	if err != nil {
		storeError(w, err)
		return
	}
	sent, perr := s.sendTo(r.Context(), a, in.To, Message{Text: in.Text, ReplyTo: r.PathValue("id"), Thread: in.Thread}, c.once(r))
	if perr != nil {
		apiFail(w, perr)
		return
	}
	err = s.asMemberIDs(c.org, func(id func(string) string) {
		for i := range sent.Results {
			sent.Results[i].ID = id(sent.Results[i].ID)
		}
	})
	if err != nil {
		s.log.Warn("presence", "err", err) // the message has gone, whatever it is called here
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
