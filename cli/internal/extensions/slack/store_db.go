package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/extensions"
)

// KeyClaim records a unique key claimed by an org (a Slack team_id under "slack", or a bot app_id
// under "slack-app").
type KeyClaim struct {
	Namespace string `json:"namespace"`
	Key       string `json:"key"`
	Org       string `json:"org"`
}

// OnceRecord records a Slack event_id processed at unix timestamp At (milliseconds).
type OnceRecord struct {
	ID string `json:"id"`
	At int64  `json:"at"`
}

// Store is Slack's persistence boundary: per-org state, key claims, and event deduplication.
// Standalone Slack uses DBStore (its own SQLite or Postgres database); in-process Slack can use
// either DBStore or hostStore (delegating to extensions.Host).
type Store interface {
	Each(fn func(org string, data json.RawMessage) error) error
	Get(org string, v any) (bool, error)
	GetRaw(org string) (json.RawMessage, bool, error)
	SaveRaw(org string, data json.RawMessage) error
	DeleteOrg(org string) error
	Update(ctx context.Context, org string, v any, fn func() error) error
	Claim(namespace, key, org string) error
	Release(namespace, key, org string) error
	Owner(namespace, key string) (string, bool, error)
	KeysForOrg(org string) ([]KeyClaim, error)
	Once(id string) bool
	RecordOnce(id string, at int64) error
	RecentOnce(since int64) ([]OnceRecord, error)
}

const slackDBSchema = `
CREATE TABLE IF NOT EXISTS slack_state (
	org TEXT PRIMARY KEY,
	data TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS slack_keys (
	namespace TEXT NOT NULL,
	key TEXT NOT NULL,
	org TEXT NOT NULL,
	PRIMARY KEY (namespace, key)
);
CREATE INDEX IF NOT EXISTS slack_keys_org ON slack_keys(org);
CREATE TABLE IF NOT EXISTS slack_once (
	id TEXT PRIMARY KEY,
	at BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS slack_once_at ON slack_once(at)`

// DBStore is a standalone SQLite/Postgres store owned by the Slack extension.
type DBStore struct {
	db    *db.DB
	owned bool
	mu    sync.Mutex
}

var _ Store = (*DBStore)(nil)

// OpenDBStore opens (and migrates) Slack's own SQLite or Postgres database at addr.
func OpenDBStore(addr string) (*DBStore, error) {
	d, err := db.Open(addr)
	if err != nil {
		return nil, err
	}
	s, err := NewDBStore(d)
	if err != nil {
		_ = d.Close()
		return nil, err
	}
	s.owned = true
	return s, nil
}

// NewDBStore initializes Slack's tables inside an existing *db.DB.
func NewDBStore(d *db.DB) (*DBStore, error) {
	if d == nil {
		return nil, errors.New("nil db")
	}
	if err := d.Migrate(slackDBSchema); err != nil {
		return nil, fmt.Errorf("migrate slack tables: %w", err)
	}
	return &DBStore{db: d}, nil
}

// DB returns the underlying database handle.
func (s *DBStore) DB() *db.DB { return s.db }

// Close closes the database if opened by OpenDBStore.
func (s *DBStore) Close() error {
	if s.owned && s.db != nil {
		return s.db.Close()
	}
	return nil
}

func (s *DBStore) Each(fn func(org string, data json.RawMessage) error) error {
	rows, err := s.db.Query(`SELECT org, data FROM slack_state ORDER BY org`)
	if err != nil {
		return err
	}
	type row struct{ org, data string }
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.org, &r.data); err != nil {
			rows.Close()
			return err
		}
		all = append(all, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range all {
		if err := fn(r.org, json.RawMessage(r.data)); err != nil {
			return err
		}
	}
	return nil
}

func (s *DBStore) Get(org string, v any) (bool, error) {
	raw, ok, err := s.GetRaw(org)
	if err != nil || !ok {
		return ok, err
	}
	return true, json.Unmarshal(raw, v)
}

func (s *DBStore) GetRaw(org string) (json.RawMessage, bool, error) {
	var data string
	err := s.db.QueryRow(`SELECT data FROM slack_state WHERE org = ?`, org).Scan(&data)
	if db.NoRows(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return json.RawMessage(data), true, nil
}

func (s *DBStore) SaveRaw(org string, data json.RawMessage) error {
	if len(data) == 0 {
		data = json.RawMessage("{}")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO slack_state (org, data) VALUES (?, ?) ON CONFLICT (org) DO UPDATE SET data = excluded.data`, org, string(data))
	return err
}

func (s *DBStore) DeleteOrg(org string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.InTx(context.Background(), func(tx *db.Tx) error {
		if _, err := tx.Exec(`DELETE FROM slack_state WHERE org = ?`, org); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM slack_keys WHERE org = ?`, org); err != nil {
			return err
		}
		return nil
	})
}

