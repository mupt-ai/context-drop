package modsserver

import (
	"context"
	"encoding/json"
	"sort"
	"time"

	"contextdrop.dev/context-drop/mods"
	"contextdrop.dev/context-drop/services/server/db"
)

// Store keeps mods, their version history, call counts, and key-value data in the mods service's
// own database.
type Store struct {
	db *db.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS mods (
	org TEXT NOT NULL,
	name TEXT NOT NULL,
	meta TEXT NOT NULL,
	source TEXT NOT NULL,
	author TEXT NOT NULL,
	deployed TEXT NOT NULL,
	PRIMARY KEY (org, name)
);
CREATE TABLE IF NOT EXISTS mod_kv (
	org TEXT NOT NULL,
	mod TEXT NOT NULL,
	key TEXT NOT NULL,
	value TEXT NOT NULL,
	expires_at BIGINT NOT NULL DEFAULT 0,
	PRIMARY KEY (org, mod, key)
);
CREATE TABLE IF NOT EXISTS mod_kv_size (
	org TEXT NOT NULL,
	mod TEXT NOT NULL,
	bytes BIGINT NOT NULL,
	PRIMARY KEY (org, mod)
);
CREATE TABLE IF NOT EXISTS mod_versions (
	org TEXT NOT NULL,
	mod TEXT NOT NULL,
	deployed TEXT NOT NULL,
	author TEXT NOT NULL,
	source TEXT NOT NULL,
	PRIMARY KEY (org, mod, deployed)
);
CREATE TABLE IF NOT EXISTS mod_calls (
	org TEXT NOT NULL,
	mod TEXT NOT NULL,
	calls BIGINT NOT NULL,
	failed BIGINT NOT NULL,
	last TEXT NOT NULL,
	PRIMARY KEY (org, mod)
);
CREATE INDEX IF NOT EXISTS mod_kv_expires ON mod_kv (expires_at) WHERE expires_at > 0`

// OpenStore initializes the mods tables in d.
func OpenStore(d *db.DB) (*Store, error) {
	s := &Store{db: d}
	err := d.Migrate(schema + `;
		CREATE INDEX IF NOT EXISTS mod_kv_order ON mod_kv (org, mod, ` + s.orderedKey() + `)`)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// orderedKey is the key column compared byte by byte, as SQLite does unasked: a Postgres database's own
// order is its locale's, where "a/2" and "a-1" need not sort by prefix.
func (s *Store) orderedKey() string {
	if s.db.PG {
		return `key COLLATE "C"`
	}
	return "key"
}

func scanMod(meta, author, deployed string) (*mods.Mod, error) {
	var m mods.Mod
	if err := json.Unmarshal([]byte(meta), &m.Meta); err != nil {
		return nil, err
	}
	m.Author = author
	m.Deployed, _ = time.Parse(time.RFC3339Nano, deployed)
	return &m, nil
}

// Get returns a mod and its source.
func (s *Store) Get(org, name string) (*mods.Mod, string, error) {
	var meta, src, author, deployed string
	err := s.db.QueryRow(`SELECT meta, source, author, deployed FROM mods WHERE org = ? AND name = ?`, org, name).Scan(&meta, &src, &author, &deployed)
	if db.NoRows(err) {
		return nil, "", mods.ErrNotFound
	}
	if err != nil {
		return nil, "", err
	}
	m, err := scanMod(meta, author, deployed)
	return m, src, err
}

// List returns every mod in the org, by name.
func (s *Store) List(org string) ([]*mods.Mod, error) {
	rows, err := s.db.Query(`SELECT meta, author, deployed FROM mods WHERE org = ? ORDER BY name`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*mods.Mod
	for rows.Next() {
		var meta, author, deployed string
		if err := rows.Scan(&meta, &author, &deployed); err != nil {
			return nil, err
		}
		if m, err := scanMod(meta, author, deployed); err == nil {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, rows.Err()
}

// stamp writes a time so that text order is time order: RFC 3339 with all nine digits of the second.
const stamp = "2006-01-02T15:04:05.000000000Z07:00"

// Put stores a mod, replacing any earlier one of the same name. Its key-value data is kept.
func (s *Store) Put(org string, meta mods.Meta, source, author string) (mods.Mod, error) {
	return s.put(org, meta, source, author, nil)
}

func (s *Store) put(org string, meta mods.Meta, source, author string, version *time.Time) (mods.Mod, error) {
	raw, err := json.Marshal(meta)
	if err != nil {
		return mods.Mod{}, err
	}
	m := mods.Mod{Meta: meta, Author: author}
	err = s.db.InTx(context.Background(), func(tx *db.Tx) error {
		// Serialize the review check with all replacements and deletes, including
		// first inserts where there is no row to lock.
		if err := s.lockOrg(tx, org); err != nil {
			return err
		}
		var current, prior string
		err := tx.QueryRow("SELECT deployed, meta FROM mods WHERE org = ? AND name = ?", org, meta.Name).Scan(&current, &prior)
		if err != nil && !db.NoRows(err) {
			return err
		}
		if version == nil {
			// During a rolling update an old org server may still send a legacy
			// write. It must never install or replace a reviewed plugin.
			var old mods.Meta
			if current != "" {
				if err := json.Unmarshal([]byte(prior), &old); err != nil {
					return err
				}
			}
			if old.Plugin || old.Panel != nil || meta.Plugin || meta.Panel != nil {
				return mods.Errorf("conflict", "plugin deployment requires version review")
			}
		} else {
			expected := ""
			if !version.IsZero() {
				expected = version.UTC().Format(stamp)
			}
			if current != expected {
				return mods.Errorf("conflict", "deployment changed; review again")
			}
		}
		m.Deployed = time.Now().UTC()
		if current != "" {
			prev, err := time.Parse(stamp, current)
			if err != nil {
				return err
			}
			if !m.Deployed.After(prev) {
				m.Deployed = prev.Add(time.Nanosecond)
			}
		}
		at := m.Deployed.Format(stamp)
		if _, err := tx.Exec(`INSERT INTO mod_versions SELECT org, name, deployed, author, source FROM mods WHERE org = ? AND name = ?
			ON CONFLICT (org, mod, deployed) DO NOTHING`, org, meta.Name); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO mod_versions VALUES (?, ?, ?, ?, ?) ON CONFLICT (org, mod, deployed) DO UPDATE
			SET author = excluded.author, source = excluded.source`, org, meta.Name, at, author, source); err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO mods VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (org, name) DO UPDATE
			SET meta = excluded.meta, source = excluded.source, author = excluded.author, deployed = excluded.deployed
			WHERE excluded.deployed >= mods.deployed`, org, meta.Name, string(raw), source, author, at)
		return err
	})
	return m, err
}

// Delete removes a mod and what it stored.
func (s *Store) Delete(org, name string) error {
	return s.db.InTx(context.Background(), func(tx *db.Tx) error {
		if err := s.lockOrg(tx, org); err != nil { // writes that are under way finish first
			return err
		}
		res, err := tx.Exec(`DELETE FROM mods WHERE org = ? AND name = ?`, org, name)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return mods.ErrNotFound
		}
		for _, table := range []string{"mod_kv", "mod_kv_size", "mod_calls", "mod_versions"} {
			if _, err := tx.Exec(`DELETE FROM `+table+` WHERE org = ? AND mod = ?`, org, name); err != nil {
				return err
			}
		}
		return nil
	})
}

// Versions returns a mod's earlier and current sources, newest first.
func (s *Store) Versions(org, name string, limit int) ([]mods.Version, error) {
	rows, err := s.db.Query(`SELECT deployed, author, source FROM mod_versions WHERE org = ? AND mod = ? ORDER BY deployed DESC LIMIT ?`, org, name, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []mods.Version{}
	for rows.Next() {
		var v mods.Version
		var at string
		if err := rows.Scan(&at, &v.Author, &v.Source); err != nil {
			return nil, err
		}
		v.Deployed, _ = time.Parse(time.RFC3339Nano, at)
		out = append(out, v)
	}
	return out, rows.Err()
}

// Count records one call of a mod.
func (s *Store) Count(org, name string, failed bool) error {
	f := 0
	if failed {
		f = 1
	}
	_, err := s.db.Exec(`INSERT INTO mod_calls VALUES (?, ?, 1, ?, ?) ON CONFLICT (org, mod) DO UPDATE
		SET calls = mod_calls.calls + 1, failed = mod_calls.failed + excluded.failed, last = excluded.last`,
		org, name, f, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

// Usage returns how often each of the org's mods has been called, by name.
func (s *Store) Usage(org string) (map[string]mods.Usage, error) {
	rows, err := s.db.Query(`SELECT mod, calls, failed, last FROM mod_calls WHERE org = ?`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]mods.Usage{}
	for rows.Next() {
		var name, last string
		var u mods.Usage
		if err := rows.Scan(&name, &u.Calls, &u.Failed, &last); err != nil {
			return nil, err
		}
		u.LastCalled, _ = time.Parse(time.RFC3339Nano, last)
		out[name] = u
	}
	return out, rows.Err()
}

// DeleteOrg removes every mod an org has, and their key-value data, versions, and call counts.
// It is idempotent: deleting an org with no mods succeeds.
func (s *Store) DeleteOrg(ctx context.Context, org string) error {
	return s.db.InTx(ctx, func(tx *db.Tx) error {
		if err := s.lockOrg(tx, org); err != nil { // writes that are under way finish first
			return err
		}
		for _, table := range []string{"mods", "mod_kv", "mod_kv_size", "mod_calls", "mod_versions"} {
			if _, err := tx.Exec(`DELETE FROM `+table+` WHERE org = ?`, org); err != nil {
				return err
			}
		}
		return nil
	})
}
