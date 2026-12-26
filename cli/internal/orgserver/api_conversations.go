package orgserver

import (
	"cmp"
	"net/http"
	"slices"
	"time"

	"contextdrop.dev/context-drop/internal/pool"
)

// apiConversation is two agents that have written to each other: an edge of the graph whose nodes are
// GET /v1/agents. It says who and how often, never what was said.
type apiConversation struct {
	// Agents are the two agents' API IDs, in order.
	Agents [2]string `json:"agents"`
	// Messages counts the sends and questions that got through, either way.
	Messages  int    `json:"messages"`
	StartedAt string `json:"started_at"`
	LastAt    string `json:"last_at"`
}

func (s *Server) handleAPIConversations(w http.ResponseWriter, r *http.Request, c apiCaller) {
	if !s.keepsChat() {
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
	out, err := s.apiConversations(c.org, since)
	if err != nil {
		storeError(w, err)
		return
	}
	if agent := q.Get("agent"); agent != "" {
		out = slices.DeleteFunc(out, func(v apiConversation) bool { return !slices.Contains(v.Agents[:], agent) })
	}
	writeJSON(w, http.StatusOK, map[string]any{"conversations": out})
}

// apiConversations are the pairs of listed agents with messages since a time, the latest first. A
// subagent's messages are its agent's, as in the list of agents.
func (s *Server) apiConversations(org string, since time.Time) ([]apiConversation, error) {
	_, ids, err := s.store.APIAgents(org)
	if err != nil {
		return nil, err
	}
	all, err := s.store.Agents(org)
	if err != nil {
		return nil, err
	}
	for _, a := range all {
		if a.Role != pool.RoleMain {
			if id, ok := ids[a.Root]; ok {
				ids[a.ID] = id
			}
		}
	}
	var from int64
	if !since.IsZero() {
		from = since.UnixMilli()
	}
	rows, err := s.store.db.Query(`SELECT sender, recipient, count(*), min(at), max(at) FROM chat_messages
		WHERE org = ? AND error_code = '' AND at >= ? GROUP BY sender, recipient`, org, from)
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
