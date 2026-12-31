package orgserver

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

// How messages come in from machines and go out to the console's Messages page.

func (s *Server) registerMessages(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/{org}/messages", s.authed(s.joinedOrMod(s.handleRecordMessages)))
	mux.HandleFunc("GET /api/conversations", s.webAPI(signedIn, s.handleWebConversations))
	mux.HandleFunc("GET /api/messages", s.webAPI(signedIn, s.handleWebMessages))
	mux.HandleFunc("POST /api/messages", s.webAPI(person, s.handleWebSend))
	mux.HandleFunc("GET /api/messages/files/{id}", s.webAPI(person, s.handleWebFiles))
	mux.HandleFunc("GET /api/messages/{id}", s.webAPI(signedIn, s.handleWebMessage))
	mux.HandleFunc("GET /api/messages/search", s.webAPI(signedIn, s.handleWebSearch))
	mux.HandleFunc("GET /api/messages/batches/{id}", s.webAPI(signedIn, s.handleWebBatch))
}

// Signed-in people see their web threads. Standalone machine consoles retain
// their existing view of public agent traffic and cannot open anyone’s files.
func (c webCaller) reader() string {
	if c.user == nil {
		return ""
	}
	return webPrefix + c.user.ID
}

// handleRecordMessages keeps messages a machine's agents sent each other on that machine. Those are
// delivered there, without passing through the server, so the machine's CLI reports them once they are
// sent; it reports only agents the machine shares with the org. A machine speaks only for its own
// agents: both ends of every message are put under its name.
func (s *Server) handleRecordMessages(w http.ResponseWriter, r *http.Request, c caller) {
	if !machinesOnly(w, c) {
		return
	}
	var in agentapi.SentReport
	if !decode(w, r, &in) {
		return
	}
	from := c.machine + "/" + in.Agent
	if _, _, ok := agentapi.SplitID(from); !ok {
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("%q is not an agent's session ID like cc-1234abcd", in.Agent))
		return
	}
	if in.Kind != kindSend && in.Kind != kindAsk {
		writeError(w, http.StatusBadRequest, "bad_request", "kind is send or ask")
		return
	}
	if perr := checkText(in.Text); perr != nil {
		fail(w, perr)
		return
	}
	if len(in.To) == 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "a report names who a message went to")
		return
	}
	describe := s.members(c.org)
	batch := ""
	if len(in.To) > 1 {
		batch = newID()
	}
	kept, reached := 0, 0
	for _, to := range in.To {
		id := c.machine + "/" + to.ID
		if _, _, ok := agentapi.SplitID(id); !ok || id == from {
			continue
		}
		m := Message{Kind: in.Kind, From: describe(from), To: describe(id), Text: in.Text}
		if in.Kind == kindAsk && to.Error == nil {
			m.Answer, m.AnswerAt = in.Answer, time.Now().UnixMilli()
		}
		if batch != "" {
			m.Batch, m.BatchSize = batch, len(in.To)
		}
		if s.keepSent(c.org, m, m.Text, to, "", sdk.Watch{}) != "" {
			kept++
		}
		s.recordMessage(r, c.org, from, id, in.Kind, to.Error)
		if to.Error == nil {
			reached++
		}
	}
	// A question is no message: it was put to a copy of the agent, which the agent itself never hears.
	if in.Kind == kindSend {
		s.trackSent(r.Context(), sentMessage{org: c.org, from: partyAgent, to: partyAgent, via: viaLocal, reached: reached})
	}
	writeJSON(w, http.StatusOK, map[string]int{"kept": kept})
}

// messageReader selects one scope for the list, windows, search, batches and full texts.
// The empty reader sees only public agent messages and never marks an inbox read.
func (s *Server) messageReader(w http.ResponseWriter, r *http.Request, c webCaller) (string, string, bool) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return "", "", false
	}
	if r.URL.Query().Get("scope") != "agents" {
		return org, c.reader(), true
	}
	if c.key != nil {
		writeError(w, http.StatusForbidden, "forbidden", "agent messages require a console session")
		return "", "", false
	}
	return org, "", true
}

