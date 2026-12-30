package orgserver

import (
	"fmt"
	"net/http"
	"strings"

	"contextdrop.dev/context-drop/core/files"
	"contextdrop.dev/context-drop/services/server/db"
)

// Carry policies across the rename in the schema transaction. As in migrateAgentChat,
// the source is empty on fresh installs and subsequent starts. If both tables exist,
// an old private policy takes precedence over a less restrictive setting.
const filePolicySchema = `
CREATE TABLE IF NOT EXISTS file_policies (org TEXT PRIMARY KEY, policy TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS drop_policies AS SELECT * FROM file_policies WHERE FALSE;
INSERT INTO file_policies (org, policy)
SELECT org, policy FROM drop_policies WHERE TRUE
ON CONFLICT (org) DO UPDATE SET policy=excluded.policy WHERE excluded.policy='private';
DROP TABLE drop_policies`

func (s *Server) setFilePolicy(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, ok := s.owner(w, r, c, "can change file link access")
	if !ok {
		return
	}
	var in struct {
		Policy string `json:"policy"`
	}
	if !decode(w, r, &in) {
		return
	}
	switch in.Policy {
	case "public", "private", "decide":
	default:
		writeError(w, http.StatusBadRequest, "bad_request", "Choose a file link policy.")
		return
	}
	err := s.store.inOrg(org, func(tx *db.Tx) error {
		_, err := tx.Exec(`INSERT INTO file_policies (org,policy) VALUES (?,?) ON CONFLICT (org) DO UPDATE SET policy=excluded.policy`, org, in.Policy)
		return err
	})
	if err != nil {
		storeError(w, err)
		return
	}
	s.record(r, org, Event{Event: "org.file_policy", Actor: c.user.Name, Detail: in.Policy})
	writeJSON(w, http.StatusOK, in)
}

// FilePolicy binds a link to this incarnation of the org, not a reusable name.
func (s *Server) FilePolicy(org string) (policy, created string, err error) {
	err = s.store.db.QueryRow(`SELECT COALESCE(p.policy,'public'),o.created_at FROM orgs o LEFT JOIN file_policies p ON p.org=o.id WHERE o.id=?`, org).Scan(&policy, &created)
	if err == nil && policy != "private" && policy != "public" && policy != "decide" {
		err = fmt.Errorf("invalid file link policy")
	}
	return
}

func (s *Server) FileUpload(next http.HandlerFunc) http.HandlerFunc {
	return s.authed(func(w http.ResponseWriter, r *http.Request, c caller) {
		if machinesOnly(w, c) {
			next(w, r)
		}
	})
}

func privatePath(path string) bool {
	return strings.HasPrefix(path, "/f/p.") && files.ValidID(strings.TrimPrefix(path, "/f/"))
}

// A server redirect can still be part of a cross-site navigation. Start a new
// navigation from a console document so the browser sends its Strict cookie.
// Only pass a validated private path, never a request's raw query.
func resumeFile(w http.ResponseWriter, path string) {
	webHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, `<!doctype html><meta http-equiv="refresh" content="0;url=%s"><a href="%s">Open file</a>`, path, path)
}

// AllowDownload keeps the session on the console host. No bearer grant or object URL
// crosses origins; even a range request needs a live session and membership.
func (s *Server) AllowDownload(w http.ResponseWriter, r *http.Request, m files.Metadata) bool {
	path := "/f/" + m.ID
	if s.ConsoleURL != "" && !sameHost(r, s.ConsoleURL) {
		http.Redirect(w, r, s.ConsoleURL+path, http.StatusFound)
		return false
	}
	c, _, done := s.webSessionOf(w, r)
	if done {
		return false
	}
	if c.user == nil {
		// A navigation from chat or email may omit the Strict session. The
		// document's next request is same-origin, even if the original link
		// was copied from the console. Fetch metadata never grants access.
		if r.Method == http.MethodGet && r.Header.Get("Range") == "" && r.Header.Get("Sec-Fetch-Site") == "cross-site" && r.Header.Get("Sec-Fetch-Mode") == "navigate" {
			resumeFile(w, path)
			return false
		}
		webHeaders(w)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `<!doctype html><meta name="viewport" content="width=device-width,initial-scale=1"><title>Private file · Context Drop</title><h1>Private file</h1><p>Sign in with an account in the sharing org.</p>`)
		for _, login := range s.Logins {
			fmt.Fprintf(w, `<p><a href="/auth/%s/start?next=%s">Sign in with %s</a></p>`, login.Name, path, login.Name)
		}
		return false
	}
	var role string
	err := s.store.db.QueryRow(`SELECT m.role FROM org_members m JOIN orgs o ON o.id=m.org WHERE m.org=? AND o.created_at=? AND m.user_id=?`, m.PrivateOrg, m.OrgCreated, c.user.ID).Scan(&role)
	if err != nil || role == "" {
		http.Error(w, "Only current members of the sharing org can open this file.", http.StatusForbidden)
		return false
	}
	return true
}
