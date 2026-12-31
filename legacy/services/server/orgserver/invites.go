package orgserver

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/services/server/db"
	"contextdrop.dev/context-drop/legacy/services/server/tailnet"
)

// An invite lets one machine or one person into an org, once. Anyone in the org can make one; an owner
// sees the ones not yet used and can revoke them. The org's own join token, from org creation by the
// admin, still works for scripts.

const (
	// machineInviteTTL is how long an invite for a machine (`cdrop invite`) works.
	machineInviteTTL = 24 * time.Hour
	// inviteKept is how long a used, revoked, or expired invite is kept, so whoever tries it hears which.
	inviteKept = 7 * 24 * time.Hour
)

// The kinds of invite, by their prefix: one for a machine, and two for a person, one that someone in
// the org shares and one that `cdrop web` opens.
const (
	machineInvite = "cdi_"
	peopleLink    = "cdv_"
	personLink    = "cdo_"
)

const inviteSchema = `
CREATE TABLE IF NOT EXISTS invites (
	hash TEXT PRIMARY KEY,
	org TEXT NOT NULL,
	created_by TEXT NOT NULL,
	expires BIGINT NOT NULL,
	kind TEXT NOT NULL DEFAULT '',
	created BIGINT NOT NULL DEFAULT 0,
	used_at BIGINT NOT NULL DEFAULT 0,
	used_by TEXT NOT NULL DEFAULT '',
	revoked_at BIGINT NOT NULL DEFAULT 0
)`

// Invite makes an invite for one machine to org and returns its token and when it expires.
func (s *Store) Invite(org, by string) (string, time.Time, error) {
	return s.invite(machineInvite, org, by, machineInviteTTL)
}

// invite makes an invite of the kind its prefix names.
func (s *Store) invite(prefix, org, by string, ttl time.Duration) (string, time.Time, error) {
	tok := prefix + secret()
	kind := "person"
	if prefix == machineInvite {
		kind = "machine"
	}
	expires := time.Now().Add(ttl)
	if err := s.exec(`INSERT INTO invites (hash, org, created_by, expires, kind, created) VALUES (?, ?, ?, ?, ?, ?)`,
		hash(tok), org, by, expires.UnixMilli(), kind, time.Now().UnixMilli()); err != nil {
		return "", time.Time{}, err
	}
	return tok, expires, nil
}

// goneError is an invite or request that existed but can no longer be used; Code says why.
type goneError struct{ Code, Msg string }

func (e *goneError) Error() string { return e.Msg }

var errNoMachineInvite = fmt.Errorf("invite %w; ask someone in the org for a new one (`cdrop invite`)", ErrNotFound)

// inviteRow is the part of a live invite a join needs.
type inviteRow struct{ org, createdBy string }

const inviteQuery = `SELECT org, created_by, expires, used_at, revoked_at FROM invites WHERE hash = ?`

// liveInvite reads an invite from row, a query of inviteQuery, or says why it can't be used.
func liveInvite(row *sql.Row, token string) (inviteRow, error) {
	var inv inviteRow
	var expires, used, revoked int64
	err := row.Scan(&inv.org, &inv.createdBy, &expires, &used, &revoked)
	again := "ask someone in the org for a new one"
	if strings.HasPrefix(token, machineInvite) {
		again += " (`cdrop invite`)"
	}
	switch {
	case db.NoRows(err) && strings.HasPrefix(token, machineInvite):
		return inv, errNoMachineInvite
	case db.NoRows(err):
		return inv, errNoInvite
	case err != nil:
		return inv, err
	case revoked > 0:
		return inv, &goneError{"revoked", "this invite was revoked; " + again}
	case used > 0:
		return inv, &goneError{"used", "this invite was already used; " + again}
	case expires <= time.Now().UnixMilli():
		return inv, &goneError{"expired", "this invite expired; " + again}
	}
	return inv, nil
}