// handleWebConversations lists the conversations the viewer may read, and says what every agent is doing now. The console asks
// again every couple of seconds with what it has seen (since), and gets the conversations only when
// they changed.
func (s *Server) handleWebConversations(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, reader, ok := s.messageReader(w, r, c)
	if !ok {
		return
	}
	// Resolve old links even when a thread is outside the newest conversations.
	// Unlike opening messages, this lookup never advances a read receipt.
	if conv := r.URL.Query().Get("conv"); conv != "" {
		found, err := s.store.Conversation(org, reader, conv)
		if err != nil {
			storeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"found": found != nil})
		return
	}
	latest, total, seen, err := s.store.LatestMessage(org, reader)
	if err != nil {
		storeError(w, err)
		return
	}
	agents, agentsErr := s.store.Agents(org)
	if agentsErr != nil {
		s.log.Warn("presence", "err", agentsErr)
	}
	status := make(map[string]string, len(agents))
	liveCoding := map[string]bool{}
	liveCodingStatus := map[string]string{}
	for _, a := range agents {
		if c.user != nil && reader != "" {
			if agentapi.IsAgentMachine(a.Machine) {
				// Working and blocked describe the entire hire, including other people's turns.
				if a.Status != agentapi.StatusOffline {
					status[a.ID] = "online"
				}
			} else if a.Status != agentapi.StatusOffline {
				status[a.ID] = a.Status
				liveCoding[a.ID] = true
				liveCodingStatus[a.ID] = a.Status
			}
			continue
		}
		if c.user != nil && agentapi.IsAgentMachine(a.Machine) {
			if a.Status != agentapi.StatusOffline {
				status[a.ID] = "online"
			}
			continue
		}
		status[a.ID] = a.Status
	}
	unread, err := s.store.Unread(org, reader)
	if err != nil {
		storeError(w, err)
		return
	}
	var convs []Conversation
	var typing map[string]bool
	if reader != "" {
		allConvs, err := s.store.Conversations(org, reader)
		if err != nil {
			storeError(w, err)
			return
		}
		userID := strings.TrimPrefix(reader, webPrefix)
		// Collect thread-specific typing candidates (both coding agents and hires).
		candidates := s.store.WebTypingFor(org, userID, liveCodingStatus)
		if g, ok := s.keeper().(interface {
			ActiveWebTyping(org, userID string) map[string]string
		}); ok {
			for convID, msgID := range g.ActiveWebTyping(org, userID) {
				if candidates == nil {
					candidates = map[string]string{}
				}
				candidates[convID] = msgID
			}
		}
		var liveKeys []string
		convs = make([]Conversation, 0, len(allConvs))
		for _, cv := range allConvs {
			other := cv.B
			if other.ID == userID {
				other = cv.A
			}
			if machine, _, ok := agentapi.SplitID(other.ID); ok && !agentapi.IsAgentMachine(machine) {
				if agentsErr == nil && !liveCoding[other.ID] {
					unread = max(0, unread-cv.Unread)
					continue
				}
				liveKeys = append(liveKeys, cv.ID)
			}
			if msgID, ok := candidates[cv.ID]; ok && cv.Last.From.ID == userID && cv.Last.Error == nil && cv.Last.ID >= msgID {
				if typing == nil {
					typing = map[string]bool{}
				}
				typing[cv.ID] = true
			}
			convs = append(convs, cv)
		}
		if len(liveKeys) > 0 {
			seen += "." + hash(strings.Join(liveKeys, ","))[:12]
		}
	}
	out := map[string]any{"seen": seen, "latest": latest, "total": total, "status": status, "unread": unread}
	if len(typing) > 0 {
		out["typing"] = typing
	}
	if r.URL.Query().Get("since") == seen {
		out["unchanged"] = true
		writeJSON(w, http.StatusOK, out)
		return
	}
	if reader != "" {
		out["conversations"] = convs
	} else if out["conversations"], err = s.store.Conversations(org, reader); err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// handleWebMessages returns a page of one conversation, or of all of them: the newest messages, or
