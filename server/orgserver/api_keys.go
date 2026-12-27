package orgserver

import (
	"cmp"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"contextdrop.dev/context-drop/server/db"
)

// A person's API key lets something they build use the API (api.go) as them, in one org. Keys are made
// only in the console, by a person signed in to it: a machine cannot make one, so neither can an agent.
// Only a hash of a key is kept, and it goes when its person leaves the org.

const apiKeySchema = `
CREATE TABLE IF NOT EXISTS api_keys (
	id TEXT PRIMARY KEY,
	hash TEXT NOT NULL UNIQUE,
	org TEXT NOT NULL,
	user_id TEXT NOT NULL,
	label TEXT NOT NULL,
	can TEXT NOT NULL DEFAULT 'read',
	approve BOOLEAN NOT NULL DEFAULT FALSE,
	created BIGINT NOT NULL,
	used BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS api_keys_person ON api_keys(org, user_id)`

const (
	apiKeyPrefix = "cdk_"
	// maxAPIKeys is how many keys one person has in an org.
	maxAPIKeys = 20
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
)

var apiCans = []string{canRead, canMessage, canStart}

// APIKey is a key as its person lists it. Key, the secret, is there only when it was just made.
type APIKey struct {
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

// CreateAPIKey makes a person's key for an org they are in.
func (s *Store) CreateAPIKey(org, userID, label, can string, approve bool) (APIKey, error) {
	k := APIKey{ID: "key_" + newID(), Label: label, Can: can, Approve: approve, Created: time.Now().UnixMilli(), Key: apiKeyPrefix + secret()}
	// Holding the org's row, so a key is never made for someone being taken out of the org.
	err := s.inOrg(org, func(tx *db.Tx) error {
		if role, _, err := roleIn(tx, org, userID); err != nil {
			return err
		} else if role == "" {
			return &refusedError{"you are not in org " + org}
		}
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM api_keys WHERE org = ? AND user_id = ?`, org, userID).Scan(&n); err != nil {
			return err
		}
		if n >= maxAPIKeys {
			return &refusedError{"you have the most keys one person can have; revoke one first"}
		}
		_, err := tx.Exec(`INSERT INTO api_keys (id, hash, org, user_id, label, can, approve, created) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			k.ID, hash(k.Key), org, userID, label, can, approve, k.Created)
		return err
	})
	return k, err
}

// APIKeys lists a person's keys in an org, newest first.
func (s *Store) APIKeys(org, userID string) ([]APIKey, error) {
	rows, err := s.db.Query(`SELECT id, label, can, approve, created, used FROM api_keys WHERE org = ? AND user_id = ? ORDER BY created DESC, id`, org, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []APIKey{}
	for rows.Next() {
		var k APIKey
		if err := rows.Scan(&k.ID, &k.Label, &k.Can, &k.Approve, &k.Created, &k.Used); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// RevokeAPIKey ends one of a person's keys, which stops working at once.
func (s *Store) RevokeAPIKey(org, userID, id string) error {
	_, err := s.db.Exec(`DELETE FROM api_keys WHERE org = ? AND user_id = ? AND id = ?`, org, userID, id)
	return err
}

// apiCaller is whose key made an API call, for which org, and what the key can do. name is the person's.
type apiCaller struct {
	key, org, user, name, can string
	approve                   bool
}

// apiKey says whose a key is, while they are in its org; ok is false for a key that does not work.
func (s *Store) apiKey(key string) (c apiCaller, ok bool, err error) {
	if !strings.HasPrefix(key, apiKeyPrefix) {
		return c, false, nil
	}
	var used int64
	err = s.db.QueryRow(`SELECT k.id, k.org, k.user_id, u.name, k.can, k.approve, k.used FROM api_keys k
		JOIN org_members m ON m.org = k.org AND m.user_id = k.user_id
		JOIN users u ON u.id = k.user_id WHERE k.hash = ?`, hash(key)).Scan(&c.key, &c.org, &c.user, &c.name, &c.can, &c.approve, &used)
	if db.NoRows(err) {
		return apiCaller{}, false, nil
	}
	if err != nil {
		return apiCaller{}, false, err
	}
	if at := time.Now(); at.Sub(time.UnixMilli(used)) > apiKeyUsedEvery {
		// When it was last used is for its person to read: failing to note it does not refuse the call.
		_, _ = s.db.Exec(`UPDATE api_keys SET used = ? WHERE id = ?`, at.UnixMilli(), c.key)
	}
	return c, true, nil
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

func (s *Server) handleWebAPIKeys(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	keys, err := s.store.APIKeys(org, c.user.ID)
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": keys, "url": cmp.Or(s.PublicURL, s.consoleOrigin(r))})
}

func (s *Server) handleWebMakeAPIKey(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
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
	label := strings.TrimSpace(in.Label)
	if label == "" || utf8.RuneCountInString(label) > 64 || strings.ContainsAny(label, "\r\n\t") {
		writeError(w, http.StatusBadRequest, "bad_request", "a key's name is 1 to 64 characters, on one line")
		return
	}
	if in.Can == "" {
		in.Can = canRead
	}
	if !slices.Contains(apiCans, in.Can) {
		writeError(w, http.StatusBadRequest, "bad_request", "what a key can do is one of "+strings.Join(apiCans, ", "))
		return
	}
	k, err := s.store.CreateAPIKey(org, c.user.ID, label, in.Can, in.Approve)
	if err != nil {
		storeError(w, err)
		return
	}
	can := in.Can
	if in.Approve {
		can += " and approve"
	}
	s.record(r, org, Event{Event: evChanged, Actor: c.user.Name, Target: "their API key " + label, Detail: "made, can " + can})
	writeJSON(w, http.StatusCreated, k)
}

func (s *Server) handleWebRevokeAPIKey(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	if err := s.store.RevokeAPIKey(org, c.user.ID, r.PathValue("id")); err != nil {
		storeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