// takeInvite spends a live invite for whoever uses it.
func takeInvite(tx *db.Tx, token, usedBy string) (inviteRow, error) {
	inv, err := liveInvite(tx.QueryRow(inviteQuery+tx.ForUpdate(), hash(token)), token)
	if err != nil {
		return inv, err
	}
	_, err = tx.Exec(`UPDATE invites SET used_at = ?, used_by = ? WHERE hash = ?`, time.Now().UnixMilli(), usedBy, hash(token))
	return inv, err
}

// ownerOf is the person behind who made an invite: the person, or whoever added the machine that made it.
func ownerOf(tx *db.Tx, org, by string) (string, error) {
	if strings.HasPrefix(by, "u_") { // machine names have no underscore
		return by, nil
	}
	var owner string
	err := tx.QueryRow(`SELECT user_id FROM machine_owners WHERE org = ? AND machine = ?`, org, by).Scan(&owner)
	if db.NoRows(err) {
		return "", nil
	}
	return owner, err
}

// revokeInvitesBy revokes the invites someone made that nobody has used, when they leave the org.
func revokeInvitesBy(tx *db.Tx, org, by string) error {
	_, err := tx.Exec(`UPDATE invites SET revoked_at = ? WHERE org = ? AND created_by = ? AND used_at = 0 AND revoked_at = 0`,
		time.Now().UnixMilli(), org, by)
	return err
}

// PendingInvite is an invite nobody has used yet, as an owner sees it.
type PendingInvite struct {
	ID   string `json:"id"`
	Kind string `json:"kind"` // machine or person
	// By is who made it: a person's name, or a machine's.
	By      string `json:"by"`
	Created int64  `json:"created,omitempty"` // Unix milliseconds
	Expires int64  `json:"expires"`
}

