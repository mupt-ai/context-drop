// Package orgserver is the org side of the Context Drop server: orgs, the
// machines that joined them, and the relay that carries commands to the
// machine that owns an agent.
package orgserver

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/services/server/db"
	"contextdrop.dev/context-drop/legacy/services/server/storage"
)

// Machine is a computer that joined an org.
type Machine struct {
	Org, Name, CredHash string
	JoinedAt            time.Time
	// Node is the tailnet device the machine joined from, on a server inside a tailnet: its
	// credential works from nowhere else. Empty when it joined some other way.
	Node string
}

// Store keeps orgs, machines, extensions' state, and which server each machine is connected to, in a
// database: SQLite for one server, or Postgres shared by several. Each change writes only the rows it
// touches.
type Store struct {
	db      *db.DB
	path    string     // the SQLite file; empty on Postgres
	mu      sync.Mutex // guards sealKey
	sealKey []byte     // seals extensions' tokens; nil means they cannot store any
	changed atomic.Bool
	signals stateSignals
	objects storage.Objects // where photos are kept; see SetObjects
}

const schema = `
CREATE TABLE IF NOT EXISTS orgs (
	id TEXT PRIMARY KEY,
	join_token_hash TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS orgs_token ON orgs(join_token_hash);
CREATE TABLE IF NOT EXISTS machines (
	org TEXT NOT NULL,
	name TEXT NOT NULL,
	cred_hash TEXT NOT NULL UNIQUE,
	joined_at TEXT NOT NULL,
	accept TEXT NOT NULL DEFAULT '',
	added_by TEXT NOT NULL DEFAULT '',
	node TEXT NOT NULL DEFAULT '',
	node_name TEXT NOT NULL DEFAULT '',
	allow_start TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (org, name)
);
CREATE TABLE IF NOT EXISTS extension_state (
	name TEXT NOT NULL,
	org TEXT NOT NULL,
	data TEXT NOT NULL,
	PRIMARY KEY (name, org)
);
CREATE TABLE IF NOT EXISTS extension_keys (
	name TEXT NOT NULL,
	key TEXT NOT NULL,
	org TEXT NOT NULL,
	PRIMARY KEY (name, key)
);
CREATE TABLE IF NOT EXISTS extension_once (
	name TEXT NOT NULL,
	id TEXT NOT NULL,
	at BIGINT NOT NULL,
	PRIMARY KEY (name, id)
);
CREATE TABLE IF NOT EXISTS extension_log (
	name TEXT NOT NULL,
	org TEXT NOT NULL,
	seq BIGINT NOT NULL,
	id TEXT NOT NULL,
	data TEXT NOT NULL,
	PRIMARY KEY (name, org, seq)
);
CREATE TABLE IF NOT EXISTS servers (
	id TEXT PRIMARY KEY,
	seen BIGINT NOT NULL,
	build TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS builds (
	build TEXT PRIMARY KEY,
	seq BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS presence (
	org TEXT NOT NULL,
	machine TEXT NOT NULL,
	server TEXT NOT NULL,
	conn TEXT NOT NULL,
	agents TEXT NOT NULL,
	seen BIGINT NOT NULL,
	PRIMARY KEY (org, machine)
);
CREATE INDEX IF NOT EXISTS presence_server ON presence(server);
CREATE TABLE IF NOT EXISTS relay (
	id TEXT PRIMARY KEY,
	from_server TEXT NOT NULL,
	to_server TEXT NOT NULL,
	org TEXT NOT NULL,
	machine TEXT NOT NULL,
	method TEXT NOT NULL,
	input TEXT NOT NULL,
	timeout_ms BIGINT NOT NULL,
	output TEXT,
	error TEXT,
	done BOOLEAN NOT NULL DEFAULT FALSE,
	taken BOOLEAN NOT NULL DEFAULT FALSE,
	created BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS revoked_mod_calls (
	call_id TEXT PRIMARY KEY,
	expires BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS mod_instances (
	id TEXT PRIMARY KEY,
	seen BIGINT NOT NULL,
	stopped BOOLEAN NOT NULL DEFAULT FALSE
)`

// Older servers still delete from org_styles during a rolling upgrade.
// Keep the table and its orgTables cleanup until those servers have retired.
const legacyStyleSchema = `
CREATE TABLE IF NOT EXISTS org_styles (
	org TEXT PRIMARY KEY,
	text TEXT NOT NULL
)`