func (s *DBStore) Update(ctx context.Context, org string, v any, fn func() error) error {
	return s.db.InTx(ctx, func(tx *db.Tx) error {
		if _, err := tx.Exec(`INSERT INTO slack_state (org, data) VALUES (?, '{}') ON CONFLICT (org) DO NOTHING`, org); err != nil {
			return err
		}
		var data string
		if err := tx.QueryRow(`SELECT data FROM slack_state WHERE org = ?`+tx.ForUpdate(), org).Scan(&data); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(data), v); err != nil {
			return err
		}
		if err := fn(); err != nil {
			return err
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE slack_state SET data = ? WHERE org = ?`, string(raw), org)
		return err
	})
}

func (s *DBStore) Claim(namespace, key, org string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(`INSERT INTO slack_keys (namespace, key, org) VALUES (?, ?, ?) ON CONFLICT (namespace, key) DO NOTHING`, namespace, key, org); err != nil {
		return err
	}
	owner, _, err := s.Owner(namespace, key)
	if err != nil {
		return err
	}
	if owner != org {
		return extensions.ErrTaken
	}
	return nil
}

func (s *DBStore) Release(namespace, key, org string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM slack_keys WHERE namespace = ? AND key = ? AND org = ?`, namespace, key, org)
	return err
}

func (s *DBStore) Owner(namespace, key string) (string, bool, error) {
	var org string
	err := s.db.QueryRow(`SELECT org FROM slack_keys WHERE namespace = ? AND key = ?`, namespace, key).Scan(&org)
	if db.NoRows(err) {
		return "", false, nil
	}
	return org, err == nil, err
}

func (s *DBStore) KeysForOrg(org string) ([]KeyClaim, error) {
	rows, err := s.db.Query(`SELECT namespace, key, org FROM slack_keys WHERE org = ? ORDER BY namespace, key`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []KeyClaim
	for rows.Next() {
		var c KeyClaim
		if err := rows.Scan(&c.Namespace, &c.Key, &c.Org); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *DBStore) Once(id string) bool {
	if id == "" {
		return true
	}
	res, err := s.db.Exec(`INSERT INTO slack_once (id, at) VALUES (?, ?) ON CONFLICT (id) DO NOTHING`, id, time.Now().UnixMilli())
	if err != nil {
		return true
	}
	n, _ := res.RowsAffected()
	return n == 1
}

func (s *DBStore) RecordOnce(id string, at int64) error {
	if id == "" {
		return nil
	}
	if at <= 0 {
		at = time.Now().UnixMilli()
	}
	_, err := s.db.Exec(`INSERT INTO slack_once (id, at) VALUES (?, ?) ON CONFLICT (id) DO NOTHING`, id, at)
	return err
}

func (s *DBStore) RecentOnce(since int64) ([]OnceRecord, error) {
	rows, err := s.db.Query(`SELECT id, at FROM slack_once WHERE at >= ? ORDER BY at`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OnceRecord
	for rows.Next() {
		var r OnceRecord
		if err := rows.Scan(&r.ID, &r.At); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PruneOnce deletes event deduplication entries older than before (unix ms).
func (s *DBStore) PruneOnce(before int64) error {
	_, err := s.db.Exec(`DELETE FROM slack_once WHERE at < ?`, before)
	return err
}

// hostStore adapts extensions.Host's state methods to Store for legacy/in-process mode.
type hostStore struct {
	h extensions.Host
}

var _ Store = hostStore{}

func (s hostStore) Each(fn func(org string, data json.RawMessage) error) error {
	return s.h.Each(Name, fn)
}

func (s hostStore) Get(org string, v any) (bool, error) {
	return s.h.Get(Name, org, v)
}

func (s hostStore) GetRaw(org string) (json.RawMessage, bool, error) {
	var raw json.RawMessage
	ok, err := s.h.Get(Name, org, &raw)
	return raw, ok, err
}

func (s hostStore) SaveRaw(org string, data json.RawMessage) error {
	var dst json.RawMessage
	return s.h.Update(context.Background(), Name, org, &dst, func() error {
		dst = data
		return nil
	})
}

func (s hostStore) DeleteOrg(org string) error {
	var st state
	return s.h.Update(context.Background(), Name, org, &st, func() error {
		st = state{}
		return nil
	})
}

func (s hostStore) Update(ctx context.Context, org string, v any, fn func() error) error {
	return s.h.Update(ctx, Name, org, v, fn)
}

func (s hostStore) Claim(namespace, key, org string) error {
	return s.h.Claim(namespace, key, org)
}

func (s hostStore) Release(namespace, key, org string) error {
	return s.h.Release(namespace, key, org)
}

func (s hostStore) Owner(namespace, key string) (string, bool, error) {
	return s.h.Owner(namespace, key)
}

func (s hostStore) KeysForOrg(org string) ([]KeyClaim, error) {
	var st state
	ok, err := s.Get(org, &st)
	if err != nil || !ok {
		return nil, err
	}
	var out []KeyClaim
	for _, i := range st.Installs {
		if i.TeamID != "" {
			out = append(out, KeyClaim{Namespace: Name, Key: i.TeamID, Org: org})
		}
	}
	for _, b := range st.Bots {
		if b.AppID != "" {
			out = append(out, KeyClaim{Namespace: appKey, Key: b.AppID, Org: org})
		}
	}
	return out, nil
}

func (s hostStore) Once(id string) bool {
	return s.h.Once(Name, id)
}

func (s hostStore) RecordOnce(id string, _ int64) error {
	_ = s.h.Once(Name, id)
	return nil
}

func (s hostStore) RecentOnce(_ int64) ([]OnceRecord, error) {
	return nil, nil
}
