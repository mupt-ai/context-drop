package managed

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

// Admin serves an org's policy and this month's usage to the server's operator, and takes a new policy,
// at /v1/admin/orgs/{org}/managed. Every call carries the server's admin token; with none set, every call
// is refused. It is the pilot's only way in: no org sets its own policy. hasOrg says whether the server has
// an org, so no policy waits for an org someone makes later under the name.
//
//	GET /v1/admin/orgs/{org}/managed → {org, policy, period, usage}
//	PUT /v1/admin/orgs/{org}/managed   {policy, by} → {org, policy, period, usage}
func Admin(s *Store, token string, hasOrg func(org string) bool) http.Handler {
	mux := http.NewServeMux()
	authed := func(fn http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			given := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
			if token == "" || subtle.ConstantTimeCompare([]byte(given), []byte(token)) != 1 {
				fail(w, http.StatusUnauthorized, "unauthorized", "managed policies need the server's admin token")
				return
			}
			if !hasOrg(r.PathValue("org")) {
				fail(w, http.StatusNotFound, "not_found", "the server has no such org")
				return
			}
			fn(w, r)
		}
	}
	mux.HandleFunc("GET /v1/admin/orgs/{org}/managed", authed(func(w http.ResponseWriter, r *http.Request) {
		s.report(w, r, r.PathValue("org"))
	}))
	mux.HandleFunc("PUT /v1/admin/orgs/{org}/managed", authed(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Policy *Policy `json:"policy"`
			By     string  `json:"by"`
		}
		dec := json.NewDecoder(io.LimitReader(r.Body, 1<<16))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil || in.Policy == nil {
			fail(w, http.StatusBadRequest, "bad_request", "send {\"policy\": {...}, \"by\": \"who\"}")
			return
		}
		by := strings.TrimSpace(in.By)
		if by == "" {
			fail(w, http.StatusBadRequest, "bad_request", "say who is setting the policy, in by")
			return
		}
		if err := s.SetPolicy(r.Context(), r.PathValue("org"), *in.Policy, by); errors.Is(err, ErrBadPolicy) {
			fail(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		} else if err != nil {
			fail(w, http.StatusInternalServerError, "failed", err.Error())
			return
		}
		s.report(w, r, r.PathValue("org"))
	}))
	return mux
}

func (s *Store) report(w http.ResponseWriter, r *http.Request, org string) {
	p, found, err := s.Policy(r.Context(), org)
	if err != nil {
		fail(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	if !found {
		fail(w, http.StatusNotFound, "not_found", "that org has no managed policy")
		return
	}
	period := Period(s.now())
	use, err := s.Usage(r.Context(), org, period, p)
	if err != nil {
		fail(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	write(w, http.StatusOK, map[string]any{"org": org, "policy": p, "period": period, "usage": use})
}

func fail(w http.ResponseWriter, status int, code, msg string) {
	write(w, status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
