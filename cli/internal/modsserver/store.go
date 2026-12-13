package modsserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/mods"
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
	PRIMARY KEY (org, mod, key)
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
CREATE TABLE IF NOT EXISTS mod_migrations (
	name TEXT PRIMARY KEY,
	done_at TEXT NOT NULL
)`

// OpenStore initializes the mods tables in d.
func OpenStore(d *db.DB) (*Store, error) {
	if err := d.Migrate(schema); err != nil {
		return nil, err
	}
	return &Store{db: d}, nil
}

// DB returns the underlying database handle.
func (s *Store) DB() *db.DB { return s.db }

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
	raw, err := json.Marshal(meta)
	if err != nil {
		return mods.Mod{}, err
	}
	m := mods.Mod{Meta: meta, Author: author, Deployed: time.Now().UTC()}
	at := m.Deployed.Format(stamp)
	err = s.db.InTx(context.Background(), func(tx *db.Tx) error {
		if _, err := tx.Exec(`INSERT INTO mod_versions SELECT org, name, deployed, author, source FROM mods WHERE org = ? AND name = ?
			ON CONFLICT (org, mod, deployed) DO NOTHING`, org, meta.Name); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO mod_versions VALUES (?, ?, ?, ?, ?) ON CONFLICT (org, mod, deployed) DO UPDATE
			SET author = excluded.author, source = excluded.source`, org, meta.Name, at, author, source); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO mods VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (org, name) DO UPDATE
			SET meta = excluded.meta, source = excluded.source, author = excluded.author, deployed = excluded.deployed
			WHERE excluded.deployed >= mods.deployed`, org, meta.Name, string(raw), source, author, at)
		return err
	})
	return m, err
}

// Delete removes a mod and what it stored.
func (s *Store) Delete(org, name string) error {
	res, err := s.db.Exec(`DELETE FROM mods WHERE org = ? AND name = ?`, org, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return mods.ErrNotFound
	}
	for _, table := range []string{"mod_kv", "mod_calls", "mod_versions"} {
		if _, err := s.db.Exec(`DELETE FROM `+table+` WHERE org = ? AND mod = ?`, org, name); err != nil {
			return err
		}
	}
	return nil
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

// kvLimit bounds one mod's key-value data.
const kvLimit = 10 << 20

// DeleteOrg removes every mod an org has, and their key-value data, versions, and call counts.
// It is idempotent: deleting an org with no mods succeeds.
func (s *Store) DeleteOrg(ctx context.Context, org string) error {
	return s.db.InTx(ctx, func(tx *db.Tx) error {
		for _, table := range []string{"mods", "mod_kv", "mod_calls", "mod_versions"} {
			if _, err := tx.Exec(`DELETE FROM `+table+` WHERE org = ?`, org); err != nil {
				return err
			}
		}
		return nil
	})
}

// KV runs one key-value operation on a mod's own store. For cas, expected nil means "absent".
func (s *Store) KV(org, name, op, key string, value, expected json.RawMessage) (json.RawMessage, bool, error) {
	if key == "" || len(key) > 512 {
		return nil, false, errors.New("key must be 1 to 512 characters")
	}
	var result json.RawMessage
	var ok bool
	err := s.db.InTx(context.Background(), func(tx *db.Tx) error {
		var cur string
		err := tx.QueryRow(`SELECT value FROM mod_kv WHERE org = ? AND mod = ? AND key = ?`+tx.ForUpdate(), org, name, key).Scan(&cur)
		found := err == nil
		if err != nil && !db.NoRows(err) {
			return err
		}
		switch op {
		case "get":
			if found {
				result = json.RawMessage(cur)
			}
			return nil
		case "set":
		case "cas":
			same := (!found && isNull(expected)) || (found && !isNull(expected) && jsonEqual(json.RawMessage(cur), expected))
			if !same {
				if found {
					result = json.RawMessage(cur)
				}
				return nil
			}
		default:
			return fmt.Errorf("unknown kv op %q", op)
		}
		if isNull(value) {
			if _, err := tx.Exec(`DELETE FROM mod_kv WHERE org = ? AND mod = ? AND key = ?`, org, name, key); err != nil {
				return err
			}
			result, ok = value, true
			return nil
		}
		var size int64
		if err := tx.QueryRow(`SELECT COALESCE(SUM(LENGTH(key) + LENGTH(value)), 0) FROM mod_kv WHERE org = ? AND mod = ? AND key <> ?`, org, name, key).Scan(&size); err != nil {
			return err
		}
		if size+int64(len(key)+len(value)) > kvLimit {
			return errors.New("a mod's key-value store is limited to 10 MB")
		}
		if op == "cas" && !found {
			res, err := tx.Exec(`INSERT INTO mod_kv VALUES (?, ?, ?, ?) ON CONFLICT (org, mod, key) DO NOTHING`, org, name, key, string(value))
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				var now string
				if err := tx.QueryRow(`SELECT value FROM mod_kv WHERE org = ? AND mod = ? AND key = ?`, org, name, key).Scan(&now); err != nil {
					return err
				}
				result = json.RawMessage(now)
				return nil
			}
		} else if _, err := tx.Exec(`INSERT INTO mod_kv VALUES (?, ?, ?, ?) ON CONFLICT (org, mod, key) DO UPDATE SET value = excluded.value`, org, name, key, string(value)); err != nil {
			return err
		}
		result, ok = value, true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return result, ok, nil
}

const coreTablesMigration = "core_tables_v1"

// MigrateFrom runs a one-time migration copying mods, mod_kv, mod_versions, and mod_calls from src
// (a legacy core org-server database) into s. It is safe to call on every startup: once recorded in
// mod_migrations it is a no-op, and if src is the same database or lacks those tables it does nothing.
// Returns the total number of rows copied across the four tables.
func (s *Store) MigrateFrom(ctx context.Context, src *db.DB) (int, error) {
	if src == nil || src == s.db || (src.DSN != "" && src.DSN == s.db.DSN) {
		return 0, nil
	}
	var done string
	if err := s.db.QueryRowContext(ctx, `SELECT done_at FROM mod_migrations WHERE name = ?`, coreTablesMigration).Scan(&done); err == nil {
		return 0, nil
	} else if !db.NoRows(err) {
		return 0, err
	}

	hasMods, err := tableExists(ctx, src, "mods")
	if err != nil {
		return 0, err
	}
	hasKV, err := tableExists(ctx, src, "mod_kv")
	if err != nil {
		return 0, err
	}
	hasVersions, err := tableExists(ctx, src, "mod_versions")
	if err != nil {
		return 0, err
	}
	hasCalls, err := tableExists(ctx, src, "mod_calls")
	if err != nil {
		return 0, err
	}
	if !hasMods && !hasKV && !hasVersions && !hasCalls {
		return 0, nil
	}

	type modRow struct{ org, name, meta, source, author, deployed string }
	type kvRow struct{ org, mod, key, value string }
	type verRow struct{ org, mod, deployed, author, source string }
	type callRow struct {
		org, mod, last string
		calls, failed  int64
	}

	var modRows []modRow
	if hasMods {
		rows, err := src.QueryContext(ctx, `SELECT org, name, meta, source, author, deployed FROM mods`)
		if err != nil {
			return 0, err
		}
		for rows.Next() {
			var r modRow
			if err := rows.Scan(&r.org, &r.name, &r.meta, &r.source, &r.author, &r.deployed); err != nil {
				rows.Close()
				return 0, err
			}
			modRows = append(modRows, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return 0, err
		}
	}

	var kvRows []kvRow
	if hasKV {
		rows, err := src.QueryContext(ctx, `SELECT org, mod, key, value FROM mod_kv`)
		if err != nil {
			return 0, err
		}
		for rows.Next() {
			var r kvRow
			if err := rows.Scan(&r.org, &r.mod, &r.key, &r.value); err != nil {
				rows.Close()
				return 0, err
			}
			kvRows = append(kvRows, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return 0, err
		}
	}

	var verRows []verRow
	if hasVersions {
		rows, err := src.QueryContext(ctx, `SELECT org, mod, deployed, author, source FROM mod_versions`)
		if err != nil {
			return 0, err
		}
		for rows.Next() {
			var r verRow
			if err := rows.Scan(&r.org, &r.mod, &r.deployed, &r.author, &r.source); err != nil {
				rows.Close()
				return 0, err
			}
			verRows = append(verRows, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return 0, err
		}
	}

	var callRows []callRow
	if hasCalls {
		rows, err := src.QueryContext(ctx, `SELECT org, mod, calls, failed, last FROM mod_calls`)
		if err != nil {
			return 0, err
		}
		for rows.Next() {
			var r callRow
			if err := rows.Scan(&r.org, &r.mod, &r.calls, &r.failed, &r.last); err != nil {
				rows.Close()
				return 0, err
			}
			callRows = append(callRows, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return 0, err
		}
	}

	copied := 0
	err = s.db.InTx(ctx, func(tx *db.Tx) error {
		// Re-check marker inside the transaction for concurrent startups.
		var already string
		if err := tx.QueryRow(`SELECT done_at FROM mod_migrations WHERE name = ?`, coreTablesMigration).Scan(&already); err == nil {
			return nil
		} else if !db.NoRows(err) {
			return err
		}
		for _, r := range modRows {
			res, err := tx.Exec(`INSERT INTO mods VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (org, name) DO NOTHING`,
				r.org, r.name, r.meta, r.source, r.author, r.deployed)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				copied += int(n)
			}
		}
		for _, r := range kvRows {
			res, err := tx.Exec(`INSERT INTO mod_kv VALUES (?, ?, ?, ?) ON CONFLICT (org, mod, key) DO NOTHING`,
				r.org, r.mod, r.key, r.value)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				copied += int(n)
			}
		}
		for _, r := range verRows {
			res, err := tx.Exec(`INSERT INTO mod_versions VALUES (?, ?, ?, ?, ?) ON CONFLICT (org, mod, deployed) DO NOTHING`,
				r.org, r.mod, r.deployed, r.author, r.source)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				copied += int(n)
			}
		}
		for _, r := range callRows {
			res, err := tx.Exec(`INSERT INTO mod_calls VALUES (?, ?, ?, ?, ?) ON CONFLICT (org, mod) DO NOTHING`,
				r.org, r.mod, r.calls, r.failed, r.last)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				copied += int(n)
			}
		}
		_, err := tx.Exec(`INSERT INTO mod_migrations VALUES (?, ?) ON CONFLICT (name) DO NOTHING`,
			coreTablesMigration, time.Now().UTC().Format(time.RFC3339Nano))
		return err
	})
	return copied, err
}

func tableExists(ctx context.Context, d *db.DB, name string) (bool, error) {
	var n int
	if d.PG {
		err := d.QueryRowContext(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = ?`, name).Scan(&n)
		return n > 0, err
	}
	err := d.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n)
	return n > 0, err
}