// schemas are the statements that make the tables.
var schemas = []string{schema, goneSchema, webMessageSchema, webSchema, inviteSchema, accountsSchema, auditSchema, approvalSchema, messageSchema, migrateAgentChat, nameSchema, linkSchema, pushSchema, photoSchema, orgPhotoSchema, agentPhotoSchema, orgNameSchema, receiptSchema, filePolicySchema, legacyStyleSchema, trendSchema, starterSchema, pendingStartSchema, orgExtensionsSchema, mcpServersSchema, keySchema, apiAgentSchema, onceSchema}

// OpenStore opens the store at addr: a postgres:// URL or DSN, or a SQLite file.
func OpenStore(addr string) (*Store, error) {
	d, err := db.Open(addr)
	if err != nil {
		return nil, err
	}
	if err := d.Migrate(strings.Join(schemas, ";")); err != nil {
		d.Close()
		return nil, fmt.Errorf("make the tables: %w", err)
	}
	if d.PG {
		// Servers sharing Postgres must share a bucket too: the server sets it with SetObjects.
		return &Store{db: d, objects: storage.NewMemoryObjects()}, nil
	}
	return &Store{db: d, path: addr, objects: storage.NewLocal(filepath.Dir(addr))}, nil
}

// DB is the store's database, which mods keep their state in too.
func (s *Store) DB() *db.DB { return s.db }

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Path is the SQLite file, or empty on Postgres.
func (s *Store) Path() string { return s.path }

// EachExtension calls each with every org's saved state for an extension.
func (s *Store) EachExtension(name string, each func(org string, data json.RawMessage) error) error {
	rows, err := s.db.Query(`SELECT org, data FROM extension_state WHERE name = ? ORDER BY org`, name)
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
		if err := each(r.org, json.RawMessage(r.data)); err != nil {
			return err
		}
	}
	return nil
}

