package orgserver

import (
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"contextdrop.dev/context-drop/legacy/services/server/db"
)

// An org can have a name to show, which its owners change. Its ID never changes: credentials, links,
// configs and agent IDs all carry it. Without a name the org shows its ID.

const orgNameSchema = `
CREATE TABLE IF NOT EXISTS org_names (
	org TEXT PRIMARY KEY,
	name TEXT NOT NULL
)`

// orgNameMax is how many characters an org's name may have.
const orgNameMax = 64

// evOrgRenamed: actor named the org; detail is the name, or empty when it went back to its ID.
const evOrgRenamed = "org.renamed"

// cleanOrgName trims a name and says what's wrong with it, if anything.
func cleanOrgName(name string) (string, string) {
	name = strings.TrimSpace(name)
	if !utf8.ValidString(name) {
		return "", "the name isn't valid text"
	}
	if utf8.RuneCountInString(name) > orgNameMax {
		return "", "the name can have at most 64 characters"
	}
	if strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", "the name can't have line breaks, tabs or other control characters"
	}
	return name, ""
}

// SetOrgName names an org; a name that is empty or the org's ID takes the name away.
func (s *Store) SetOrgName(org, name string) error {
	return s.inOrg(org, func(tx *db.Tx) error {
		if name == "" || name == org {
			_, err := tx.Exec(`DELETE FROM org_names WHERE org = ?`, org)
			return err
		}
		_, err := tx.Exec(`INSERT INTO org_names (org, name) VALUES (?, ?)
			ON CONFLICT (org) DO UPDATE SET name = excluded.name`, org, name)
		return err
	})
}

// orgName is the name an org shows: its own, or its ID.
func (s *Store) orgName(org string) string {
	var name string
	if s.db.QueryRow(`SELECT name FROM org_names WHERE org = ?`, org).Scan(&name) != nil || name == "" {
		return org
	}
	return name
}

// withOrgNames sets the name each org shows.
func (s *Server) withOrgNames(orgs []OrgRole) {
	for i := range orgs {
		orgs[i].Name = s.store.orgName(orgs[i].ID)
	}
}

func (s *Server) registerOrgNames(mux *http.ServeMux) {
	mux.HandleFunc("PUT /api/org/name", s.webAPI(person, s.handleWebSetOrgName))
}

// handleWebSetOrgName names the org; only an owner may.
func (s *Server) handleWebSetOrgName(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, ok := s.owner(w, r, c, "renames it")
	if !ok {
		return
	}
	var in struct {
		Name *string `json:"name"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Name == nil {
		writeError(w, http.StatusBadRequest, "bad_request", "say what to name the org")
		return
	}
	name, bad := cleanOrgName(*in.Name)
	if bad != "" {
		writeError(w, http.StatusBadRequest, "bad_request", bad)
		return
	}
	if name == org {
		name = ""
	}
	if err := s.store.SetOrgName(org, name); err != nil {
		storeError(w, err)
		return
	}
	actor := ""
	if c.user != nil {
		actor = c.user.Name
	}
	s.record(r, org, Event{Event: evOrgRenamed, Actor: actor, Detail: name})
	writeJSON(w, http.StatusOK, map[string]string{"name": s.store.orgName(org)})
}