// ImportDir copies mods older servers kept on disk, <dir>/<org>/<name>/{mod.json, mod.ts, kv.json},
// into the database, skipping any mod it already has.
func (s *Store) ImportDir(dir string) (int, error) {
	orgs, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n := 0
	for _, o := range orgs {
		modDirs, _ := os.ReadDir(filepath.Join(dir, o.Name()))
		for _, md := range modDirs {
			base := filepath.Join(dir, o.Name(), md.Name())
			var m mods.Mod
			raw, err := os.ReadFile(filepath.Join(base, "mod.json"))
			if err != nil || json.Unmarshal(raw, &m) != nil {
				continue
			}
			src, err := os.ReadFile(filepath.Join(base, "mod.ts"))
			if err != nil {
				continue
			}
			if _, _, err := s.Get(o.Name(), m.Name); err == nil {
				continue
			}
			meta, _ := json.Marshal(m.Meta)
			if _, err := s.db.Exec(`INSERT INTO mods VALUES (?, ?, ?, ?, ?, ?)`, o.Name(), m.Name, string(meta), string(src), m.Author, m.Deployed.UTC().Format(time.RFC3339Nano)); err != nil {
				return n, err
			}
			kv := map[string]json.RawMessage{}
			if raw, err := os.ReadFile(filepath.Join(base, "kv.json")); err == nil {
				_ = json.Unmarshal(raw, &kv)
			}
			for k, v := range kv {
				if _, err := s.db.Exec(`INSERT INTO mod_kv VALUES (?, ?, ?, ?) ON CONFLICT (org, mod, key) DO NOTHING`, o.Name(), m.Name, k, string(v)); err != nil {
					return n, err
				}
			}
			n++
		}
	}
	return n, nil
}

func isNull(v json.RawMessage) bool {
	t := strings.TrimSpace(string(v))
	return t == "" || t == "null"
}

func jsonEqual(a, b json.RawMessage) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return bytes.Equal(a, b)
	}
	xa, _ := json.Marshal(x)
	ya, _ := json.Marshal(y)
	return bytes.Equal(xa, ya)
}
