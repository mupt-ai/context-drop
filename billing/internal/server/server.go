// Package server is the billing service's HTTP face: an org's owner starting a checkout or opening the
// customer portal, with an owner assertion from Context Drop's console; Stripe's webhook; and
// entitlement reads for first-party services.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"contextdrop.dev/billing/internal/billing"
	"contextdrop.dev/billing/internal/db"
	"contextdrop.dev/billing/internal/identity"
)

// MaxAssertionLife is the longest an owner assertion may be good for: one that claims longer is refused.
const MaxAssertionLife = 5 * time.Minute

// Server serves billing.
type Server struct {
	inference *billing.Inference
	billing   *billing.Service
	db        *db.DB
	owners    identity.Assertions
	callers   identity.Callers
	console   string // Context Drop's console origin, where owners come from and go back to
	now       func() time.Time
	log       *slog.Logger
}

// Config is what a server is made with. Owners and Callers left nil refuse everything.
type Config struct {
	Inference *billing.Inference
	Billing   *billing.Service
	DB        *db.DB
	Owners    identity.Assertions
	Callers   identity.Callers
	// Console is the origin of Context Drop's console, such as https://console.contextdrop.dev.
	Console string
	Now     func() time.Time
	Log     *slog.Logger
}

const schema = `
CREATE TABLE IF NOT EXISTS billing_assertions (
	nonce TEXT PRIMARY KEY,
	expires BIGINT NOT NULL
)`

// New makes a server.
func New(c Config) (*Server, error) {
	u, err := url.Parse(c.Console)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("the console URL must be an origin, like https://console.contextdrop.dev")
	}
	if err := c.DB.Migrate(schema); err != nil {
		return nil, err
	}
	s := &Server{inference: c.Inference, billing: c.Billing, db: c.DB, owners: c.Owners, callers: c.Callers, console: strings.TrimRight(c.Console, "/"), now: c.Now, log: c.Log}
	if s.owners == nil {
		s.owners = identity.Unwired{}
	}
	if s.callers == nil {
		s.callers = identity.Unwired{}
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	return s, nil
}

// OrgExists adapts Context Drop's word on orgs to billing's keys.
func OrgExists(orgs identity.Orgs) func(ctx context.Context, key string) (bool, error) {
	return func(ctx context.Context, key string) (bool, error) {
		o, err := identity.ParseKey(key)
		if err != nil {
			return false, err
		}
		return orgs.Exists(ctx, o)
	}
}

// Register adds the routes to mux.
func (s *Server) Register(mux *http.ServeMux) {
	if i := s.inference; i != nil {
		mux.HandleFunc("POST /v1/inference/chat/completions", i.Chat)
		mux.HandleFunc("POST /v1/inference/computer", func(w http.ResponseWriter, r *http.Request) {
			if _, ok := s.caller(w, r); !ok {
				return
			}
			var in struct {
				Grant, Action string
				Seconds       *int64
			}
			if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&in) != nil || i.Computer(r.Context(), in.Grant, in.Action, in.Seconds) != nil {
				writeError(w, 409, "computer", "Prepaid computer unavailable")
				return
			}
			w.WriteHeader(204)
		})
		mux.HandleFunc("POST /v1/inference/stripe", func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
			if err != nil {
				http.Error(w, "invalid event", 400)
				return
			}
			if i.Webhook(r.Context(), body, r.Header.Get("Stripe-Signature"), s.now()) != nil {
				http.Error(w, "event not applied", 500)
				return
			}
			w.WriteHeader(204)
		})
		mux.HandleFunc("POST /v1/owner/inference", s.owner(func(w http.ResponseWriter, r *http.Request, _ request, o identity.Owner) {
			if o.Computer != "managed" {
				writeError(w, 409, "computer_required", "Managed computers are unavailable.")
				return
			}
			link, err := i.Checkout(r.Context(), o.Org, s.back(o.Org))
			if err != nil {
				writeError(w, 503, "unavailable", "Inference checkout is unavailable.")
				return
			}
			writeJSON(w, 200, map[string]string{"url": link})
		}))
	}
	mux.HandleFunc("POST /v1/owner/status", s.owner(s.handleStatus))
	mux.HandleFunc("POST /v1/owner/checkout", s.owner(s.handleCheckout))
	mux.HandleFunc("POST /v1/owner/portal", s.owner(s.handlePortal))
	mux.HandleFunc("POST /v1/owner/limit", s.owner(s.handleLimit))
	mux.HandleFunc("OPTIONS /v1/owner/{route}", s.preflight)
	mux.HandleFunc("POST "+billing.WebhookPath, s.billing.Webhook)
	mux.HandleFunc("GET /v1/entitlements/{org}", s.handleEntitlement)
	mux.HandleFunc("POST /v1/usage", s.handleUsage)
	mux.HandleFunc("POST /v1/orgs/deleted", s.handleOrgDeleted)
	// Cloud Run's front end keeps some paths that end in z for itself, so /health is the one a deploy checks.
	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	mux.HandleFunc("GET /health", ok)
	mux.HandleFunc("GET /healthz", ok)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

