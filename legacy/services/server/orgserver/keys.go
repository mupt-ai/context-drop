package orgserver

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/services/server/db"
)

// An API key lets something a person builds use the API (api.go), in one org. It is made only in the console, by
// whoever is signed in to it: a machine's credential makes none, so neither can an agent. Only a hash of it is kept.
//
// A person's key acts as them. A key to one hire is an app's instead: it speaks for nobody, messages that hire and
// reads its answers, and does nothing else. Whoever may change the hire makes and revokes those. Both kinds go when
// whoever made them leaves the org, and a hire's when it is removed, with what its apps were told.

const keySchema = `
CREATE TABLE IF NOT EXISTS keys (
	id TEXT PRIMARY KEY,
	hash TEXT NOT NULL UNIQUE,
	org TEXT NOT NULL,
	user_id TEXT NOT NULL,
	label TEXT NOT NULL,
	can TEXT NOT NULL,
	approve BOOLEAN NOT NULL,
	only_hire TEXT NOT NULL,
	created BIGINT NOT NULL,
	used BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS keys_person ON keys(org, user_id);
CREATE INDEX IF NOT EXISTS keys_only ON keys(org, only_hire)`

const (
	// keyPrefix starts every key's ID, and apiKeyPrefix every key.
	keyPrefix    = "key_"
	apiKeyPrefix = "cdk_"
	// maxKeys is how many keys one person has in an org, and how many there are to one hire.
	maxKeys = 20
	// apiKeyUsedEvery is how stale a key's last use may be, so a busy key is not a write for each call.
	apiKeyUsedEvery = time.Minute
	// apiRate is how many calls a key makes a minute, on each server.
	apiRate = 600
)

// What a key can do. Each one includes those before it.
const (
	canRead    = "read"
	canMessage = "message"
	canStart   = "start"
	// canManage changes the org, as only its owners do: a key has it while its person is one.
	canManage = "manage"
)

var apiCans = []string{canRead, canMessage, canStart, canManage}

// Key is a key as it is listed. Key, the secret, is there only when it was just made.
type Key struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Can   string `json:"can"`
	// Approve is whether it answers agents' permission prompts, which no level of Can includes.
	Approve bool `json:"approve"`
	// Created and Used are Unix milliseconds; Used is 0 for a key nothing has used.
	Created int64  `json:"created"`
	Used    int64  `json:"used"`
	Key     string `json:"key,omitempty"`
}

// keyring is one set of keys: a person's own, or, when only is a hire's full ID, the ones to that hire, whoever made
// them. That is the hire's own ID, so one made again under its name has none of its keys.
type keyring struct{ org, userID, only string }

// holds is the condition that picks the ring's keys.
func (k keyring) holds() (cond string, args []any) {
	if k.only != "" {
		return `org = ? AND only_hire = ?`, []any{k.org, k.only}
	}
	return `org = ? AND only_hire = '' AND user_id = ?`, []any{k.org, k.userID}
}

