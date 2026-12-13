package orgserver

import (
	"crypto/subtle"
	"net/http"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/db"
)

// OrgCreated is when org was made, which, with its ID, names it for good: an org made later under the
// same ID is another org. found is false for an org the server does not have.
func (s *Store) OrgCreated(org string) (created time.Time, found bool, err error) {
	var at string
	err = s.db.QueryRow(`SELECT created_at FROM orgs WHERE id = ?`, org).Scan(&at)
	if db.NoRows(err) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	created, err = time.Parse(time.RFC3339Nano, at)
	return created, err == nil, err
}

// handleBillingOrg answers the billing service, and no one else, whether an org is still there: the one
// with the ID that was made at ?created=. Billing asks before it ends an org's subscription.
//
//	GET /v1/billing/orgs/{org}?created=RFC3339Nano → {exists}
func (s *Server) handleBillingOrg(w http.ResponseWriter, r *http.Request) {
	given := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if s.BillingToken == "" || subtle.ConstantTimeCompare([]byte(given), []byte(s.BillingToken)) != 1 {
		writeError(w, http.StatusUnauthorized, "unauthorized", "only the billing service asks this")
		return
	}
	want, err := time.Parse(time.RFC3339Nano, r.URL.Query().Get("created"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "say when the org was made, as ?created=")
		return
	}
	created, found, err := s.store.OrgCreated(r.PathValue("org"))
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "the org could not be looked up just now")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"exists": found && created.Equal(want)})
}