// request is what an owner's browser posts: as a form when it is sent on to Stripe, or as JSON from
// the console's own page.
type request struct {
	Assertion  string `json:"assertion"`
	Plan       string `json:"plan"`
	LimitCents *int64 `json:"limit_cents"`
	form       bool
}

func readRequest(r *http.Request) (request, error) {
	r.Body = http.MaxBytesReader(nil, r.Body, 64<<10)
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		if err := r.ParseForm(); err != nil {
			return request{}, err
		}
		return request{Assertion: r.PostForm.Get("assertion"), Plan: r.PostForm.Get("plan"), form: true}, nil
	}
	var in request
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return request{}, err
	}
	return in, json.Unmarshal(body, &in)
}

// owner admits a request carrying an owner assertion it has not seen before, good now, for billing,
// about an org Context Drop still has.
func (s *Server) owner(h func(http.ResponseWriter, *http.Request, request, identity.Owner)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.cors(w, r)
		in, err := readRequest(r)
		if err != nil || in.Assertion == "" {
			writeError(w, http.StatusBadRequest, "bad_request", "post an owner assertion from the console")
			return
		}
		o, err := s.owners.Verify(r.Context(), in.Assertion)
		switch {
		case errors.Is(err, identity.ErrNotWired):
			writeError(w, http.StatusServiceUnavailable, "unavailable", err.Error())
			return
		case err != nil:
			s.log.Warn("billing: owner assertion refused", "err", err)
			writeError(w, http.StatusUnauthorized, "unauthorized", "that sign-in is not good here; start again from the console")
			return
		}
		now := s.now()
		if !o.Org.Valid() || o.User == "" || o.Nonce == "" || !now.Before(o.Expires) || o.Expires.Sub(now) > MaxAssertionLife {
			writeError(w, http.StatusUnauthorized, "unauthorized", "that sign-in is not good here; start again from the console")
			return
		}
		if fresh, err := s.spend(r.Context(), o); err != nil {
			writeError(w, http.StatusInternalServerError, "failed", "try again")
			return
		} else if !fresh {
			writeError(w, http.StatusUnauthorized, "unauthorized", "that sign-in was used already; start again from the console")
			return
		}
		h(w, r, in, o)
	}
}

// spend takes an assertion's nonce, reporting false when it was taken already. Nonces are kept until
// their assertion would be refused anyway.
func (s *Server) spend(ctx context.Context, o identity.Owner) (bool, error) {
	fresh := false
	err := s.db.InTx(ctx, func(tx *db.Tx) error {
		if _, err := tx.Exec(`DELETE FROM billing_assertions WHERE expires < ?`, s.now().Unix()); err != nil {
			return err
		}
		// ON CONFLICT rather than a duplicate key's error, which would end a Postgres transaction.
		res, err := tx.Exec(`INSERT INTO billing_assertions (nonce, expires) VALUES (?, ?) ON CONFLICT (nonce) DO NOTHING`, o.Nonce, o.Expires.Unix()+1)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		fresh = n == 1
		return err
	})
	return fresh, err
}

