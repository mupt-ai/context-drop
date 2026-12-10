package linear

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/extensions"
)

// Sealer encrypts and decrypts secrets at rest using AES-256-GCM with a SHA-256 derived key.
// The wire format matches orgserver.Store.Seal/Unseal so legacy secrets from the core DB can be
// unsealed directly during state handover.
type Sealer struct {
	mu  sync.RWMutex
	key []byte
}

// NewSealer creates a Sealer initialized with key (empty leaves it unconfigured).
func NewSealer(key string) *Sealer {
	s := &Sealer{}
	s.SetKey(key)
	return s
}

// SetKey sets or clears the sealing key.
func (s *Sealer) SetKey(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if key == "" {
		s.key = nil
		return
	}
	sum := sha256.Sum256([]byte(key))
	s.key = sum[:]
}

func (s *Sealer) gcm() (cipher.AEAD, error) {
	s.mu.RLock()
	key := s.key
	s.mu.RUnlock()
	if len(key) == 0 {
		return nil, errors.New("no token key is configured (CONTEXT_DROP_LINEAR_TOKEN_KEY)")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Seal encrypts plain for storage.
func (s *Sealer) Seal(plain string) (string, error) {
	gcm, err := s.gcm()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(gcm.Seal(nonce, nonce, []byte(plain), nil)), nil
}

// Unseal decrypts a secret produced by Seal (or orgserver.Store.Seal).
func (s *Sealer) Unseal(sealed string) (string, error) {
	gcm, err := s.gcm()
	if err != nil {
		return "", err
	}
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return "", errors.New("sealed token is too short")
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return "", errors.New("cannot unseal a stored token; was the token key changed?")
	}
	return string(plain), nil
}

const storeSchema = `
CREATE TABLE IF NOT EXISTS linear_state (
	org TEXT PRIMARY KEY,
	data TEXT NOT NULL,
	handed_over_at BIGINT NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS linear_keys (
	linear_org TEXT PRIMARY KEY,
	org TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS linear_once (
	id TEXT PRIMARY KEY,
	at BIGINT NOT NULL
)`

// Store is Linear's own database and token sealer for standalone and isolated-state operation.
// It supports both SQLite and Postgres via internal/db.
type Store struct {
	db     *db.DB
	sealer *Sealer
}

// OpenStore initializes Linear's tables on d and configures token sealing with sealKey.
func OpenStore(d *db.DB, sealKey string) (*Store, error) {
	if d == nil {
		return nil, errors.New("nil database")
	}
	if err := d.Migrate(storeSchema); err != nil {
		return nil, fmt.Errorf("migrate linear store: %w", err)
	}
	return &Store{
		db:     d,
		sealer: NewSealer(sealKey),
	}, nil
}

// DB returns the underlying database handle.
func (s *Store) DB() *db.DB { return s.db }

// Close closes the underlying database.
func (s *Store) Close() error { return s.db.Close() }

// SetSealKey replaces the sealing key used for encrypting/decrypting tokens.
func (s *Store) SetSealKey(key string) { s.sealer.SetKey(key) }

// Seal encrypts plain with this store's sealing key.
func (s *Store) Seal(plain string) (string, error) { return s.sealer.Seal(plain) }

// Unseal decrypts sealed with this store's sealing key.
func (s *Store) Unseal(sealed string) (string, error) { return s.sealer.Unseal(sealed) }

// Get reads one org's state. It reports found=false when the org has no row in this store.
func (s *Store) Get(org string) (state, bool, error) {
	var data string
	err := s.db.QueryRow(`SELECT data FROM linear_state WHERE org = ?`, org).Scan(&data)
	if db.NoRows(err) {
		return state{}, false, nil
	}
	if err != nil {
		return state{}, false, err
	}
	var st state
	if err := json.Unmarshal([]byte(data), &st); err != nil {
		return state{}, false, err
	}
	return st, true, nil
}

// Each invokes fn for every org stored in linear_state.
func (s *Store) Each(fn func(org string, st state) error) error {
	rows, err := s.db.Query(`SELECT org, data FROM linear_state ORDER BY org`)
	if err != nil {
		return err
	}
	type row struct {
		org  string
		data string
	}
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
		var st state
		if err := json.Unmarshal([]byte(r.data), &st); err != nil {
			return err
		}
		if err := fn(r.org, st); err != nil {
			return err
		}
	}
	return nil
}