// PendingInvites lists an org's invites that can still be used, newest first.
func (s *Store) PendingInvites(org string) ([]PendingInvite, error) {
	rows, err := s.db.Query(`SELECT i.hash, i.kind, COALESCE(u.name, i.created_by), i.created, i.expires
		FROM invites i LEFT JOIN users u ON u.id = i.created_by
		WHERE i.org = ? AND i.used_at = 0 AND i.revoked_at = 0 AND i.expires > ? ORDER BY i.created DESC, i.expires DESC`,
		org, time.Now().UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PendingInvite{}
	for rows.Next() {
		var p PendingInvite
		if err := rows.Scan(&p.ID, &p.Kind, &p.By, &p.Created, &p.Expires); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// RevokeInvite stops an invite nobody has used yet, and returns it.
func (s *Store) RevokeInvite(org, id string) (PendingInvite, error) {
	var p PendingInvite
	err := s.db.QueryRow(`SELECT i.hash, i.kind, COALESCE(u.name, i.created_by), i.created, i.expires
		FROM invites i LEFT JOIN users u ON u.id = i.created_by WHERE i.org = ? AND i.hash = ?`, org, id).
		Scan(&p.ID, &p.Kind, &p.By, &p.Created, &p.Expires)
	if db.NoRows(err) {
		return p, fmt.Errorf("invite %w", ErrNotFound)
	}
	if err != nil {
		return p, err
	}
	res, err := s.db.Exec(`UPDATE invites SET revoked_at = ? WHERE org = ? AND hash = ? AND used_at = 0 AND revoked_at = 0 AND expires > ?`,
		time.Now().UnixMilli(), org, id, time.Now().UnixMilli())
	if err != nil {
		return p, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return p, &goneError{"used", "this invite was already used, revoked, or expired"}
	}
	s.changed.Store(true)
	return p, nil
}

// CreateOrgWith makes an org with machine as its first member, and returns the machine's credential.
func (s *Store) CreateOrgWith(org, machine string) (string, error) {
	if !orgID.MatchString(org) || org == "orgs" {
		return "", ErrBadName
	}
	if err := joinName(machine); err != nil {
		return "", err
	}
	cred := "cdm_" + secret()
	err := s.db.InTx(context.Background(), func(tx *db.Tx) error {
		// Nobody needs the org's own join token any more: members make invites.
		if _, err := tx.Exec(`INSERT INTO orgs VALUES (?, ?, ?)`, org, hash("cdj_"+secret()), now()); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO machines (org, name, cred_hash, joined_at) VALUES (?, ?, ?, ?)`, org, machine, hash(cred), now())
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
	var in struct {
		Org     string `json:"org"`
		Machine string `json:"machine"`
	}
	isAdmin := s.adminToken != "" && subtle.ConstantTimeCompare([]byte(bearer(r)), []byte(s.adminToken)) == 1
	decoded := false
	if _, ok := tailnet.From(r.Context()); ok && s.Tailnet {
		// A person on the tailnet starts an org as themself, and owns it, admin token or not: `init`
		// sends the token whenever its environment has one, as it does on the server's own host.
		if !fromCLI(w, r) || !decode(w, r, &in) || s.tailnetSignup(w, r, in.Org, in.Machine) {
			return
		}
		if !isAdmin {
			writeError(w, http.StatusForbidden, "forbidden", "a tagged device cannot start an org; a person starts it, and the tailnet policy grants the device a place in it")
			return
		}
		decoded = true
	}
	if !s.OpenSignup && !s.admin(w, r) {
		return
	}
	if !isAdmin {
		if !s.signups.allow(s.client(r), signupLimit) {
			writeError(w, http.StatusTooManyRequests, "rate_limited", "too many new orgs from here; try again in an hour")
			return
		}
	}
	if !decoded && !decode(w, r, &in) {
		return
	}
	cred, err := s.store.CreateOrgWith(in.Org, in.Machine)
	if err != nil {
		storeError(w, err)
		return
	}
	s.bind(r, in.Org, in.Machine)
	s.log.Info("org created", "org", in.Org, "machine", in.Machine)
	s.record(r, in.Org, Event{Event: evOrgCreated, Actor: in.Machine, Detail: joinedByInit})
	s.record(r, in.Org, Event{Event: evMachineJoined, Actor: in.Machine, Target: in.Machine, Detail: joinedByInit})
	writeJSON(w, http.StatusCreated, agentapi.JoinResponse{Org: in.Org, Machine: in.Machine, Credential: cred})
}

func (s *Server) handleInvite(w http.ResponseWriter, r *http.Request, c caller) {
	if !machinesOnly(w, c) {
		return
	}
	s.writeInvite(w, r, c.org, c.machine)
}

// writeInvite makes an invite and answers with it and the command a new machine runs.
func (s *Server) writeInvite(w http.ResponseWriter, r *http.Request, org, by string) {
	if s.Tailnet {
		// An invite is a secret anyone can use; here the tailnet says who a machine is instead.
		writeError(w, http.StatusBadRequest, "unsupported", "machines join this server by their tailnet device, with no invite: run `"+joinCommand(s.origin(r), "")+"` on the new machine")
		return
	}
	tok, expires, err := s.store.Invite(org, by)
	if err != nil {
		storeError(w, err)
		return
	}
	s.record(r, org, Event{Event: evInviteCreated, Actor: s.store.nameOf(by), Detail: "machine"})
	writeJSON(w, http.StatusCreated, agentapi.Invite{Token: tok, Command: joinCommand(s.origin(r), tok), Expires: expires.UTC()})
}

// client names where a request came from, for rate limits, the activity log, and the approval page.
func (s *Server) client(r *http.Request) string {
	if s.ClientIP != nil {
		return s.ClientIP(r)
	}
	return r.RemoteAddr
}

// joinCommand is what a new machine runs to join: with an invite, or with none, by approval in the browser.
func joinCommand(origin, invite string) string {
	cmd := "cdrop join" + serverFlag(origin)
	if invite != "" {
		cmd += " " + invite
	}
	return cmd
}