// cors lets the console's own page read the owner routes' answers (status, and the Stripe page to go
// to); no other site's page is let in.
func (s *Server) cors(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") == s.console {
		w.Header().Set("Access-Control-Allow-Origin", s.console)
		w.Header().Set("Vary", "Origin")
	}
}

func (s *Server) preflight(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != s.console {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	s.cors(w, r)
	w.Header().Set("Access-Control-Allow-Methods", "POST")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
	w.WriteHeader(http.StatusNoContent)
}

// back is where Stripe sends an owner back to: the org's page in the console. Nothing there is taken
// as word of a payment.
func (s *Server) back(o identity.Org) string {
	return s.console + "/?org=" + url.QueryEscape(o.ID) + "#billing"
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request, _ request, o identity.Owner) {
	st, err := s.billing.Status(r.Context(), o.Org.Key())
	if err != nil {
		billingError(w, err)
		return
	}
	if i := s.inference; i != nil && o.Computer != "" {
		st.InferenceComputer = o.Computer == "managed"
		if balance, err := i.Balance(r.Context(), o.Org); err == nil {
			st.InferenceBalance = &balance
			if spent, err := i.Spending(r.Context(), o.Org); err == nil {
				st.Prepaid = &spent
				st.InferenceReady = i.Ready(r.Context())
			}
		}
	}
	writeJSON(w, http.StatusOK, st)
}

// handleCheckout sends an owner to Stripe's page to pay for a plan: by a redirect when the console
// posted a form, or with its address as JSON.
func (s *Server) handleCheckout(w http.ResponseWriter, r *http.Request, in request, o identity.Owner) {
	link, err := s.billing.Checkout(r.Context(), o.Org.Key(), in.Plan, s.back(o.Org))
	if err != nil {
		billingError(w, err)
		return
	}
	s.log.Info("billing: checkout", "org", o.Org.ID, "plan", in.Plan, "user", o.User)
	s.send(w, r, in, link)
}

// handleLimit sets the most the owner's org spends in a billing period, and answers with its billing.
func (s *Server) handleLimit(w http.ResponseWriter, r *http.Request, in request, o identity.Owner) {
	if in.LimitCents == nil {
		writeError(w, http.StatusBadRequest, "bad_request", "send limit_cents")
		return
	}
	if err := s.billing.SetLimit(r.Context(), o.Org.Key(), *in.LimitCents); err != nil {
		billingError(w, err)
		return
	}
	s.log.Info("billing: limit set", "org", o.Org.ID, "cents", *in.LimitCents, "user", o.User)
	s.handleStatus(w, r, in, o)
}

func (s *Server) handlePortal(w http.ResponseWriter, r *http.Request, in request, o identity.Owner) {
	link, err := s.billing.Portal(r.Context(), o.Org.Key(), s.back(o.Org))
	if err != nil {
		billingError(w, err)
		return
	}
	s.send(w, r, in, link)
}

func (s *Server) send(w http.ResponseWriter, r *http.Request, in request, link string) {
	if in.form {
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, link, http.StatusSeeOther)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"url": link})
}

// handleEntitlement answers a first-party service with what an org has paid for, from billing's own
// records. The org is named by its ID and when it was made (?created=, RFC 3339).
func (s *Server) handleEntitlement(w http.ResponseWriter, r *http.Request) {
	caller, ok := s.caller(w, r)
	if !ok {
		return
	}
	created, err := time.Parse(time.RFC3339Nano, r.URL.Query().Get("created"))
	o := identity.Org{ID: r.PathValue("org"), Created: created}
	if err != nil || !o.Valid() {
		writeError(w, http.StatusBadRequest, "bad_request", "name the org by its ID and ?created=, when it was made")
		return
	}
	e, err := s.billing.Entitlement(r.Context(), o.Key())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "entitlements could not be read just now")
		return
	}
	s.log.Debug("billing: entitlement read", "org", o.ID, "caller", caller)
	writeJSON(w, http.StatusOK, map[string]any{"org": o.ID, "created": o.Created.UTC(), "active": e.Active, "plan": e.Plan,
		"from": e.From, "until": e.Until, "sandbox_seconds": e.SandboxSeconds})
}