// Update reads an org's state under a row lock, runs fn, and writes it back atomically.
func (s *Store) Update(ctx context.Context, org string, fn func(*state) error) error {
	return s.db.InTx(ctx, func(tx *db.Tx) error {
		if _, err := tx.Exec(`INSERT INTO linear_state (org, data, handed_over_at) VALUES (?, '{}', 0) ON CONFLICT (org) DO NOTHING`, org); err != nil {
			return err
		}
		var data string
		if err := tx.QueryRow(`SELECT data FROM linear_state WHERE org = ?`+tx.ForUpdate(), org).Scan(&data); err != nil {
			return err
		}
		var st state
		if err := json.Unmarshal([]byte(data), &st); err != nil {
			return err
		}
		if err := fn(&st); err != nil {
			return err
		}
		raw, err := json.Marshal(st)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE linear_state SET data = ? WHERE org = ?`, string(raw), org)
		return err
	})
}

// Claim associates a Linear workspace ID with org, failing with extensions.ErrTaken if another org holds it.
func (s *Store) Claim(linearOrg, org string) error {
	if _, err := s.db.Exec(`INSERT INTO linear_keys (linear_org, org) VALUES (?, ?) ON CONFLICT (linear_org) DO NOTHING`, linearOrg, org); err != nil {
		return err
	}
	owner, _, err := s.Owner(linearOrg)
	if err != nil {
		return err
	}
	if owner != org {
		return extensions.ErrTaken
	}
	return nil
}

// Release frees a Linear workspace claim held by org.
func (s *Store) Release(linearOrg, org string) error {
	_, err := s.db.Exec(`DELETE FROM linear_keys WHERE linear_org = ? AND org = ?`, linearOrg, org)
	return err
}

// Owner returns the org that claimed linearOrg.
func (s *Store) Owner(linearOrg string) (string, bool, error) {
	var org string
	err := s.db.QueryRow(`SELECT org FROM linear_keys WHERE linear_org = ?`, linearOrg).Scan(&org)
	if db.NoRows(err) {
		return "", false, nil
	}
	return org, err == nil, err
}

// Once reports whether id has never been seen before and records it.
func (s *Store) Once(id string) bool {
	if id == "" {
		return true
	}
	res, err := s.db.Exec(`INSERT INTO linear_once (id, at) VALUES (?, ?) ON CONFLICT (id) DO NOTHING`, id, time.Now().UnixMilli())
	if err != nil {
		return true
	}
	n, _ := res.RowsAffected()
	return n == 1
}

// PruneOnce deletes webhook dedupe entries older than olderThan.
func (s *Store) PruneOnce(ctx context.Context, olderThan time.Duration) error {
	cutoff := time.Now().Add(-olderThan).UnixMilli()
	_, err := s.db.ExecContext(ctx, `DELETE FROM linear_once WHERE at < ?`, cutoff)
	return err
}

// HasOrgRow reports whether this store owns a row (either connected, disconnected after handover, or migrated) for org.
func (s *Store) HasOrgRow(org string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM linear_state WHERE org = ?`, org).Scan(&n)
	return n > 0, err
}

// IsHandedOver reports whether org has been handed over to this store.
func (s *Store) IsHandedOver(org string) (bool, error) {
	var ts int64
	err := s.db.QueryRow(`SELECT handed_over_at FROM linear_state WHERE org = ?`, org).Scan(&ts)
	if db.NoRows(err) {
		return false, nil
	}
	return ts > 0, err
}

// HandedOverOrgs returns all orgs whose state has been handed over to this store.
func (s *Store) HandedOverOrgs() ([]string, error) {
	rows, err := s.db.Query(`SELECT org FROM linear_state WHERE handed_over_at > 0 ORDER BY org`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var orgs []string
	for rows.Next() {
		var o string
		if err := rows.Scan(&o); err != nil {
			return nil, err
		}
		orgs = append(orgs, o)
	}
	return orgs, rows.Err()
}