// CreateKey makes a key in a ring, by ring.userID, who is empty for a machine's session on a server without sign-in.
func (s *Store) CreateKey(ring keyring, label, can string, approve bool) (Key, error) {
	k := Key{ID: keyPrefix + newID(), Label: label, Can: can, Approve: approve, Created: time.Now().UnixMilli(), Key: apiKeyPrefix + secret()}
	// Holding the org's row, so a key is never made for someone being taken out of the org.
	err := s.inOrg(ring.org, func(tx *db.Tx) error {
		if ring.userID != "" {
			var role string
			if err := tx.QueryRow(`SELECT role FROM org_members WHERE org = ? AND user_id = ?`, ring.org, ring.userID).Scan(&role); db.NoRows(err) {
				return &refusedError{"you are not in org " + ring.org}
			} else if err != nil {
				return err
			} else if can == canManage && role != roleOwner {
				return agentapi.Errorf("forbidden", "only an owner of %s makes a key that manages it", ring.org)
			}
		}
		var n int
		cond, args := ring.holds()
		if err := tx.QueryRow(`SELECT count(*) FROM keys WHERE `+cond, args...).Scan(&n); err != nil {
			return err
		}
		if n >= maxKeys {
			return &refusedError{"there are " + strconv.Itoa(maxKeys) + " keys already, the most there can be; revoke one first"}
		}
		_, err := tx.Exec(`INSERT INTO keys (id, hash, org, user_id, label, can, approve, only_hire, created) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			k.ID, hash(k.Key), ring.org, ring.userID, label, can, approve, ring.only, k.Created)
		return err
	})
	return k, err
}

// Keys lists a ring's keys, newest first.
func (s *Store) Keys(ring keyring) ([]Key, error) {
	cond, args := ring.holds()
	rows, err := s.db.Query(`SELECT id, label, can, approve, created, used FROM keys WHERE `+cond+` ORDER BY created DESC, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Key{}
	for rows.Next() {
		var k Key
		if err := rows.Scan(&k.ID, &k.Label, &k.Can, &k.Approve, &k.Created, &k.Used); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// RevokeKey ends one of a ring's keys, which stops working at once.
func (s *Store) RevokeKey(ring keyring, id string) error {
	return s.inOrg(ring.org, func(tx *db.Tx) error {
		cond, args := ring.holds()
		n, err := revokeKeys(tx, cond+` AND id = ?`, append(args, id)...)
		if err == nil && n == 0 {
			return fmt.Errorf("key %w", ErrNotFound)
		}
		return err
	})
}

// revokeKeys ends the keys that cond picks, and returns how many. What apps were told with theirs, which nobody else
// reads, goes with them. The keys go first: an answer being kept meanwhile has its key locked (held.Answer), so it is
// deleted too, or finds no key.
func revokeKeys(tx *db.Tx, cond string, args ...any) (n int, err error) {
	rows, err := tx.Query(`DELETE FROM keys WHERE `+cond+` RETURNING org, id, only_hire`, args...)
	if err != nil {
		return 0, err
	}
	var apps [][2]string
	for rows.Next() {
		var org, id, only string
		if err := rows.Scan(&org, &id, &only); err != nil {
			rows.Close()
			return 0, err
		}
		if n++; only != "" {
			apps = append(apps, [2]string{org, id})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, app := range apps {
		for _, q := range []string{`DELETE FROM message_receipts WHERE message IN (SELECT id FROM messages WHERE org = ? AND ? IN (sender, recipient))`,
			`DELETE FROM messages WHERE org = ? AND ? IN (sender, recipient)`} {
			if _, err := tx.Exec(q, app[0], app[1]); err != nil {
				return 0, err
			}
		}
	}
	return n, nil
}

// apiCaller is whose key made an API call, for which org, and what the key can do.
type apiCaller struct {
	key, label, org, can string
	// user is the person it is, and name what they are called. An app's key is nobody, and has only, the full ID of the
	// one hire it reaches.
	user, name, only string
	approve          bool
}

// may reports whether a key can do need: each level includes those before it.
func (c apiCaller) may(need string) bool {
	return slices.Index(apiCans, c.can) >= slices.Index(apiCans, need)
}

// reader is whose messages the key reads: its person's, or an app's own.
func (c apiCaller) reader() string {
	if c.only != "" {
		return c.key
	}
	return c.user
}

// apiKey says who a key is, while whoever made it is in its org; ok is false for a key that does not work.
func (s *Store) apiKey(key string) (c apiCaller, ok bool, err error) {
	if !strings.HasPrefix(key, apiKeyPrefix) {
		return c, false, nil
	}
	var used int64
	var role string
	err = s.db.QueryRow(`SELECT k.id, k.label, k.org, k.user_id, COALESCE(u.name, ''), k.can, k.approve, k.only_hire, k.used, COALESCE(m.role, '') FROM keys k
		LEFT JOIN org_members m ON m.org = k.org AND m.user_id = k.user_id
		LEFT JOIN users u ON u.id = k.user_id WHERE k.hash = ?`, hash(key)).Scan(&c.key, &c.label, &c.org, &c.user, &c.name, &c.can, &c.approve, &c.only, &used, &role)
	if db.NoRows(err) || err == nil && c.user != "" && role == "" {
		return apiCaller{}, false, nil
	}
	if err != nil {
		return apiCaller{}, false, err
	}
	if c.only != "" {
		c.user, c.name = "", ""
	}
	if c.can == canManage && role != roleOwner {
		c.can = canStart
	}
	if at := time.Now(); at.Sub(time.UnixMilli(used)) > apiKeyUsedEvery {
		// When it was last used is only to be read: failing to note it does not refuse the call.
		_, _ = s.db.Exec(`UPDATE keys SET used = ? WHERE id = ?`, at.UnixMilli(), c.key)
	}
	return c, true, nil
}

// speaksSince is since when userID has been in the org, as one uninterrupted membership, and, when keyID is given,
// has had that key, which may message. With no userID it is since when an app has had its key to a hire. It is empty
// when they are not, or have not. lock, a transaction's ForUpdate, keeps it so until the transaction ends.
func speaksSince(q querier, org, userID, keyID, lock string) (since string, err error) {
	if keyID != "" || userID == "" {
		var owner, only string
		var created int64
		err = q.QueryRow(`SELECT user_id, only_hire, created FROM keys WHERE org = ? AND id = ? AND can <> ?`+lock, org, keyID, canRead).Scan(&owner, &only, &created)
		switch {
		case db.NoRows(err):
			return "", nil
		case err != nil:
			return "", err
		case only != "" && userID == "":
			return strconv.FormatInt(created, 10), nil
		case only != "" || userID == "" || owner != userID:
			return "", nil
		}
	}
	err = q.QueryRow(`SELECT added_at FROM org_members WHERE org = ? AND user_id = ?`+lock, org, userID).Scan(&since)
	if db.NoRows(err) {
		return "", nil
	}
	return since, err
}

// apiRates counts each key's calls in the current minute.
type apiRates struct {
	mu     sync.Mutex
	minute time.Time
	calls  map[string]int
}

// allow counts one more call for a key; when that is too many it says how long until the next minute.
func (r *apiRates) allow(key string, now time.Time) (wait time.Duration, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m := now.Truncate(time.Minute); !m.Equal(r.minute) {
		r.minute, r.calls = m, map[string]int{}
	}
	r.calls[key]++
	return r.minute.Add(time.Minute).Sub(now), r.calls[key] <= apiRate
}

// webKeys is the keys a console call is about: the person's own, or with ?hire=NAME the ones to that hire, for
// whoever may change it. When the caller may not have them, it has answered.
func (s *Server) webKeys(w http.ResponseWriter, r *http.Request, c webCaller) (ring keyring, by string, ok bool) {
	org, role, ok := s.webOrg(w, r, c)
	if !ok {
		return ring, "", false
	}
	ring, by = keyring{org: org}, c.machine
	if c.user != nil {
		ring.userID, by = c.user.ID, c.user.Name
	}
	name := r.URL.Query().Get("hire")
	if c.user == nil && (name == "" || s.accounts()) {
		writeError(w, http.StatusForbidden, "forbidden", "this needs a person signed in, not a machine's session")
		return ring, "", false
	}
	if name == "" {
		return ring, by, true
	}
	hire, perr := s.hireNamed(org, name)
	if perr == nil && hire == "" {
		perr = agentapi.Errorf("not_found", "no hire in %s is called %s", org, name)
	}
	if perr != nil {
		fail(w, perr)
		return ring, "", false
	}
	if err := s.keeper().KeyTo(sdk.WebCaller{Org: org, UserID: ring.userID, Machine: c.machine, Owner: role == roleOwner}, hire); err != nil {
		storeError(w, err)
		return ring, "", false
	}
	ring.only = hire
	return ring, by, true
}

func (s *Server) handleWebKeys(w http.ResponseWriter, r *http.Request, c webCaller) {
	ring, _, ok := s.webKeys(w, r, c)
	if !ok {
		return
	}
	keys, err := s.store.Keys(ring)
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": keys, "url": cmp.Or(s.PublicURL, s.consoleOrigin(r))})
}

// handleWebMakeKey makes a key, and answers with it: the one time its secret is shown. One to a hire messages it, and
// can be made to do no more.
func (s *Server) handleWebMakeKey(w http.ResponseWriter, r *http.Request, c webCaller) {
	ring, by, ok := s.webKeys(w, r, c)
	if !ok {
		return
	}
	var in struct {
		Label   string `json:"label"`
		Can     string `json:"can"`
		Approve bool   `json:"approve"`
	}
	if !decode(w, r, &in) {
		return
	}
	label, whose, usual := strings.TrimSpace(in.Label), "their API key ", canRead
	if ring.only != "" {
		whose, usual = "an API key to the hire "+r.URL.Query().Get("hire")+", ", canMessage
	}
	in.Can = cmp.Or(in.Can, usual)
	switch {
	case label == "" || utf8.RuneCountInString(label) > 64 || strings.ContainsAny(label, "\r\n\t"):
		writeError(w, http.StatusBadRequest, "bad_request", "a key's name is 1 to 64 characters, on one line")
		return
	case !slices.Contains(apiCans, in.Can):
		writeError(w, http.StatusBadRequest, "bad_request", "what a key can do is one of "+strings.Join(apiCans, ", "))
		return
	case ring.only != "" && (in.Can != canMessage || in.Approve):
		writeError(w, http.StatusBadRequest, "bad_request", "a key to a hire messages that hire, and does nothing else")
		return
	}
	k, err := s.store.CreateKey(ring, label, in.Can, in.Approve)
	if err != nil {
		storeError(w, err)
		return
	}
	can := in.Can
	if in.Approve {
		can += " and approve"
	}
	s.record(r, ring.org, Event{Event: evChanged, Actor: by, Target: whose + label, Detail: "made, can " + can})
	writeJSON(w, http.StatusCreated, k)
}

func (s *Server) handleWebRevokeKey(w http.ResponseWriter, r *http.Request, c webCaller) {
	ring, by, ok := s.webKeys(w, r, c)
	if !ok {
		return
	}
	if err := s.store.RevokeKey(ring, r.PathValue("id")); err != nil {
		storeError(w, err)
		return
	}
	whose := "their API key"
	if ring.only != "" {
		whose = "an API key to the hire " + r.URL.Query().Get("hire")
		s.keeper().KeyRevoked(ring.org, ring.only)
	}
	s.record(r, ring.org, Event{Event: evChanged, Actor: by, Target: whose, Detail: "revoked"})
	w.WriteHeader(http.StatusNoContent)
}