// GetExtension reads an extension's state for one org into v; it reports false when there is none.
func (s *Store) GetExtension(name, org string, v any) (bool, error) {
	var data string
	err := s.db.QueryRow(`SELECT data FROM extension_state WHERE name = ? AND org = ?`, name, org).Scan(&data)
	if db.NoRows(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal([]byte(data), v)
}

// UpdateExtension reads an org's state into v, runs fn, and writes v back, holding the row so no
// other server changes it in between. fn must not use the store. An error from fn writes nothing.
func (s *Store) UpdateExtension(ctx context.Context, name, org string, v any, fn func() error) error {
	return s.updateExtension(ctx, name, org, v, func(*db.Tx) error { return fn() })
}

func (s *Store) updateExtension(ctx context.Context, name, org string, v any, fn func(*db.Tx) error) error {
	err := s.db.InTx(ctx, func(tx *db.Tx) error {
		if _, err := tx.Exec(`INSERT INTO extension_state VALUES (?, ?, '{}') ON CONFLICT (name, org) DO NOTHING`, name, org); err != nil {
			return err
		}
		var data string
		if err := tx.QueryRow(`SELECT data FROM extension_state WHERE name = ? AND org = ?`+tx.ForUpdate(), name, org).Scan(&data); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(data), v); err != nil {
			return err
		}
		if err := fn(tx); err != nil {
			return err
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE extension_state SET data = ? WHERE name = ? AND org = ?`, string(raw), name, org)
		return err
	})
	if err == nil {
		s.changed.Store(true)
	}
	return err
}

// RevokeModCall records an ended mod call ID until its token expiry so its signed cdx_ token
// cannot be reused on any server instance sharing this database. It is idempotent.
func (s *Store) RevokeModCall(callID string, expiresMS int64) error {
	if callID == "" {
		return nil
	}
	_, err := s.db.Exec(`INSERT INTO revoked_mod_calls VALUES (?, ?) ON CONFLICT (call_id) DO NOTHING`, callID, expiresMS)
	return err
}

// IsModCallRevoked reports whether callID has been revoked.
func (s *Store) IsModCallRevoked(callID string) (bool, error) {
	var one int
	err := s.db.QueryRow(`SELECT 1 FROM revoked_mod_calls WHERE call_id = ?`, callID).Scan(&one)
	if db.NoRows(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// BeatModInstance records a heartbeat (or graceful stop) for a mods-service instance. Once an
// instance is marked stopped, subsequent out-of-order heartbeats cannot un-stop it.
func (s *Store) BeatModInstance(instanceID string, stopped bool) error {
	if instanceID == "" {
		return nil
	}
	_, err := s.db.Exec(`INSERT INTO mod_instances (id, seen, stopped) VALUES (?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET
			seen = excluded.seen,
			stopped = CASE WHEN mod_instances.stopped THEN mod_instances.stopped ELSE excluded.stopped END`,
		instanceID, time.Now().UnixMilli(), stopped)
	return err
}

// IsModInstanceLive reports whether instanceID is registered, not stopped, and heartbeated within ttl.
func (s *Store) IsModInstanceLive(instanceID string, ttl time.Duration) (bool, error) {
	if instanceID == "" {
		return false, nil
	}
	var seen int64
	var stopped bool
	err := s.db.QueryRow(`SELECT seen, stopped FROM mod_instances WHERE id = ?`, instanceID).Scan(&seen, &stopped)
	if db.NoRows(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if stopped {
		return false, nil
	}
	return time.Since(time.UnixMilli(seen)) <= ttl, nil
}

// SaveExtension writes an extension's state for one org.
func (s *Store) SaveExtension(name, org string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.exec(`INSERT INTO extension_state VALUES (?, ?, ?) ON CONFLICT (name, org) DO UPDATE SET data = excluded.data`, name, org, string(raw))
}

// ErrTaken means another org holds an extension key, such as a workspace.
var ErrTaken = errors.New("held by another org")

// ClaimKey gives an extension key, such as a workspace ID, to an org; it fails with ErrTaken when
// another org holds it. Claiming a key the org already holds is fine.
func (s *Store) ClaimKey(name, key, org string) error {
	if err := s.exec(`INSERT INTO extension_keys VALUES (?, ?, ?) ON CONFLICT (name, key) DO NOTHING`, name, key, org); err != nil {
		return err
	}
	owner, _, err := s.KeyOwner(name, key)
	if err != nil {
		return err
	}
	if owner != org {
		return ErrTaken
	}
	return nil
}

// ReleaseKey lets go of a key the org holds.
func (s *Store) ReleaseKey(name, key, org string) error {
	return s.exec(`DELETE FROM extension_keys WHERE name = ? AND key = ? AND org = ?`, name, key, org)
}

// KeyOwner returns the org holding a key.
func (s *Store) KeyOwner(name, key string) (string, bool, error) {
	var org string
	err := s.db.QueryRow(`SELECT org FROM extension_keys WHERE name = ? AND key = ?`, name, key).Scan(&org)
	if db.NoRows(err) {
		return "", false, nil
	}
	return org, err == nil, err
}

// ErrWritten means a log already has an entry at a place.
var ErrWritten = errors.New("the log has an entry there")

// AppendLog adds an entry to an extension's log for an org, at its place; it fails with ErrWritten when
// the log has one there, so of two servers writing one log, one finds out.
func (s *Store) AppendLog(name, org string, e sdk.Entry) error {
	if err := appendLog(s.db, name, org, e); err != nil {
		return err
	}
	s.changed.Store(true)
	return nil
}

// querier is the database, or a transaction on it.
type querier interface {
	Exec(string, ...any) (sql.Result, error)
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
}

func appendLog(q querier, name, org string, e sdk.Entry) error {
	res, err := q.Exec(`INSERT INTO extension_log VALUES (?, ?, ?, ?, ?) ON CONFLICT (name, org, seq) DO NOTHING`, name, org, e.Seq, e.ID, e.Data)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrWritten
	}
	return nil
}

// LogEntries returns a log's entries at from and after, in order.
func (s *Store) LogEntries(name, org string, from int64) ([]sdk.Entry, error) {
	return logEntries(s.db, name, org, from)
}

func logEntries(q querier, name, org string, from int64) ([]sdk.Entry, error) {
	rows, err := q.Query(`SELECT seq, id, data FROM extension_log WHERE name = ? AND org = ? AND seq >= ? ORDER BY seq`, name, org, from)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sdk.Entry
	for rows.Next() {
		var e sdk.Entry
		if err := rows.Scan(&e.Seq, &e.ID, &e.Data); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// LogPage returns a log's entries from from on, in order, as many as fit in maxBytes of data and no more than
// maxEntries; the first is returned even when it alone is larger. more says whether the log has entries after the
// last one returned. The sizes are read first, from the key and each entry's length, so a page never loads more
// entries' data than it returns. A page whose entries change between the two reads (the log trimmed or deleted
// meanwhile) is read again, so a page is never shorter than the sizes said without saying so.
func (s *Store) LogPage(name, org string, from int64, maxBytes, maxEntries int) ([]sdk.Entry, bool, error) {
	return logPage(s.db, s.db.PG, name, org, from, maxBytes, maxEntries)
}

func logPage(q querier, pg bool, name, org string, from int64, maxBytes, maxEntries int) ([]sdk.Entry, bool, error) {
	for range 3 {
		es, more, want, err := readLogPage(q, pg, name, org, from, maxBytes, maxEntries)
		if err != nil || len(es) == want {
			return es, more, err
		}
	}
	return nil, false, errors.New("the log kept changing while it was read")
}

func readLogPage(q querier, pg bool, name, org string, from int64, maxBytes, maxEntries int) (_ []sdk.Entry, more bool, taken int, _ error) {
	size := "length(CAST(data AS BLOB))"
	if pg {
		size = "octet_length(data)" // read from the stored value's header: the data itself is not fetched
	}
	rows, err := q.Query(`SELECT seq, `+size+` FROM extension_log WHERE name = ? AND org = ? AND seq >= ? ORDER BY seq LIMIT ?`, name, org, from, maxEntries+1)
	if err != nil {
		return nil, false, 0, err
	}
	var last int64
	total, seen, full := 0, 0, false
	for rows.Next() {
		var seq int64
		var n int
		if err := rows.Scan(&seq, &n); err != nil {
			rows.Close()
			return nil, false, 0, err
		}
		seen++
		if full = full || taken == maxEntries || (taken > 0 && total+n > maxBytes); !full {
			taken, total, last = taken+1, total+n, seq
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, false, 0, err
	}
	if taken == 0 {
		return nil, false, 0, nil
	}
	rows, err = q.Query(`SELECT seq, id, data FROM extension_log WHERE name = ? AND org = ? AND seq >= ? AND seq <= ? ORDER BY seq`, name, org, from, last)
	if err != nil {
		return nil, false, 0, err
	}
	defer rows.Close()
	out := make([]sdk.Entry, 0, taken)
	for rows.Next() {
		var e sdk.Entry
		if err := rows.Scan(&e.Seq, &e.ID, &e.Data); err != nil {
			return nil, false, 0, err
		}
		out = append(out, e)
	}
	return out, seen > taken, taken, rows.Err()
}

// LogHead returns the place of a log's last entry, or 0 when it has none. It reads the key alone, never an
// entry's data.
func (s *Store) LogHead(name, org string) (int64, error) {
	var seq int64
	err := s.db.QueryRow(`SELECT COALESCE(MAX(seq), 0) FROM extension_log WHERE name = ? AND org = ?`, name, org).Scan(&seq)
	return seq, err
}

// TrimLog deletes a log's entries before a place.
func (s *Store) TrimLog(name, org string, before int64) error {
	return s.exec(`DELETE FROM extension_log WHERE name = ? AND org = ? AND seq < ?`, name, org, before)
}

// onceTTL is how long Once remembers an ID.
const onceTTL = time.Hour

// Once reports whether this is the first time any server has seen an ID, such as a webhook's event
// ID, within the last hour. On a database error it reports true, so nothing is dropped.
func (s *Store) Once(name, id string) bool {
	if id == "" {
		return true
	}
	res, err := s.db.Exec(`INSERT INTO extension_once VALUES (?, ?, ?) ON CONFLICT (name, id) DO NOTHING`, name, id, time.Now().UnixMilli())
	if err != nil {
		return true
	}
	n, _ := res.RowsAffected()
	return n == 1
}

func (s *Store) exec(q string, args ...any) error {
	if _, err := s.db.Exec(q, args...); err != nil {
		return err
	}
	s.changed.Store(true)
	return nil
}

// HasOrg reports whether an org exists.
func (s *Store) HasOrg(id string) bool {
	var n int
	return s.db.QueryRow(`SELECT count(*) FROM orgs WHERE id = ?`, id).Scan(&n) == nil && n > 0
}

var orgID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// Store errors, mapped to HTTP statuses by the server.
var (
	ErrExists   = errors.New("already exists")
	ErrNotFound = errors.New("not found")
	ErrBadName  = errors.New("names use lowercase letters, digits, and dashes, up to 63 characters")
	// errBadRequest is a request the store can't make sense of.
	errBadRequest = errors.New("bad request")
)

// CreateOrg makes an org and returns its join token, which is shown only once.
func (s *Store) CreateOrg(id string) (token string, err error) {
	if !orgID.MatchString(id) || id == "orgs" { // "orgs" would collide with /v1/orgs/...
		return "", ErrBadName
	}
	token = "cdj_" + secret()
	if err := s.exec(`INSERT INTO orgs VALUES (?, ?, ?)`, id, hash(token), now()); err != nil {
		if db.Duplicate(err) {
			return "", fmt.Errorf("org %s %w", id, ErrExists)
		}
		return "", err
	}
	return token, nil
}

// RotateJoinToken replaces an org's join token. Machines already joined keep working.
func (s *Store) RotateJoinToken(id string) (string, error) {
	token := "cdj_" + secret()
	res, err := s.db.Exec(`UPDATE orgs SET join_token_hash = ? WHERE id = ?`, hash(token), id)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", fmt.Errorf("org %s %w", id, ErrNotFound)
	}
	s.changed.Store(true)
	return token, nil
}

// Join adds a machine to the org a join token or invite admits to, and returns the machine's credential
// and, for an invite, who made it. An invite admits one machine: using it spends it.
func (s *Store) Join(token, machine string) (org, credential, invitedBy string, err error) {
	if err := joinName(machine); err != nil {
		return "", "", "", err
	}
	credential = "cdm_" + secret()
	err = s.db.InTx(context.Background(), func(tx *db.Tx) error {
		owner := ""
		if strings.HasPrefix(token, machineInvite) {
			inv, err := takeInvite(tx, token, machine)
			if err != nil {
				return err
			}
			org, invitedBy = inv.org, inv.createdBy
			// The machine belongs to whoever made the invite: the person, or the person who added
			// the machine that made it.
			if owner, err = ownerOf(tx, org, inv.createdBy); err != nil {
				return err
			}
		} else if err := tx.QueryRow(`SELECT id FROM orgs WHERE join_token_hash = ?`, hash(token)).Scan(&org); db.NoRows(err) {
			return errNoMachineInvite
		} else if err != nil {
			return err
		}
		// added_by is who let it in: the person or machine that made its invite, or nobody for the
		// org's own join token.
		if _, err := tx.Exec(`INSERT INTO machines (org, name, cred_hash, joined_at, added_by) VALUES (?, ?, ?, ?, ?)`, org, machine, hash(credential), now(), invitedBy); err != nil {
			return err
		}
		if owner != "" {
			_, err := tx.Exec(`INSERT INTO machine_owners (org, machine, user_id) VALUES (?, ?, ?)`, org, machine, owner)
			return err
		}
		return nil
	})
	if db.Duplicate(err) {
		return "", "", "", fmt.Errorf("machine %s %w in %s; choose another name with --name, or run `cdrop leave` on it first", machine, ErrExists, org)
	}
	if err != nil {
		return "", "", "", err
	}
	s.changed.Store(true)
	return org, credential, invitedBy, nil
}

// Authenticate returns the machine a credential belongs to. An error is the store failing to tell,
// not a refusal.
func (s *Store) Authenticate(credential string) (Machine, bool, error) {
	if !strings.HasPrefix(credential, "cdm_") {
		return Machine{}, false, nil
	}
	var m Machine
	var at string
	err := s.db.QueryRow(`SELECT org, name, cred_hash, joined_at, node FROM machines WHERE cred_hash = ?`, hash(credential)).Scan(&m.Org, &m.Name, &m.CredHash, &at, &m.Node)
	if db.NoRows(err) {
		return Machine{}, false, nil
	}
	if err != nil {
		return Machine{}, false, err
	}
	m.JoinedAt, _ = time.Parse(time.RFC3339Nano, at)
	return m, true, nil
}

// Orgs returns every org's ID.
func (s *Store) Orgs() []string {
	out := []string{}
	rows, err := s.db.Query(`SELECT id FROM orgs ORDER BY created_at`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			out = append(out, id)
		}
	}
	return out
}

// Leave removes a machine and revokes its credential, with every dashboard session it opened, every
// invite it made that nobody has used, and what it was waiting for an owner to approve: whoever holds
// one got it from a machine the org no longer trusts.
func (s *Store) Leave(org, machine string) error {
	var photos []string
	err := s.db.InTx(context.Background(), func(tx *db.Tx) error {
		res, err := tx.Exec(`DELETE FROM machines WHERE org = ? AND name = ?`, org, machine)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("machine %s %w in org %s", machine, ErrNotFound, org)
		}
		if photos, err = photoRefs(tx, `SELECT ref FROM machine_photos WHERE org = ? AND machine = ?`, org, machine); err != nil {
			return err
		}
		for _, table := range []string{"web_tokens", "machine_owners", "presence", "approvals", "machine_photos"} {
			if _, err := tx.Exec(`DELETE FROM `+table+` WHERE org = ? AND machine = ?`, org, machine); err != nil {
				return err
			}
		}
		// They hold the text of messages to its agents, which a machine joined later under its name is not to be asked about.
		if _, err := tx.Exec(`DELETE FROM message_receipts WHERE org = ? AND agent LIKE ?`, org, machine+"/%"); err != nil {
			return err
		}
		return revokeInvitesBy(tx, org, machine)
	})
	if err == nil {
		s.changed.Store(true)
		s.dropPhotos(photos...)
	}
	return err
}

// SetAccept records whose messages a machine's daemon says it accepts, for the console; empty is unknown.
func (s *Store) SetAccept(org, machine, accept string) error {
	_, err := s.db.Exec(`UPDATE machines SET accept = ? WHERE org = ? AND name = ? AND accept <> ?`, accept, org, machine, accept)
	return err
}

// AcceptOf returns the last recorded accept setting for machine in org, or "".
func (s *Store) AcceptOf(org, machine string) string {
	var accept string
	_ = s.db.QueryRow(`SELECT accept FROM machines WHERE org = ? AND name = ?`, org, machine).Scan(&accept)
	return accept
}

// SetAllowStart records who a machine's daemon says may start agents on it, joined with commas
// (agentapi.StartNobody for nobody); empty is unknown.
func (s *Store) SetAllowStart(org, machine, allow string) error {
	_, err := s.db.Exec(`UPDATE machines SET allow_start = ? WHERE org = ? AND name = ? AND allow_start <> ?`, allow, org, machine, allow)
	return err
}

// SameOwner reports whether one person added both machines.
func (s *Store) SameOwner(org, a, b string) bool {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM machine_owners x JOIN machine_owners y ON y.org = x.org AND y.user_id = x.user_id
		WHERE x.org = ? AND x.machine = ? AND y.machine = ?`, org, a, b).Scan(&n)
	return err == nil && n > 0
}

// Owner is the ID of the person who added a machine, or "" when nobody did.
func (s *Store) Owner(org, machine string) string {
	var id string
	_ = s.db.QueryRow(`SELECT user_id FROM machine_owners WHERE org = ? AND machine = ?`, org, machine).Scan(&id)
	return id
}

// Owns reports whether a person added a machine.
func (s *Store) Owns(org, userID, machine string) bool {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM machine_owners WHERE org = ? AND machine = ? AND user_id = ?`, org, machine, userID).Scan(&n)
	return err == nil && n > 0
}

// Sweep deletes the rows of each table that are older than it keeps them.
func (s *Store) Sweep() error {
	for _, old := range []struct {
		table, column string
		kept          time.Duration
	}{
		{"servers", "seen", 24 * time.Hour},
		{"mod_instances", "seen", 24 * time.Hour},
		{"relay", "created", time.Hour},
		{"web_tokens", "expires", 0},
		{"user_sessions", "expires", 0},
		{"device_codes", "expires", 0},
		{"approvals", "expires", 0},
		{"revoked_mod_calls", "expires", 0},
		{"invites", "expires", inviteKept},
		{"audit", "at", auditKept},
		{"trends", "at", trendKept},
		{"agent_starters", "at", starterKept},
		{"pending_starts", "at", pendingKept},
		{"sent_once", "at", apiSendKept},
		{"extension_once", "at", onceTTL},
	} {
		if _, err := s.db.Exec(`DELETE FROM `+old.table+` WHERE `+old.column+` < ?`, time.Now().Add(-old.kept).UnixMilli()); err != nil {
			return err
		}
	}
	return nil
}

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func secret() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// Snapshot writes a consistent copy of the database to path, if anything changed since the last
// snapshot or force is set; it reports whether it wrote one.
func (s *Store) Snapshot(path string, force bool) (bool, error) {
	if s.db.PG {
		return false, nil
	}
	if !s.changed.Swap(false) && !force {
		return false, nil
	}
	_ = os.Remove(path)
	if _, err := s.db.Exec(`VACUUM INTO ?`, path); err != nil {
		s.changed.Store(true)
		return false, err
	}
	return true, nil
}

// Unsnapshotted marks the database as changed again, so the next Snapshot writes a copy; for when
// the last copy never reached its backup.
func (s *Store) Unsnapshotted() { s.changed.Store(true) }
