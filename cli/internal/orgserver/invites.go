package orgserver

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/pool"
)

// An invite is a join token any member can make: it works for any number of machines until it
// expires, and making one never stops another. The org's own join token, from org creation, still works.

const inviteTTL = 7 * 24 * time.Hour

const inviteSchema = `
CREATE TABLE IF NOT EXISTS invites (
	hash TEXT PRIMARY KEY,
	org TEXT NOT NULL,
	created_by TEXT NOT NULL,
	expires BIGINT NOT NULL
)`

// Invite makes an invite to org and returns its token and when it expires.
func (s *Store) Invite(org, by string) (string, time.Time, error) {
	return s.invite("cdi_", org, by, inviteTTL)
}

// invite makes an invite of the kind its prefix names: cdi_ admits machines, cdv_ people.
func (s *Store) invite(prefix, org, by string, ttl time.Duration) (string, time.Time, error) {
	tok := prefix + secret()
	expires := time.Now().Add(ttl)
	if err := s.exec(`INSERT INTO invites VALUES (?, ?, ?, ?)`, hash(tok), org, by, expires.UnixMilli()); err != nil {
		return "", time.Time{}, err
	}
	return tok, expires, nil
}

// orgForToken finds the org a join token or a live invite admits to.
func (s *Store) orgForToken(token string) (string, error) {
	var org string
	var err error
	if strings.HasPrefix(token, "cdi_") {
		err = s.db.QueryRow(`SELECT org FROM invites WHERE hash = ? AND expires > ?`, hash(token), time.Now().UnixMilli()).Scan(&org)
	} else {
		err = s.db.QueryRow(`SELECT id FROM orgs WHERE join_token_hash = ?`, hash(token)).Scan(&org)
	}
	if errors.Is(err, db.ErrNoRows) {
		return "", fmt.Errorf("invite %w or expired; ask someone in the org for a new one (`context-drop invite`)", ErrNotFound)
	}
	return org, err
}

// CreateOrgWith makes an org with machine as its first member, and returns the machine's credential.
func (s *Store) CreateOrgWith(org, machine string) (string, error) {
	if !orgID.MatchString(org) || org == "orgs" {
		return "", ErrBadName
	}
	if !pool.ValidMachineName(machine) {
		return "", ErrBadName
	}
	cred := "cdm_" + secret()
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.db.InTx(context.Background(), func(tx *db.Tx) error {
		// Nobody needs the org's own join token any more: members make invites.
		if _, err := tx.Exec(`INSERT INTO orgs VALUES (?, ?, ?)`, org, hash("cdj_"+secret()), now()); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO machines VALUES (?, ?, ?, ?)`, org, machine, hash(cred), now())
		return err
	})
	if db.Duplicate(err) {
		return "", fmt.Errorf("org %s %w; pick another name", org, ErrExists)
	}
	if err != nil {
		return "", err
	}
	s.changed.Store(true)
	return cred, nil
}

// signupLimit caps how many orgs one address, or one person, can make an hour.
const signupLimit = 5

// limiter caps how often each client does something in an hour.
type limiter struct {
	mu   sync.Mutex
	seen map[string][]time.Time
}

// allow counts one more for client, unless that would pass limit an hour.
func (l *limiter) allow(client string, limit int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil {
		l.seen = map[string][]time.Time{}
	}
	cutoff := time.Now().Add(-time.Hour)
	kept := l.seen[client][:0]
	for _, t := range l.seen[client] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= limit {
		l.seen[client] = kept
		return false
	}
	l.seen[client] = append(kept, time.Now())
	return true
}

// undo takes back client's latest count, for an attempt that made nothing.
func (l *limiter) undo(client string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n := len(l.seen[client]); n > 0 {
		l.seen[client] = l.seen[client][:n-1]
	}
}

// handleSignup makes an org with the calling machine as its first member. Anyone may when the server
// has open sign-up; otherwise it takes the admin token.
func (s *Server) handleSignup(w http.ResponseWriter, r *http.Request) {
	isAdmin := s.adminToken != "" && subtle.ConstantTimeCompare([]byte(bearer(r)), []byte(s.adminToken)) == 1
	if !s.OpenSignup && !s.admin(w, r) {
		return
	}
	if !isAdmin {
		if !s.signups.allow(s.client(r), signupLimit) {
			writeError(w, http.StatusTooManyRequests, "rate_limited", "too many new orgs from here; try again in an hour")
			return
		}
	}
	var in struct {
		Org     string `json:"org"`
		Machine string `json:"machine"`
	}
	if !decode(w, r, &in) {
		return
	}
	cred, err := s.store.CreateOrgWith(in.Org, in.Machine)
	if err != nil {
		storeError(w, err)
		return
	}
	s.log.Info("org created", "org", in.Org, "machine", in.Machine)
	writeJSON(w, http.StatusCreated, pool.JoinResponse{Org: in.Org, Machine: in.Machine, Credential: cred})
}

func (s *Server) handleInvite(w http.ResponseWriter, r *http.Request, c caller) {
	if !machinesOnly(w, c) {
		return
	}
	s.writeInvite(w, r, c.org, c.machine)
}

// writeInvite makes an invite and answers with it and the command a new machine runs.
func (s *Server) writeInvite(w http.ResponseWriter, r *http.Request, org, by string) {
	tok, expires, err := s.store.Invite(org, by)
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, pool.Invite{Token: tok, Command: joinCommand(s.origin(r), tok), Expires: expires.UTC()})
}

// client names where a request came from, for rate limits.
func (s *Server) client(r *http.Request) string {
	if s.ClientIP != nil {
		return s.ClientIP(r)
	}
	return r.RemoteAddr
}

// joinCommand is what a new machine runs to join: with an invite, or with none, by approval in the browser.
func joinCommand(origin, invite string) string {
	cmd := "context-drop join"
	if origin != pool.DefaultServer {
		cmd += " --server " + origin
	}
	if invite != "" {
		cmd += " " + invite
	}
	return cmd
}