// caller admits a request from one of Context Drop's own services, or answers it.
func (s *Server) caller(w http.ResponseWriter, r *http.Request) (string, bool) {
	caller, err := s.callers.Caller(r)
	switch {
	case errors.Is(err, identity.ErrNotWired):
		writeError(w, http.StatusServiceUnavailable, "unavailable", err.Error())
		return "", false
	case err != nil:
		writeError(w, http.StatusUnauthorized, "unauthorized", "only Context Drop's own services call this")
		return "", false
	}
	return caller, true
}

// usage is sandbox time an org used, as Context Drop's server sends it once a hold is settled: ID is the
// hold's, so sending it again is counted once.
type usage struct {
	Org     string    `json:"org"`
	Created time.Time `json:"created"`
	ID      string    `json:"id"`
	Seconds int64     `json:"seconds"`
	At      time.Time `json:"at"`
}

// handleUsage takes sandbox time an org used, from Context Drop's own server, to bill it.
func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	caller, ok := s.caller(w, r)
	if !ok {
		return
	}
	var in usage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "send {org, created, id, seconds, at}")
		return
	}
	o := identity.Org{ID: in.Org, Created: in.Created}
	if !o.Valid() {
		writeError(w, http.StatusBadRequest, "bad_request", "name the org by its ID and when it was made")
		return
	}
	switch err := s.billing.RecordUsage(r.Context(), o.Key(), in.ID, in.Seconds, in.At); {
	case errors.Is(err, billing.ErrBadUsage):
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
	case errors.Is(err, billing.ErrUsageConflict):
		writeError(w, http.StatusConflict, "refused", err.Error())
	case err != nil:
		writeError(w, http.StatusServiceUnavailable, "unavailable", "usage could not be kept just now; send it again")
	default:
		s.log.Debug("billing: usage", "org", o.ID, "id", in.ID, "seconds", in.Seconds, "caller", caller)
		writeJSON(w, http.StatusOK, map[string]string{"id": in.ID})
	}
}

func billingError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, billing.ErrUnknownPlan), errors.Is(err, billing.ErrBadLimit):
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
	case errors.Is(err, billing.ErrSubscribed), errors.Is(err, billing.ErrCheckoutOpen), errors.Is(err, billing.ErrMonthTurning):
		writeError(w, http.StatusConflict, "refused", err.Error())
	case errors.Is(err, billing.ErrNoCustomer), errors.Is(err, billing.ErrNoOrg):
		writeError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, billing.ErrStripe):
		writeError(w, http.StatusBadGateway, "unavailable", err.Error())
	case errors.Is(err, billing.ErrNotWired), errors.Is(err, identity.ErrNotWired):
		writeError(w, http.StatusServiceUnavailable, "unavailable", err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "failed", "billing could not do that just now")
	}
}

// handleOrgDeleted is Context Drop's server saying an org was deleted: billing sends its usage and ends
// its subscriptions at once, each with a last invoice.
func (s *Server) handleOrgDeleted(w http.ResponseWriter, r *http.Request) {
	caller, ok := s.caller(w, r)
	if !ok {
		return
	}
	var in struct {
		Org     string    `json:"org"`
		Created time.Time `json:"created"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "send {org, created}")
		return
	}
	o := identity.Org{ID: in.Org, Created: in.Created}
	if !o.Valid() {
		writeError(w, http.StatusBadRequest, "bad_request", "name the org by its ID and when it was made")
		return
	}
	switch err := s.billing.OrgDeleted(r.Context(), o.Key()); {
	case errors.Is(err, billing.ErrOrgThere):
		writeError(w, http.StatusConflict, "refused", err.Error())
	case errors.Is(err, billing.ErrNotWired), errors.Is(err, identity.ErrNotWired):
		writeError(w, http.StatusServiceUnavailable, "unavailable", err.Error())
	case err != nil:
		writeError(w, http.StatusServiceUnavailable, "unavailable", "the org's billing could not be ended just now; send it again")
	default:
		s.log.Info("billing: org deleted", "org", o.ID, "caller", caller)
		writeJSON(w, http.StatusOK, map[string]string{"org": o.ID})
	}
}