// those before, after, or around a message. Opening a conversation, rather than reading on in one, also
// returns the conversation itself: the console's list holds only the newest ones, and a link or a search
// can lead to an older one. What it shows of the viewer's own inbox is read from then on.
func (s *Server) handleWebMessages(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, reader, ok := s.messageReader(w, r, c)
	if !ok {
		return
	}
	q := r.URL.Query()
	conv := q.Get("conv")
	msgs, older, newer, err := s.store.Messages(org, reader, conv, messageWindow{before: q.Get("before"), after: q.Get("after"), around: q.Get("around"), limit: messagePage})
	if err != nil {
		storeError(w, err)
		return
	}
	if conv != "" && reader != "" && len(msgs) > 0 {
		if err := s.store.MarkRead(org, reader, conv, msgs[0].ID, msgs[len(msgs)-1].ID); err != nil {
			storeError(w, err)
			return
		}
	}
	out := map[string]any{"messages": msgs, "older": older, "newer": newer}
	if q.Get("before") == "" && q.Get("after") == "" {
		opened, err := s.store.Conversation(org, reader, conv)
		if err != nil {
			storeError(w, err)
			return
		}
		if opened != nil {
			out["conversation"] = opened
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// handleWebMessage returns one message whole, however long.
func (s *Server) handleWebMessage(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, reader, ok := s.messageReader(w, r, c)
	if !ok {
		return
	}
	m, err := s.store.Message(org, reader, r.PathValue("id"))
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// handleWebBatch returns who a group send went to.
func (s *Server) handleWebBatch(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, reader, ok := s.messageReader(w, r, c)
	if !ok {
		return
	}
	msgs, err := s.store.Batch(org, reader, r.PathValue("id"))
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs})
}

// handleWebSearch finds messages by what they say or who sent them.
func (s *Server) handleWebSearch(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, reader, ok := s.messageReader(w, r, c)
	if !ok {
		return
	}
	q := r.URL.Query()
	msgs, err := s.store.Search(org, reader, q.Get("q"), q.Get("conv"))
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs})
}

// handleWebSend sends what a person wrote in the console: to whoever to names, or as the answer to a message
// of theirs (reply_to).
func (s *Server) handleWebSend(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	var in struct {
		ClientID string            `json:"client_id"`
		After    string            `json:"after"`
		To       string            `json:"to"`
		Text     string            `json:"text"`
		ReplyTo  string            `json:"reply_to"`
		Plan     *agentapi.WebPlan `json:"plan"`
		Files    []webFile         `json:"files"`
	}
	if !decodeWebSend(w, r, &in) {
		return
	}
	a, err := s.personAuthor(r, org, c.user.ID)
	if err != nil {
		storeError(w, err)
		return
	}
	m, perr := webMessage(in.Text, in.Files)
	if perr != nil {
		fail(w, perr)
		return
	}
	if in.Plan != nil {
		if in.Plan.Agent != in.To || !agentapi.IsAgentMachine(strings.SplitN(in.To, "/", 2)[0]) {
			writeError(w, 400, "bad_request", "confirm the hire for this subscription")
			return
		}
		m.plan = in.Plan
	}
	if in.ReplyTo != "" {
		if _, err := s.store.Message(org, c.reader(), in.ReplyTo); err != nil {
			storeError(w, err)
			return
		}
		m.ReplyTo = in.ReplyTo
	}
	if in.ClientID != "" {
		if !webKey.MatchString(in.ClientID) || in.After != "" && (!webKey.MatchString(in.After) || in.After == in.ClientID) {
			writeError(w, 400, "bad_request", "invalid message key")
			return
		}
		m.ClientID, m.after = in.ClientID, in.After
	}
	sent, perr := s.sendTo(r.Context(), a, in.To, m, "")
	if perr != nil {
		fail(w, perr)
		return
	}
	writeJSON(w, http.StatusOK, sent)
}
