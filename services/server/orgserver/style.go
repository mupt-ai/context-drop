package orgserver

import (
	"net/http"
	"strings"
	"unicode/utf8"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/services/server/db"
)

// An org can say how its agents write to people (see agentapi.DefaultStyle). An owner sets it on the
// dashboard's Settings page, and any of the org's machines with `cdrop style`.

const styleSchema = `
CREATE TABLE IF NOT EXISTS org_styles (
	org TEXT PRIMARY KEY,
	text TEXT NOT NULL
)`

// evOrgStyle: actor said how agents write to people; detail is "reset" when the org went back to the
// default.
const evOrgStyle = "org.style"

// cleanStyle trims a style and says what's wrong with it, if anything.
func cleanStyle(text string) (string, string) {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	if !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
		return "", "the style isn't valid text"
	}
	if utf8.RuneCountInString(text) > agentapi.StyleMax {
		return "", "the style can have at most 2000 characters"
	}
	return text, ""
}

// SetStyle says how an org's agents write to people; an empty text takes the org's own style away.
func (s *Store) SetStyle(org, text string) error {
	return s.inOrg(org, func(tx *db.Tx) error {
		if text == "" {
			_, err := tx.Exec(`DELETE FROM org_styles WHERE org = ?`, org)
			return err
		}
		_, err := tx.Exec(`INSERT INTO org_styles (org, text) VALUES (?, ?)
			ON CONFLICT (org) DO UPDATE SET text = excluded.text`, org, text)
		return err
	})
}

// Style is an org's own style; empty when it has none.
func (s *Store) Style(org string) string {
	var text string
	_ = s.db.QueryRow(`SELECT text FROM org_styles WHERE org = ?`, org).Scan(&text)
	return text
}

func (s *Server) registerStyle(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/{org}/style", s.authed(s.handleStyle))
	mux.HandleFunc("PUT /api/org/style", s.webAPI(person, s.handleWebSetStyle))
}

// setStyle is a change of the org's style by actor, a person or a machine; it reports whether it
// answered the request with what was wrong.
func (s *Server) setStyle(w http.ResponseWriter, r *http.Request, org, actor, text string) bool {
	text, bad := cleanStyle(text)
	if bad != "" {
		writeError(w, http.StatusBadRequest, "bad_request", bad)
		return false
	}
	if err := s.store.SetStyle(org, text); err != nil {
		storeError(w, err)
		return false
	}
	detail := ""
	if text == "" {
		detail = "reset"
	}
	s.record(r, org, Event{Event: evOrgStyle, Actor: actor, Detail: detail})
	return true
}

// handleStyle reads the org's style for a machine, and sets it when the request carries one. A mod
// reads it too, since a mod may write to people, but only a machine changes it.
func (s *Server) handleStyle(w http.ResponseWriter, r *http.Request, c caller) {
	var in agentapi.StyleRequest
	if !decode(w, r, &in) {
		return
	}
	if in.Text != nil && (!machinesOnly(w, c) || !s.setStyle(w, r, c.org, c.machine, *in.Text)) {
		return
	}
	writeJSON(w, http.StatusOK, agentapi.StyleResult{Text: s.store.Style(c.org)})
}

// handleWebSetStyle sets the org's style from the dashboard; only an owner may.
func (s *Server) handleWebSetStyle(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, ok := s.owner(w, r, c, "says how its agents write to people")
	if !ok {
		return
	}
	var in agentapi.StyleRequest
	if !decode(w, r, &in) {
		return
	}
	if in.Text == nil {
		writeError(w, http.StatusBadRequest, "bad_request", "say how agents should write to people")
		return
	}
	actor := ""
	if c.user != nil {
		actor = c.user.Name
	}
	if !s.setStyle(w, r, org, actor, *in.Text) {
		return
	}
	writeJSON(w, http.StatusOK, agentapi.StyleResult{Text: s.store.Style(org)})
}
