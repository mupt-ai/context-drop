package orgserver

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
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

// assertionLife is how long an owner assertion is good for: long enough to reach the billing service,
// which takes none good for more than five minutes.
const assertionLife = 2 * time.Minute

// handleWebBillingAssertion gives an org's owner, and nobody else, a statement for the billing service
// that they own the org: the console hands it to billing to start a checkout, open Stripe's portal, set
// the spending limit, or read the org's billing. Billing takes each one once, and only for a short while.
//
//	POST /api/billing/assertion?org= → {assertion, url}
func (s *Server) handleWebBillingAssertion(w http.ResponseWriter, r *http.Request, c webCaller) {
	if s.BillingToken == "" || s.BillingURL == "" {
		http.NotFound(w, r)
		return
	}
	org, ok := s.owner(w, r, c, "manages its billing")
	if !ok {
		return
	}
	created, found, err := s.store.OrgCreated(org)
	switch {
	case err != nil:
		storeError(w, err)
		return
	case !found:
		writeError(w, http.StatusNotFound, "not_found", "no org "+org)
		return
	}
	computer := ""
	if s.InferenceComputer != nil {
		computer = s.InferenceComputer(r.Context(), org)
	}
	signed, err := ownerAssertion(s.BillingToken, c.user.ID, org, computer, created, time.Now().Add(assertionLife))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed", "try again")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"assertion": signed, "url": strings.TrimRight(s.BillingURL, "/")})
}

// ownerAssertion signs, for the billing service alone, that user owns org (made at created), until
// expires: "v1." + the statement + "." + its signature, each base64url without padding. The key is drawn
// from the secret the two share, so the secret itself never signs. Billing's identity.ContextDrop
// checks it.
func ownerAssertion(token, user, org, computer string, created, expires time.Time) (string, error) {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return signAssertion(token, assertion{Computer: computer, Audience: "billing", User: user, Org: org,
		Created: created.UTC().Format(time.RFC3339Nano), Nonce: hex.EncodeToString(nonce), Expires: expires.Unix()})
}

type assertion struct {
	Computer string `json:"computer,omitempty"`
	Audience string `json:"aud"`
	User     string `json:"user"`
	Org      string `json:"org"`
	Created  string `json:"created"`
	Nonce    string `json:"nonce"`
	Expires  int64  `json:"exp"`
}

func signAssertion(token string, a assertion) (string, error) {
	statement, err := json.Marshal(a)
	if err != nil {
		return "", err
	}
	k := hmac.New(sha256.New, []byte(token))
	k.Write([]byte("context-drop billing owner assertion v1"))
	m := hmac.New(sha256.New, k.Sum(nil))
	body := "v1." + base64.RawURLEncoding.EncodeToString(statement)
	m.Write([]byte(body))
	return body + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil)), nil
}

// billingOrigin is the billing service's origin, which the console's page may call; "" without one.
func (s *Server) billingOrigin() string {
	if s.BillingToken == "" || s.BillingURL == "" {
		return ""
	}
	u, err := url.Parse(s.BillingURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}
