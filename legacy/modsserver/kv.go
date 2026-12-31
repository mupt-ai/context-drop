package modsserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"contextdrop.dev/context-drop/legacy/mods"
	"contextdrop.dev/context-drop/legacy/services/server/db"
)

const (
	// kvMinTTL and kvMaxTTL bound how long a mod may set a value to live; without a TTL it is kept until
	// deleted.
	kvMinTTL = time.Second
	kvMaxTTL = 10 * 365 * 24 * time.Hour
	// kvListMax is the most entries one list returns.
	kvListMax = 1000
	// kvPageBytes is about how much of them one response carries; the runner asks for the rest.
	kvPageBytes = 4 << 20
)

// KVEntry is one key and its value.
type KVEntry struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

// KVPage is entries a list found. More says that it stopped short of the limit for their size.
type KVPage struct {
	Entries []KVEntry `json:"entries"`
	More    bool      `json:"more"`
}

// KVList is which of a mod's keys to list, in byte order.
type KVList struct {
	Prefix  string `json:"prefix"`
	After   string `json:"after"` // the last key of the page before
	Limit   int    `json:"limit"`
	Reverse bool   `json:"reverse"` // from the last key to the first
}

// KV runs one key-value operation on a mod's own store. For cas, expected nil means "absent". A value
// that is written lives for ttl, or until it is deleted when ttl is 0; an expired one reads as absent.
func (s *Store) KV(org, name, op, key string, value, expected json.RawMessage, ttl time.Duration) (json.RawMessage, bool, error) {
	if key == "" || len(key) > 512 {
		return nil, false, errors.New("key must be 1 to 512 characters")
	}
	now := time.Now()
	switch op {
	case "get":
		var cur string
		err := s.db.QueryRow(`SELECT value FROM mod_kv WHERE org = ? AND mod = ? AND key = ? AND (expires_at = 0 OR expires_at > ?)`,
			org, name, key, now.UnixMilli()).Scan(&cur)
		if db.NoRows(err) {
			return nil, false, nil
		}
		return json.RawMessage(cur), false, err
	case "set", "cas":
	default:
		return nil, false, fmt.Errorf("unknown kv op %q", op)
	}
	var expires int64
	if ttl > 0 {
		expires = now.Add(ttl).UnixMilli()
	}
	var result json.RawMessage
	var ok bool
	err := s.db.InTx(context.Background(), func(tx *db.Tx) error {
		if err := s.lockOrg(tx, org); err != nil {
			return err
		}
		used, total, err := sizes(tx, org, name)
		if err != nil {
			return err
		}
		var cur string
		var curExpires int64
		err = tx.QueryRow(`SELECT value, expires_at FROM mod_kv WHERE org = ? AND mod = ? AND key = ?`+tx.ForUpdate(), org, name, key).Scan(&cur, &curExpires)
		if err != nil && !db.NoRows(err) {
			return err
		}
		record := func(size int64) error {
			_, err := tx.Exec(`INSERT INTO mod_kv_size VALUES (?, ?, ?)
				ON CONFLICT (org, mod) DO UPDATE SET bytes = excluded.bytes`, org, name, max(size, 0))
			return err
		}
		var held int64 // what the key takes up now, though its value may have expired
		if err == nil {
			held = int64(len(key) + len(cur))
		}
		found := err == nil && (curExpires == 0 || curExpires > now.UnixMilli())
		if op == "cas" {
			same := (!found && isNull(expected)) || (found && !isNull(expected) && jsonEqual(json.RawMessage(cur), expected))
			if !same {
				if found {
					result = json.RawMessage(cur)
				}
				return nil
			}
		}
		if isNull(value) {
			if _, err := tx.Exec(`DELETE FROM mod_kv WHERE org = ? AND mod = ? AND key = ?`, org, name, key); err != nil {
				return err
			}
			result, ok = value, true
			return record(used - held)
		}
		if len(value) > mods.ValueLimit {
			return errors.New("a stored value is limited to 1 MB; upload a file and store its link")
		}
		size := int64(len(key) + len(value))
		// A write that takes no more space than before is never refused, even in an org that is over.
		over := func() bool {
			return size > held && (used-held+size > mods.StoreLimit || total-held+size > mods.OrgStoreLimit)
		}
		if over() {
			// What has expired makes room before a write is refused.
			if _, err := dropExpired(tx, org, now); err != nil {
				return err
			}
			if !found {
				held = 0 // it was dropped too
			}
			if used, total, err = sizes(tx, org, name); err != nil {
				return err
			}
		}
		if over() {
			if used-held+size > mods.StoreLimit {
				return errors.New("a mod is limited to 50 MB of stored data")
			}
			return errors.New("an org's mods are limited to 100 MB of stored data between them")
		}
		if _, err := tx.Exec(`INSERT INTO mod_kv (org, mod, key, value, expires_at) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (org, mod, key) DO UPDATE SET value = excluded.value, expires_at = excluded.expires_at`, org, name, key, string(value), expires); err != nil {
			return err
		}
		result, ok = value, true
		return record(used - held + size)
	})
	if err != nil {
		return nil, false, err
	}
	return result, ok, nil
}

