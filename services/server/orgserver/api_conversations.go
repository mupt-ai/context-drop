package orgserver

import (
	"cmp"
	"net/http"
	"slices"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// apiConversation is two agents that have written to each other: an edge of the graph whose nodes are
// GET /v1/members.
type apiConversation = agentapi.Conversation

func (s *Server) handleAPIConversations(w http.ResponseWriter, r *http.Request, c apiCaller) {
	if !s.keepsMessages() {
		writeError(w, http.StatusNotFound, "not_found", "this server keeps no messages between agents")
		return
	}
	q := r.URL.Query()
	var since time.Time
	if v := q.Get("since"); v != "" {
		var err error
		if since, err = time.Parse(time.RFC3339, v); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "since is a time like 2026-12-24T17:00:00Z")
			return
		}
	}
	_, ids, err := s.store.APIAgents(c.org)
	if err != nil {
		storeError(w, err)
		return
	}
	out, err := s.apiConversations(c.org, c.user, since, ids)
	if err != nil {
		storeError(w, err)
		return
	}
	if with := q.Get("with"); with != "" {
		out = slices.DeleteFunc(out, func(v apiConversation) bool { return !slices.Contains(v.Agents[:], with) })
	}
	writeJSON(w, http.StatusOK, map[string]any{"conversations": out})
}

// apiConversations are the pairs of listed agents with messages since a time that reader may read, the latest first. A
// subagent's messages are its agent's, as in the list of agents.
// ids is what each listed agent is told as, by its org ID.
func (s *Server) apiConversations(org, reader string, since time.Time, ids map[string]string) ([]apiConversation, error) {
	var from int64
	if !since.IsZero() {
		from = since.UnixMilli()
	}
	cond, args := readable(org, reader)
	rows, err := s.store.db.Query(`SELECT COALESCE(NULLIF(sender_main, ''), sender), COALESCE(NULLIF(recipient_main, ''), recipient), count(*), min(at), max(at)
		FROM messages WHERE `+cond+` AND error_code = '' AND (kind <> ? OR answer_at > 0) AND at >= ?
		GROUP BY 1, 2`, append(args, kindAsk, from)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type span struct {
		n           int
		first, last int64
	}
	pairs := map[[2]string]span{}
	for rows.Next() {
		var sender, recipient string
		var got span
		if err := rows.Scan(&sender, &recipient, &got.n, &got.first, &got.last); err != nil {
			return nil, err
		}
		a, b := ids[sender], ids[recipient]
		// An end the API does not list is no node, and an agent's own subagents are no edge.
		if a == "" || b == "" || a == b {
			continue
		}
		key := [2]string{min(a, b), max(a, b)}
		if had, ok := pairs[key]; ok {
			got = span{had.n + got.n, min(had.first, got.first), max(had.last, got.last)}
		}
		pairs[key] = got
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	keys := make([][2]string, 0, len(pairs))
	for k := range pairs {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b [2]string) int {
		return cmp.Or(cmp.Compare(pairs[b].last, pairs[a].last), slices.Compare(a[:], b[:]))
	})
	stamp := func(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339) }
	out := make([]apiConversation, 0, len(keys))
	for _, k := range keys {
		p := pairs[k]
		out = append(out, apiConversation{Agents: k, Messages: p.n, StartedAt: stamp(p.first), LastAt: stamp(p.last)})
	}
	return out, nil
}

// handleConversations is `cdrop list --conversations`: the same pairs, by the IDs the CLI lists agents by.
func (s *Server) handleConversations(w http.ResponseWriter, r *http.Request, c caller) {
	if !machinesOnly(w, c) {
		return
	}
	var in agentapi.ConversationsRequest
	if !decode(w, r, &in) {
		return
	}
	if !s.keepsMessages() {
		writeError(w, http.StatusBadRequest, "unsupported", "this server keeps no messages between agents")
		return
	}
	_, ids, err := s.store.APIAgents(c.org)
	if err != nil {
		storeError(w, err)
		return
	}
	for id := range ids {
		ids[id] = id
	}
	var since time.Time
	if in.Since > 0 {
		since = time.UnixMilli(in.Since)
	}
	out, err := s.apiConversations(c.org, "", since, ids)
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, agentapi.ConversationsResult{Conversations: out})
}