// ListKV returns the mod's live entries whose key starts with a prefix, a page at a time.
func (s *Store) ListKV(org, name string, in KVList) (KVPage, error) {
	page := KVPage{Entries: []KVEntry{}}
	if in.Limit < 1 || in.Limit > kvListMax {
		return page, fmt.Errorf("limit must be 1 to %d", kvListMax)
	}
	key := s.orderedKey()
	q := `SELECT key, value FROM mod_kv WHERE org = ? AND mod = ? AND (expires_at = 0 OR expires_at > ?)`
	args := []any{org, name, time.Now().UnixMilli()}
	if in.Prefix != "" {
		// U+10FFFF is the last code point, so in bytes no other text that starts with the prefix is past it.
		q += ` AND ` + key + ` >= ? AND ` + key + ` < ?`
		args = append(args, in.Prefix, in.Prefix+"\U0010FFFF")
	}
	past, dir := ">", "ASC"
	if in.Reverse {
		past, dir = "<", "DESC"
	}
	if in.After != "" {
		q += ` AND ` + key + ` ` + past + ` ?`
		args = append(args, in.After)
	}
	rows, err := s.db.Query(q+` ORDER BY `+key+` `+dir+` LIMIT ?`, append(args, in.Limit)...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	size := 0
	for rows.Next() {
		if size >= kvPageBytes {
			page.More = true
			return page, nil
		}
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return page, err
		}
		size += len(k) + len(v)
		page.Entries = append(page.Entries, KVEntry{Key: k, Value: json.RawMessage(v)})
	}
	return page, rows.Err()
}

// SweepKV deletes every org's expired entries and returns how many there were. Reads already skip
// them; this frees their space in the database.
func (s *Store) SweepKV(ctx context.Context) (int, error) {
	now := time.Now()
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT org FROM mod_kv WHERE expires_at > 0 AND expires_at <= ?`, now.UnixMilli())
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var orgs []string
	for rows.Next() {
		var org string
		if err := rows.Scan(&org); err != nil {
			return 0, err
		}
		orgs = append(orgs, org)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	rows.Close() // the transactions below need its connection
	total := 0
	for _, org := range orgs {
		err := s.db.InTx(ctx, func(tx *db.Tx) error {
			if err := s.lockOrg(tx, org); err != nil {
				return err
			}
			n, err := dropExpired(tx, org, now)
			total += n
			return err
		})
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// Stored returns how many bytes each of the org's mods stores, by name.
func (s *Store) Stored(org string) (map[string]int64, error) {
	rows, err := s.db.Query(`SELECT mod, bytes FROM mod_kv_size WHERE org = ?`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var name string
		var n int64
		if err := rows.Scan(&name, &n); err != nil {
			return nil, err
		}
		out[name] = n
	}
	return out, rows.Err()
}

// lockOrg keeps an org's other writes waiting until the transaction ends, so that two of them cannot both
// take the last of its space. It is not a lock on the org's rows, since a mod's first write has none.
// SQLite already runs one transaction at a time.
func (s *Store) lockOrg(tx *db.Tx, org string) error {
	if !s.db.PG {
		return nil
	}
	_, err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended(?, 0))`, org)
	return err
}

// sizes returns how many bytes a mod stores, and how many all of its org's do.
func sizes(tx *db.Tx, org, name string) (used, total int64, err error) {
	err = tx.QueryRow(`SELECT COALESCE(SUM(CASE WHEN mod = ? THEN bytes END), 0), COALESCE(SUM(bytes), 0)
		FROM mod_kv_size WHERE org = ?`, name, org).Scan(&used, &total)
	return used, total, err
}

// dropExpired deletes an org's expired entries and counts again what its mods store. The org must be
// locked.
func dropExpired(tx *db.Tx, org string, now time.Time) (int, error) {
	res, err := tx.Exec(`DELETE FROM mod_kv WHERE org = ? AND expires_at > 0 AND expires_at <= ?`, org, now.UnixMilli())
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return 0, err
	}
	_, err = tx.Exec(`UPDATE mod_kv_size SET bytes = (SELECT COALESCE(SUM(OCTET_LENGTH(key) + OCTET_LENGTH(value)), 0)
		FROM mod_kv WHERE mod_kv.org = mod_kv_size.org AND mod_kv.mod = mod_kv_size.mod) WHERE org = ?`, org)
	return int(n), err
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
