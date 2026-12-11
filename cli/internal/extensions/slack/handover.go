package slack

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// ErrSharedApp means an org is still using the retiring shared Slack app and must stay on the
// legacy in-core path until it runs `cdrop slack setup`.
var ErrSharedApp = errors.New("org uses the retiring shared Slack app; stays on legacy path until cdrop slack setup")

// ErrConfirmed means handover for an org was already confirmed and cannot be rolled back without force.
var ErrConfirmed = errors.New("org handover is already confirmed")

// HandoverPhase is the per-org migration state from the legacy in-core Slack path to the
// Slack extension (own DB + sealing key, in-process or standalone HTTP service).
type HandoverPhase string

const (
	PhaseLegacy    HandoverPhase = "legacy"
	PhaseCopying   HandoverPhase = "copying"
	PhaseFlipped   HandoverPhase = "flipped"
	PhaseConfirmed HandoverPhase = "confirmed"
)

// HandoverRecord persists one org's handover progress in core's DB.
type HandoverRecord struct {
	Org             string        `json:"org"`
	Phase           HandoverPhase `json:"phase"`
	VerifiedHash    string        `json:"verified_hash,omitempty"`
	VerifiedSecrets int           `json:"verified_secrets,omitempty"`
	ResealedSecrets int           `json:"resealed_secrets,omitempty"`
	UpdatedAt       time.Time     `json:"updated_at"`
	FlippedAt       time.Time     `json:"flipped_at,omitzero"`
	ConfirmedAt     time.Time     `json:"confirmed_at,omitzero"`
	LastError       string        `json:"last_error,omitempty"`
}

// OrgSnapshot is the complete Slack state for one org exported for handover or rollback.
type OrgSnapshot struct {
	Org        string          `json:"org"`
	State      json.RawMessage `json:"state"`
	Keys       []KeyClaim      `json:"keys,omitempty"`
	RecentOnce []OnceRecord    `json:"recent_once,omitempty"`
	SHA256     string          `json:"sha256"`
	ExportedAt time.Time       `json:"exported_at"`
}

// ImportOptions controls how ImportOrg handles sealed secrets during handover.
type ImportOptions struct {
	// Reseal re-encrypts secrets sealed under a legacy key (CONTEXT_DROP_TOKEN_KEY) using the
	// extension's primary key (CONTEXT_DROP_SLACK_TOKEN_KEY) and verifies each round-trip.
	Reseal bool `json:"reseal,omitempty"`
}

// ImportResult summarizes a verified ImportOrg operation.
type ImportResult struct {
	Org             string `json:"org"`
	SHA256          string `json:"sha256"`
	VerifiedSecrets int    `json:"verified_secrets"`
	ResealedSecrets int    `json:"resealed_secrets"`
	KeysClaimed     int    `json:"keys_claimed"`
	OnceImported    int    `json:"once_imported"`
}

// VerifyResult reports health and integrity of an org's state in the Slack extension.
type VerifyResult struct {
	Org             string `json:"org"`
	Present         bool   `json:"present"`
	Installed       bool   `json:"installed"`
	AppID           string `json:"app_id,omitempty"`
	TeamID          string `json:"team_id,omitempty"`
	Bots            int    `json:"bots"`
	Routes          int    `json:"routes"`
	Members         int    `json:"members"`
	VerifiedSecrets int    `json:"verified_secrets"`
	LegacySecrets   int    `json:"legacy_secrets"`
}

func isOnSharedApp(st *state) bool {
	if st == nil || len(st.Installs) == 0 {
		return false
	}
	return st.Installs[0].AppID == ""
}

func snapshotHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// handoverOnceWindow is how far back event deduplication IDs are copied across the flip so
// Slack retries arriving just after cutover are never delivered twice.
const handoverOnceWindow = time.Hour

// ImportOrg atomically imports one org's Slack state, key claims, and recent event dedupe IDs
// into Ext's Store. Every sealed secret is verified readable under Ext's Sealer (and re-sealed
// under the primary key + round-trip verified when opts.Reseal is true) BEFORE any row is written.
// Idempotent: safe to call repeatedly during staging and final delta sync.
func (e *Ext) ImportOrg(_ context.Context, snap OrgSnapshot, opts ImportOptions) (ImportResult, error) {
	if snap.Org == "" {
		return ImportResult{}, pool.Errorf("bad_request", "org is required")
	}
	raw := snap.State
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	if snap.SHA256 != "" && snapshotHash(raw) != snap.SHA256 {
		return ImportResult{}, pool.Errorf("bad_request", "snapshot checksum mismatch for org %s", snap.Org)
	}
	var st state
	if err := json.Unmarshal(raw, &st); err != nil {
		return ImportResult{}, pool.Errorf("bad_request", "invalid slack state JSON for org %s: %v", snap.Org, err)
	}
	if isOnSharedApp(&st) {
		return ImportResult{}, ErrSharedApp
	}
	verified, resealed, err := VerifyAndResealState(&st, e.sealer, opts.Reseal)
	if err != nil {
		return ImportResult{}, fmt.Errorf("verify secrets for org %s: %w", snap.Org, err)
	}
	encoded, err := json.Marshal(&st)
	if err != nil {
		return ImportResult{}, err
	}

	// Build authoritative key claims set for this org (from both snapshot and state).
	wantKeys := map[string]KeyClaim{}
	addKey := func(ns, k string) {
		if ns != "" && k != "" {
			wantKeys[ns+"\x00"+k] = KeyClaim{Namespace: ns, Key: k, Org: snap.Org}
		}
	}
	for _, kc := range snap.Keys {
		if kc.Org == "" || kc.Org == snap.Org {
			addKey(kc.Namespace, kc.Key)
		}
	}
	for _, i := range st.Installs {
		addKey(Name, i.TeamID)
	}
	for _, b := range st.Bots {
		addKey(appKey, b.AppID)
	}

	// Claim all desired keys first so a conflict with another org aborts before overwriting state.
	var claimed []KeyClaim
	for _, kc := range wantKeys {
		if err := e.store.Claim(kc.Namespace, kc.Key, snap.Org); err != nil {
			return ImportResult{}, fmt.Errorf("claim %s/%s for org %s: %w", kc.Namespace, kc.Key, snap.Org, err)
		}
		claimed = append(claimed, kc)
	}

	// Release any stale keys previously held by this org that are no longer present in the snapshot.
	existing, err := e.store.KeysForOrg(snap.Org)
	if err != nil {
		return ImportResult{}, fmt.Errorf("list existing keys for org %s: %w", snap.Org, err)
	}
	for _, prev := range existing {
		if _, stillWanted := wantKeys[prev.Namespace+"\x00"+prev.Key]; !stillWanted {
			if err := e.store.Release(prev.Namespace, prev.Key, snap.Org); err != nil {
				return ImportResult{}, fmt.Errorf("release stale key %s/%s for org %s: %w", prev.Namespace, prev.Key, snap.Org, err)
			}
		}
	}

	if err := e.store.SaveRaw(snap.Org, encoded); err != nil {
		return ImportResult{}, err
	}

	onceCount := 0
	for _, o := range snap.RecentOnce {
		if o.ID == "" {
			continue
		}
		if err := e.store.RecordOnce(o.ID, o.At); err != nil {
			return ImportResult{}, err
		}
		onceCount++
	}

	return ImportResult{
		Org:             snap.Org,
		SHA256:          snapshotHash(encoded),
		VerifiedSecrets: verified,
		ResealedSecrets: resealed,
		KeysClaimed:     len(claimed),
		OnceImported:    onceCount,
	}, nil
}

// ExportOrg exports one org's complete Slack state, key claims, and recent event dedupe IDs.
// When targetSealer is non-nil (for example during rollback from an extension with a new key
// back to core's old CONTEXT_DROP_TOKEN_KEY), every sealed secret is unsealed with e.sealer
// and re-sealed with targetSealer.
func (e *Ext) ExportOrg(_ context.Context, org string, targetSealer Sealer) (OrgSnapshot, error) {
	if org == "" {
		return OrgSnapshot{}, pool.Errorf("bad_request", "org is required")
	}
	raw, ok, err := e.store.GetRaw(org)
	if err != nil {
		return OrgSnapshot{}, err
	}
	if !ok || len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	var st state
	if err := json.Unmarshal(raw, &st); err != nil {
		return OrgSnapshot{}, err
	}
	if targetSealer != nil {
		if err := transcodeStateSecrets(&st, e.sealer, targetSealer); err != nil {
			return OrgSnapshot{}, fmt.Errorf("re-seal org %s for export: %w", org, err)
		}
		raw, err = json.Marshal(&st)
		if err != nil {
			return OrgSnapshot{}, err
		}
	}
	keys, err := e.store.KeysForOrg(org)
	if err != nil {
		return OrgSnapshot{}, err
	}
	recent, err := e.store.RecentOnce(time.Now().Add(-handoverOnceWindow).UnixMilli())
	if err != nil {
		return OrgSnapshot{}, err
	}
	return OrgSnapshot{
		Org:        org,
		State:      raw,
		Keys:       keys,
		RecentOnce: recent,
		SHA256:     snapshotHash(raw),
		ExportedAt: time.Now().UTC(),
	}, nil
}

// VerifyOrg checks that org's state in Ext is intact, all sealed secrets decrypt cleanly, and
// every workspace/bot key claim matches.
func (e *Ext) VerifyOrg(_ context.Context, org string) (VerifyResult, error) {
	out := VerifyResult{Org: org}
	raw, ok, err := e.store.GetRaw(org)
	if err != nil {
		return out, err
	}
	if !ok {
		return out, nil
	}
	out.Present = true
	var st state
	if err := json.Unmarshal(raw, &st); err != nil {
		return out, err
	}
	if st.App != nil {
		out.AppID = st.App.AppID
	}
	if len(st.Installs) > 0 {
		out.Installed = true
		out.TeamID = st.Installs[0].TeamID
		owner, ok, err := e.store.Owner(Name, out.TeamID)
		if err != nil || !ok || owner != org {
			return out, fmt.Errorf("workspace claim %s for org %s missing or mismatched (owner=%q)", out.TeamID, org, owner)
		}
	}
	for _, b := range st.Bots {
		if b.AppID != "" {
			owner, ok, err := e.store.Owner(appKey, b.AppID)
			if err != nil || !ok || owner != org {
				return out, fmt.Errorf("bot claim %s for org %s missing or mismatched (owner=%q)", b.AppID, org, owner)
			}
		}
	}
	out.Bots = len(st.Bots)
	out.Routes = len(st.Routes)
	out.Members = len(st.Members)

	verified, _, err := VerifyAndResealState(&st, e.sealer, false)
	if err != nil {
		return out, err
	}
	out.VerifiedSecrets = verified
	if kr, ok := e.sealer.(*KeyRing); ok {
		out.LegacySecrets = countLegacySecrets(&st, kr)
	}
	return out, nil
}

func countLegacySecrets(st *state, kr *KeyRing) int {
	n := 0
	check := func(s string) {
		if s == "" {
			return
		}
		if _, err := kr.UnsealPrimary(s); err != nil {
			n++
		}
	}
	if st.App != nil {
		check(st.App.ClientSecretSealed)
		check(st.App.SigningSecretSealed)
	}
	for _, i := range st.Installs {
		check(i.TokenSealed)
		check(i.SigningSealed)
	}
	if st.BotConfig != nil {
		check(st.BotConfig.TokenSealed)
		check(st.BotConfig.RefreshSealed)
	}
	for _, b := range st.Bots {
		check(b.ClientSecretSealed)
		check(b.SigningSecretSealed)
		check(b.TokenSealed)
	}
	return n
}

func transcodeStateSecrets(st *state, from, to Sealer) error {
	move := func(field string, ptr *string) error {
		if ptr == nil || *ptr == "" {
			return nil
		}
		plain, err := from.Unseal(*ptr)
		if err != nil {
			return fmt.Errorf("%s unseal: %w", field, err)
		}
		sealed, err := to.Seal(plain)
		if err != nil {
			return fmt.Errorf("%s seal: %w", field, err)
		}
		check, err := to.Unseal(sealed)
		if err != nil || check != plain {
			return fmt.Errorf("%s verify failed", field)
		}
		*ptr = sealed
		return nil
	}
	if st.App != nil {
		if err := move("app.client_secret", &st.App.ClientSecretSealed); err != nil {
			return err
		}
		if err := move("app.signing_secret", &st.App.SigningSecretSealed); err != nil {
			return err
		}
	}
	for i := range st.Installs {
		if err := move(fmt.Sprintf("installs[%d].token", i), &st.Installs[i].TokenSealed); err != nil {
			return err
		}
		if err := move(fmt.Sprintf("installs[%d].signing_secret", i), &st.Installs[i].SigningSealed); err != nil {
			return err
		}
	}
	if st.BotConfig != nil {
		if err := move("bot_config.token", &st.BotConfig.TokenSealed); err != nil {
			return err
		}
		if err := move("bot_config.refresh", &st.BotConfig.RefreshSealed); err != nil {
			return err
		}
	}
	for i := range st.Bots {
		if err := move(fmt.Sprintf("bots[%d].client_secret", i), &st.Bots[i].ClientSecretSealed); err != nil {
			return err
		}
		if err := move(fmt.Sprintf("bots[%d].signing_secret", i), &st.Bots[i].SigningSecretSealed); err != nil {
			return err
		}
		if err := move(fmt.Sprintf("bots[%d].token", i), &st.Bots[i].TokenSealed); err != nil {
			return err
		}
	}
	return nil
}

// ── HandoverStore & HandoverCoordinator ─────────────────────────────────────

const handoverSchema = `
CREATE TABLE IF NOT EXISTS slack_handover (
	org TEXT PRIMARY KEY,
	phase TEXT NOT NULL,
	verified_hash TEXT NOT NULL DEFAULT '',
	verified_secrets INT NOT NULL DEFAULT 0,
	resealed_secrets INT NOT NULL DEFAULT 0,
	updated_at TEXT NOT NULL,
	flipped_at TEXT NOT NULL DEFAULT '',
	confirmed_at TEXT NOT NULL DEFAULT '',
	last_error TEXT NOT NULL DEFAULT ''
)`

// HandoverStore persists per-org handover state in core's DB (SQLite or Postgres).
type HandoverStore struct {
	db *db.DB
}

// NewHandoverStore initializes the slack_handover table in d.
func NewHandoverStore(d *db.DB) (*HandoverStore, error) {
	if d == nil {
		return nil, errors.New("nil db")
	}
	if err := d.Migrate(handoverSchema); err != nil {
		return nil, fmt.Errorf("migrate slack_handover: %w", err)
	}
	return &HandoverStore{db: d}, nil
}

// Get returns the handover record for org (PhaseLegacy if no record exists).
func (s *HandoverStore) Get(org string) (HandoverRecord, error) {
	var rec HandoverRecord
	var phase, updated, flipped, confirmed string
	err := s.db.QueryRow(
		`SELECT org, phase, verified_hash, verified_secrets, resealed_secrets, updated_at, flipped_at, confirmed_at, last_error FROM slack_handover WHERE org = ?`,
		org,
	).Scan(&rec.Org, &phase, &rec.VerifiedHash, &rec.VerifiedSecrets, &rec.ResealedSecrets, &updated, &flipped, &confirmed, &rec.LastError)
	if db.NoRows(err) {
		return HandoverRecord{Org: org, Phase: PhaseLegacy}, nil
	}
	if err != nil {
		return HandoverRecord{}, err
	}
	rec.Phase = HandoverPhase(phase)
	rec.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updated)
	if flipped != "" {
		rec.FlippedAt, _ = time.Parse(time.RFC3339Nano, flipped)
	}
	if confirmed != "" {
		rec.ConfirmedAt, _ = time.Parse(time.RFC3339Nano, confirmed)
	}
	return rec, nil
}

// Put upserts rec into slack_handover.
func (s *HandoverStore) Put(rec HandoverRecord) error {
	if rec.UpdatedAt.IsZero() {
		rec.UpdatedAt = time.Now().UTC()
	}
	flipped := ""
	if !rec.FlippedAt.IsZero() {
		flipped = rec.FlippedAt.UTC().Format(time.RFC3339Nano)
	}
	confirmed := ""
	if !rec.ConfirmedAt.IsZero() {
		confirmed = rec.ConfirmedAt.UTC().Format(time.RFC3339Nano)
	}
	_, err := s.db.Exec(
		`INSERT INTO slack_handover (org, phase, verified_hash, verified_secrets, resealed_secrets, updated_at, flipped_at, confirmed_at, last_error)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (org) DO UPDATE SET
		   phase = excluded.phase,
		   verified_hash = excluded.verified_hash,
		   verified_secrets = excluded.verified_secrets,
		   resealed_secrets = excluded.resealed_secrets,
		   updated_at = excluded.updated_at,
		   flipped_at = excluded.flipped_at,
		   confirmed_at = excluded.confirmed_at,
		   last_error = excluded.last_error`,
		rec.Org, string(rec.Phase), rec.VerifiedHash, rec.VerifiedSecrets, rec.ResealedSecrets,
		rec.UpdatedAt.UTC().Format(time.RFC3339Nano), flipped, confirmed, rec.LastError,
	)
	return err
}

// List returns all recorded handover states ordered by org.
func (s *HandoverStore) List() ([]HandoverRecord, error) {
	rows, err := s.db.Query(
		`SELECT org, phase, verified_hash, verified_secrets, resealed_secrets, updated_at, flipped_at, confirmed_at, last_error FROM slack_handover ORDER BY org`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HandoverRecord
	for rows.Next() {
		var rec HandoverRecord
		var phase, updated, flipped, confirmed string
		if err := rows.Scan(&rec.Org, &phase, &rec.VerifiedHash, &rec.VerifiedSecrets, &rec.ResealedSecrets, &updated, &flipped, &confirmed, &rec.LastError); err != nil {
			return nil, err
		}
		rec.Phase = HandoverPhase(phase)
		rec.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updated)
		if flipped != "" {
			rec.FlippedAt, _ = time.Parse(time.RFC3339Nano, flipped)
		}
		if confirmed != "" {
			rec.ConfirmedAt, _ = time.Parse(time.RFC3339Nano, confirmed)
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// ExportLegacyOnce reads recent Slack event_ids directly from core's extension_once table so
// the handover snapshot includes every event accepted by the legacy path in the last hour.
func ExportLegacyOnce(d *db.DB, since int64) ([]OnceRecord, error) {
	if d == nil {
		return nil, nil
	}
	rows, err := d.Query(`SELECT id, at FROM extension_once WHERE name = ? AND at >= ? ORDER BY at`, Name, since)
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

// HandoverTarget is the destination Slack extension receiving per-org state during cutover.
// Both an in-process *Ext (backed by its own DBStore) and *RemoteServiceClient implement it.
type HandoverTarget interface {
	ImportOrg(ctx context.Context, snap OrgSnapshot, opts ImportOptions) (ImportResult, error)
	ExportOrg(ctx context.Context, org string) (OrgSnapshot, error)
	VerifyOrg(ctx context.Context, org string) (VerifyResult, error)
}

// localHandoverTarget wraps an in-process *Ext (with its own Store/Sealer) as a HandoverTarget.
type localHandoverTarget struct{ ext *Ext }

func (t localHandoverTarget) ImportOrg(ctx context.Context, snap OrgSnapshot, opts ImportOptions) (ImportResult, error) {
	return t.ext.ImportOrg(ctx, snap, opts)
}
func (t localHandoverTarget) ExportOrg(ctx context.Context, org string) (OrgSnapshot, error) {
	return t.ext.ExportOrg(ctx, org, nil)
}
func (t localHandoverTarget) VerifyOrg(ctx context.Context, org string) (VerifyResult, error) {
	return t.ext.VerifyOrg(ctx, org)
}

// NewLocalHandoverTarget adapts an in-process *Ext as a HandoverTarget.
func NewLocalHandoverTarget(ext *Ext) HandoverTarget { return localHandoverTarget{ext: ext} }

// HandoverCoordinator orchestrates zero-interruption per-org cutover from Legacy (*Ext on core DB)
// to Target (in-process dedicated DB or remote HTTP Slack service).
type HandoverCoordinator struct {
	Legacy *Ext
	Target HandoverTarget
	Store  *HandoverStore
	// CoreDB is optional: when set, ExportSnapshot also pulls recent extension_once IDs from core's
	// DB so Slack retries of events accepted by Legacy right before the flip are never delivered twice.
	CoreDB *db.DB
	// TargetSealer is optional: used during rollback when syncing newly rotated tokens from Target
	// back into Legacy (unsealing with TargetSealer, sealing with Legacy.sealer).
	TargetSealer Sealer

	mu    sync.Mutex
	locks map[string]*sync.RWMutex
}

func (c *HandoverCoordinator) orgLock(org string) *sync.RWMutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.locks == nil {
		c.locks = map[string]*sync.RWMutex{}
	}
	l := c.locks[org]
	if l == nil {
		l = &sync.RWMutex{}
		c.locks[org] = l
	}
	return l
}

// IsFlipped reports whether org is currently served by the new Slack extension (flipped or confirmed).
func (c *HandoverCoordinator) IsFlipped(org string) bool {
	if c == nil || c.Store == nil || org == "" {
		return false
	}
	rec, err := c.Store.Get(org)
	if err != nil {
		return false
	}
	return rec.Phase == PhaseFlipped || rec.Phase == PhaseConfirmed
}

// Status returns the current handover record for org.
func (c *HandoverCoordinator) Status(org string) (HandoverRecord, error) {
	return c.Store.Get(org)
}

func (c *HandoverCoordinator) exportLegacySnapshot(ctx context.Context, org string) (OrgSnapshot, error) {
	snap, err := c.Legacy.ExportOrg(ctx, org, nil)
	if err != nil {
		return OrgSnapshot{}, err
	}
	if c.CoreDB != nil {
		recent, err := ExportLegacyOnce(c.CoreDB, time.Now().Add(-handoverOnceWindow).UnixMilli())
		if err != nil {
			return OrgSnapshot{}, fmt.Errorf("export legacy once ids: %w", err)
		}
		if len(recent) > 0 {
			seen := map[string]bool{}
			for _, o := range snap.RecentOnce {
				seen[o.ID] = true
			}
			for _, o := range recent {
				if !seen[o.ID] {
					snap.RecentOnce = append(snap.RecentOnce, o)
					seen[o.ID] = true
				}
			}
		}
	}
	return snap, nil
}

// Stage copies and verifies org's Slack state into Target while Legacy continues serving live traffic.
// Idempotent and resumable: safe to re-run after an interrupted copy. Refuses shared-app orgs.
func (c *HandoverCoordinator) Stage(ctx context.Context, org string, opts ImportOptions) (HandoverRecord, error) {
	rec, err := c.Store.Get(org)
	if err != nil {
		return HandoverRecord{}, err
	}
	if rec.Phase == PhaseFlipped || rec.Phase == PhaseConfirmed {
		return rec, nil
	}
	snap, err := c.exportLegacySnapshot(ctx, org)
	if err != nil {
		return HandoverRecord{}, err
	}
	var st state
	if err := json.Unmarshal(snap.State, &st); err != nil {
		return HandoverRecord{}, err
	}
	if isOnSharedApp(&st) {
		return HandoverRecord{}, ErrSharedApp
	}

	rec.Phase = PhaseCopying
	rec.UpdatedAt = time.Now().UTC()
	rec.LastError = ""
	if err := c.Store.Put(rec); err != nil {
		return HandoverRecord{}, err
	}

	res, err := c.Target.ImportOrg(ctx, snap, opts)
	if err != nil {
		rec.LastError = err.Error()
		rec.UpdatedAt = time.Now().UTC()
		_ = c.Store.Put(rec)
		return rec, err
	}
	rec.VerifiedHash = res.SHA256
	rec.VerifiedSecrets = res.VerifiedSecrets
	rec.ResealedSecrets = res.ResealedSecrets
	rec.LastError = ""
	rec.UpdatedAt = time.Now().UTC()
	return rec, c.Store.Put(rec)
}

// Flip performs the atomic per-org cutover from Legacy to Target.
// It runs Stage first if not already staged, then acquires the per-org cutover lock, pushes a
// final delta sync (catching any routes, token rotations, members, or event_ids written during
// staging), and flips phase to PhaseFlipped while keeping Legacy's rows intact for rollback.
// Idempotent: calling Flip on an already-flipped or confirmed org returns its current record.
func (c *HandoverCoordinator) Flip(ctx context.Context, org string, opts ImportOptions) (HandoverRecord, error) {
	rec, err := c.Store.Get(org)
	if err != nil {
		return HandoverRecord{}, err
	}
	if rec.Phase == PhaseFlipped || rec.Phase == PhaseConfirmed {
		return rec, nil
	}
	// Stage outside the exclusive lock first so heavy work / remote RTT happens while Legacy serves.
	if rec.Phase == PhaseLegacy {
		if rec, err = c.Stage(ctx, org, opts); err != nil {
			return rec, err
		}
	}

	// Exclusive per-org cutover critical section: final delta sync + atomic phase flip.
	lock := c.orgLock(org)
	lock.Lock()
	defer lock.Unlock()

	rec, err = c.Store.Get(org)
	if err != nil {
		return HandoverRecord{}, err
	}
	if rec.Phase == PhaseFlipped || rec.Phase == PhaseConfirmed {
		return rec, nil
	}

	snap, err := c.exportLegacySnapshot(ctx, org)
	if err != nil {
		return rec, err
	}
	res, err := c.Target.ImportOrg(ctx, snap, opts)
	if err != nil {
		rec.LastError = err.Error()
		rec.UpdatedAt = time.Now().UTC()
		_ = c.Store.Put(rec)
		return rec, err
	}

	now := time.Now().UTC()
	rec.Phase = PhaseFlipped
	rec.VerifiedHash = res.SHA256
	rec.VerifiedSecrets = res.VerifiedSecrets
	rec.ResealedSecrets = res.ResealedSecrets
	rec.FlippedAt = now
	rec.UpdatedAt = now
	rec.LastError = ""
	if err := c.Store.Put(rec); err != nil {
		return rec, err
	}
	return rec, nil
}

// Rollback reverts an org from PhaseCopying, PhaseFlipped, or (when force is true) PhaseConfirmed
// back to PhaseLegacy. Under the per-org cutover lock, any flipped/confirmed org's live state is
// exported from Target (re-sealed back under Legacy's key) and verified-imported into Legacy BEFORE
// changing the handover phase. If export, re-sealing, or import fails, Rollback records LastError,
// leaves the current phase unchanged so Target keeps serving the live org, and returns the error.
func (c *HandoverCoordinator) Rollback(ctx context.Context, org string, force bool) (HandoverRecord, error) {
	lock := c.orgLock(org)
	lock.Lock()
	defer lock.Unlock()

	rec, err := c.Store.Get(org)
	if err != nil {
		return HandoverRecord{}, err
	}
	if rec.Phase == PhaseLegacy {
		return rec, nil
	}
	if rec.Phase == PhaseConfirmed && !force {
		return rec, ErrConfirmed
	}

	// If the org was live on Target, require a verified export + import back into Legacy before
	// switching traffic back so post-flip routes, rotated tokens, or purged legacy state are never dropped.
	if rec.Phase == PhaseFlipped || rec.Phase == PhaseConfirmed {
		if err := c.syncBackToLegacy(ctx, org); err != nil {
			rec.LastError = err.Error()
			rec.UpdatedAt = time.Now().UTC()
			_ = c.Store.Put(rec)
			return rec, err
		}
	}

	rec.Phase = PhaseLegacy
	rec.FlippedAt = time.Time{}
	rec.ConfirmedAt = time.Time{}
	rec.LastError = ""
	rec.UpdatedAt = time.Now().UTC()
	return rec, c.Store.Put(rec)
}

func (c *HandoverCoordinator) syncBackToLegacy(ctx context.Context, org string) error {
	type rollbackExporter interface {
		ExportOrgForRollback(ctx context.Context, org string) (OrgSnapshot, error)
	}
	var (
		snap     OrgSnapshot
		err      error
		resealed bool
	)
	if c.TargetSealer == nil {
		if re, ok := c.Target.(rollbackExporter); ok {
			snap, err = re.ExportOrgForRollback(ctx, org)
			resealed = true
		} else {
			snap, err = c.Target.ExportOrg(ctx, org)
		}
	} else {
		snap, err = c.Target.ExportOrg(ctx, org)
	}
	if err != nil {
		return fmt.Errorf("export org %s from extension for rollback: %w", org, err)
	}
	if len(snap.State) == 0 {
		return fmt.Errorf("rollback export for org %s returned empty state", org)
	}
	if snap.SHA256 != "" && snapshotHash(snap.State) != snap.SHA256 {
		return fmt.Errorf("rollback snapshot checksum mismatch for org %s", org)
	}
	if !resealed && c.TargetSealer != nil && c.Legacy.sealer != nil {
		var st state
		if err := json.Unmarshal(snap.State, &st); err != nil {
			return fmt.Errorf("decode rollback state for org %s: %w", org, err)
		}
		if err := transcodeStateSecrets(&st, c.TargetSealer, c.Legacy.sealer); err != nil {
			return fmt.Errorf("re-seal rollback secrets for org %s: %w", org, err)
		}
		reencoded, err := json.Marshal(&st)
		if err != nil {
			return fmt.Errorf("encode rollback state for org %s: %w", org, err)
		}
		snap.State = reencoded
		snap.SHA256 = snapshotHash(reencoded)
	}
	if _, err := c.Legacy.ImportOrg(ctx, snap, ImportOptions{Reseal: false}); err != nil {
		return fmt.Errorf("import org %s back into legacy: %w", org, err)
	}
	return nil
}

// Confirm verifies Target holds valid, readable state for org and transitions PhaseFlipped to
// PhaseConfirmed (the point of no return). When purgeLegacy is true, deletes Legacy's old rows
// for org after confirmation succeeds.
func (c *HandoverCoordinator) Confirm(ctx context.Context, org string, purgeLegacy bool) (HandoverRecord, VerifyResult, error) {
	lock := c.orgLock(org)
	lock.Lock()
	defer lock.Unlock()

	rec, err := c.Store.Get(org)
	if err != nil {
		return HandoverRecord{}, VerifyResult{}, err
	}
	if rec.Phase != PhaseFlipped && rec.Phase != PhaseConfirmed {
		return rec, VerifyResult{}, fmt.Errorf("cannot confirm org %s in phase %q (must be flipped)", org, rec.Phase)
	}
	vr, err := c.Target.VerifyOrg(ctx, org)
	if err != nil {
		return rec, vr, fmt.Errorf("verify org %s on extension: %w", org, err)
	}
	if !vr.Present {
		return rec, vr, fmt.Errorf("cannot confirm org %s: state not present on extension", org)
	}
	now := time.Now().UTC()
	rec.Phase = PhaseConfirmed
	if rec.ConfirmedAt.IsZero() {
		rec.ConfirmedAt = now
	}
	rec.UpdatedAt = now
	rec.LastError = ""
	if err := c.Store.Put(rec); err != nil {
		return rec, vr, err
	}
	if purgeLegacy {
		if err := c.Legacy.store.DeleteOrg(org); err != nil {
			rec.LastError = err.Error()
			rec.UpdatedAt = time.Now().UTC()
			_ = c.Store.Put(rec)
			return rec, vr, fmt.Errorf("purge legacy state for org %s: %w", org, err)
		}
	}
	return rec, vr, nil
}

// ── CutoverRouter: side-by-side per-org routing during migration ────────────

// CutoverRouter implements all extensions.* interfaces for Slack, transparently routing each org
// to either Legacy (in-core path) or Target (migrated extension, in-process or standalone HTTP)
// according to HandoverCoordinator's per-org state while keeping the retiring shared Slack app
// strictly on Legacy and preserving every Slack URL (/v1/slack/events/{org}, /v1/slack/oauth,
// /v1/slack/bots/events/{app}, /v1/slack/icons/{name}).
type CutoverRouter struct {
	Legacy      *Ext
	Target      extensions.Binding
	TargetExt   *Ext                 // set when Target is an in-process *Ext
	TargetExtra *RemoteServiceClient // set when Target is a remote HTTP service
	Handover    *HandoverCoordinator
	host        extensions.Host
}

var (
	_ extensions.Extension      = (*CutoverRouter)(nil)
	_ extensions.Manifested     = (*CutoverRouter)(nil)
	_ extensions.Capable        = (*CutoverRouter)(nil)
	_ extensions.MethodHandler  = (*CutoverRouter)(nil)
	_ extensions.ToolHandler    = (*CutoverRouter)(nil)
	_ extensions.CommandHandler = (*CutoverRouter)(nil)
	_ extensions.Publisher      = (*CutoverRouter)(nil)
	_ extensions.Summarizer     = (*CutoverRouter)(nil)
	_ extensions.Disconnecter   = (*CutoverRouter)(nil)
	_ extensions.Connecter      = (*CutoverRouter)(nil)
	_ extensions.Former         = (*CutoverRouter)(nil)
	_ extensions.Iconer         = (*CutoverRouter)(nil)
	_ extensions.AgentIconer    = (*CutoverRouter)(nil)
	_ extensions.Source         = (*CutoverRouter)(nil)
	_ extensions.Attacher       = (*CutoverRouter)(nil)
	_ extensions.Watcher        = (*CutoverRouter)(nil)
)

func (r *CutoverRouter) Name() string                  { return Name }
func (r *CutoverRouter) Manifest() extensions.Manifest { return ExtensionManifest() }
func (r *CutoverRouter) Owns(target string) bool       { return IsTarget(target) }
func (r *CutoverRouter) Capabilities() []string        { return []string{Name} }

func (r *CutoverRouter) rlock(org string) func() {
	if r.Handover == nil || org == "" {
		return func() {}
	}
	l := r.Handover.orgLock(org)
	l.RLock()
	return l.RUnlock
}

func (r *CutoverRouter) useTarget(org string) bool {
	return r.Handover != nil && r.Handover.IsFlipped(org)
}

func (r *CutoverRouter) Register(mux *http.ServeMux, h extensions.Host) error {
	r.host = h
	// Initialize Legacy without binding routes directly on mux (CutoverRouter binds them once).
	if r.Legacy != nil {
		legacyMux := http.NewServeMux()
		if err := r.Legacy.Register(legacyMux, h); err != nil {
			return err
		}
	}
	// If Target is an in-process *Ext (e.g. dedicated DBStore + KeyRing), initialize it against the
	// same narrowed in-process SlackHost without binding duplicate HTTP routes.
	if r.TargetExt != nil && !r.TargetExt.ready {
		if err := r.TargetExt.Init(newInProcessHost(h)); err != nil {
			return err
		}
	}
	r.Public(mux)
	mux.HandleFunc("GET /v1/slack/oauth", r.handleOAuth)
	mux.HandleFunc("GET /v1/slack/link", r.handleLink)
	mux.HandleFunc("POST /v1/{org}/slack/connect", h.Authed(r.routeOrgHTTP("connect", (*Ext).handleConnect)))
	mux.HandleFunc("POST /v1/{org}/slack/setup", h.Authed(r.routeOrgHTTP("setup", (*Ext).handleSetup)))
	mux.HandleFunc("POST /v1/{org}/slack/install", h.Authed(r.routeOrgHTTP("install", (*Ext).handleInstall)))
	mux.HandleFunc("POST /v1/{org}/slack/uninstall", h.Authed(r.routeOrgHTTP("uninstall", (*Ext).handleUninstall)))
	mux.HandleFunc("POST /v1/{org}/slack/status", h.Authed(r.routeOrgHTTP("status", (*Ext).handleStatus)))
	mux.HandleFunc("POST /v1/{org}/slack/members", h.Authed(r.routeOrgHTTP("members", (*Ext).handleMembers)))
	mux.HandleFunc("POST /v1/{org}/slack/restrict", h.Authed(r.routeOrgHTTP("restrict", (*Ext).handleRestrict)))
	mux.HandleFunc("POST /v1/{org}/slack/mode", h.Authed(r.routeOrgHTTP("mode", (*Ext).handleMode)))
	mux.HandleFunc("POST /v1/{org}/slack/read", h.Authed(r.handleReadRoute))
	mux.HandleFunc("POST /v1/{org}/slack/api", h.Authed(r.handleAPIRoute))
	mux.HandleFunc("POST /v1/{org}/slack/bots", h.Authed(r.routeOrgHTTP("bots", (*Ext).handleBots)))
	return nil
}

func (r *CutoverRouter) Public(mux *http.ServeMux) {
	// Shared Slack app (retiring) ALWAYS stays on Legacy.
	mux.HandleFunc("POST /v1/slack/events", r.Legacy.handleEvents)
	// Per-org and per-bot webhooks route per-org.
	mux.HandleFunc("POST /v1/slack/events/{org}", r.handleOrgEvents)
	mux.HandleFunc("POST /v1/slack/bots/events/{app}", r.handleBotEvents)
	mux.HandleFunc("GET /v1/slack/bots/approve", r.handleBotApprove)
	mux.HandleFunc("GET /v1/slack/icons/{name}", handleIcon)
}

func (r *CutoverRouter) forwardTargetWebhook(w http.ResponseWriter, req *http.Request, org, path string) {
	if r.TargetExt != nil {
		// In-process dedicated-DB target: invoke directly.
		switch {
		case path == "/events/"+org:
			r.TargetExt.handleOrgEvents(w, req)
		case path == "/oauth":
			r.TargetExt.handleOAuth(w, req)
		case path == "/link":
			r.TargetExt.handleLink(w, req)
		case path == "/bots/approve":
			r.TargetExt.handleBotApprove(w, req)
		default:
			r.TargetExt.handleBotEvents(w, req)
		}
		return
	}
	if r.Target != nil {
		r.Target.ForwardWebhook(w, req, org, path)
		return
	}
	extensions.WriteError(w, http.StatusBadGateway, "unavailable", "no target Slack extension configured")
}

func (r *CutoverRouter) handleOrgEvents(w http.ResponseWriter, req *http.Request) {
	org := req.PathValue("org")
	unlock := r.rlock(org)
	defer unlock()
	if r.useTarget(org) {
		r.forwardTargetWebhook(w, req, org, "/events/"+org)
		return
	}
	r.Legacy.handleOrgEvents(w, req)
}

func (r *CutoverRouter) handleBotEvents(w http.ResponseWriter, req *http.Request) {
	appID := req.PathValue("app")
	// Check if Legacy knows this bot app -> org; if org is not flipped, Legacy serves it.
	if org, ok, err := r.Legacy.store.Owner(appKey, appID); err == nil && ok {
		unlock := r.rlock(org)
		defer unlock()
		if !r.useTarget(org) {
			r.Legacy.handleBotEvents(w, req)
			return
		}
		r.forwardTargetWebhook(w, req, org, "/bots/events/"+appID)
		return
	}
	// Not in Legacy: either a brand-new bot created after cutover or purged after confirm -> Target.
	org := ""
	if r.TargetExt != nil {
		if o, ok, err := r.TargetExt.store.Owner(appKey, appID); err == nil && ok {
			org = o
		}
	}
	r.forwardTargetWebhook(w, req, org, "/bots/events/"+appID)
}

// resolveStateOrg extracts the org from an OAuth state parameter without needing Target's private key:
// checks v2:<org>: routing hint first, then falls back to Legacy's sealer for pre-cutover in-flight links.
func (r *CutoverRouter) resolveStateOrg(state string) (org string, ok bool) {
	if hintOrg, _, isV2 := parseOAuthStateHint(state); isV2 {
		return hintOrg, true
	}
	if _, o, _, ok := r.Legacy.checkState(state); ok {
		return o, true
	}
	if r.TargetExt != nil {
		if _, o, _, ok := r.TargetExt.checkState(state); ok {
			return o, true
		}
	}
	return "", false
}

func (r *CutoverRouter) handleOAuth(w http.ResponseWriter, req *http.Request) {
	// Dashboard one-click Connect handoff runs first; orgserver then calls FinishConnect(org).
	if r.host != nil && r.host.HandOff(w, req) {
		return
	}
	state := req.URL.Query().Get("state")
	if org, ok := r.resolveStateOrg(state); ok {
		unlock := r.rlock(org)
		defer unlock()
		if r.useTarget(org) {
			r.forwardTargetWebhook(w, req, org, "/oauth")
			return
		}
	}
	r.Legacy.handleOAuth(w, req)
}

func (r *CutoverRouter) handleLink(w http.ResponseWriter, req *http.Request) {
	state := req.URL.Query().Get("state")
	if org, ok := r.resolveStateOrg(state); ok {
		unlock := r.rlock(org)
		defer unlock()
		if r.useTarget(org) {
			r.forwardTargetWebhook(w, req, org, "/link")
			return
		}
	}
	r.Legacy.handleLink(w, req)
}

func (r *CutoverRouter) handleBotApprove(w http.ResponseWriter, req *http.Request) {
	state := req.URL.Query().Get("state")
	if org, ok := r.resolveStateOrg(state); ok {
		unlock := r.rlock(org)
		defer unlock()
		if r.useTarget(org) {
			r.forwardTargetWebhook(w, req, org, "/bots/approve")
			return
		}
	}
	r.Legacy.handleBotApprove(w, req)
}

func (r *CutoverRouter) routeOrgHTTP(method string, fn func(*Ext, http.ResponseWriter, *http.Request, extensions.Caller)) func(http.ResponseWriter, *http.Request, extensions.Caller) {
	return func(w http.ResponseWriter, req *http.Request, c extensions.Caller) {
		unlock := r.rlock(c.Org)
		defer unlock()
		if r.useTarget(c.Org) {
			if r.TargetExt != nil {
				fn(r.TargetExt, w, req, c)
				return
			}
			if r.Target != nil {
				r.Target.CallMethod(w, req, c, method)
				return
			}
		}
		fn(r.Legacy, w, req, c)
	}
}

func (r *CutoverRouter) handleReadRoute(w http.ResponseWriter, req *http.Request, c extensions.Caller) {
	unlock := r.rlock(c.Org)
	defer unlock()
	if r.useTarget(c.Org) && r.Target != nil {
		r.Target.CallMethod(w, req, c, "read")
		return
	}
	r.Legacy.handleRead(w, req, c)
}

func (r *CutoverRouter) handleAPIRoute(w http.ResponseWriter, req *http.Request, c extensions.Caller) {
	unlock := r.rlock(c.Org)
	defer unlock()
	if r.useTarget(c.Org) && r.Target != nil {
		r.Target.CallMethod(w, req, c, "api")
		return
	}
	r.Legacy.handleAPI(w, req, c)
}

func (r *CutoverRouter) Send(ctx context.Context, c extensions.Caller, target, text, from, replyTo string) (pool.SendResult, *pool.Error) {
	unlock := r.rlock(c.Org)
	defer unlock()
	if r.useTarget(c.Org) && r.Target != nil {
		return r.Target.Send(ctx, c, target, text, from, replyTo)
	}
	return r.Legacy.Send(ctx, c, target, text, from, replyTo)
}

func (r *CutoverRouter) HandleMethod(w http.ResponseWriter, req *http.Request, c extensions.Caller, method string) bool {
	unlock := r.rlock(c.Org)
	defer unlock()
	if r.useTarget(c.Org) && r.Target != nil {
		return r.Target.CallMethod(w, req, c, method)
	}
	return r.Legacy.HandleMethod(w, req, c, method)
}

func (r *CutoverRouter) CallTool(ctx context.Context, c extensions.Caller, tool string, args json.RawMessage) (string, error) {
	unlock := r.rlock(c.Org)
	defer unlock()
	if r.useTarget(c.Org) && r.Target != nil {
		return r.Target.CallTool(ctx, c, tool, args)
	}
	return r.Legacy.CallTool(ctx, c, tool, args)
}

func (r *CutoverRouter) HandleCommand(ctx context.Context, req extensions.CommandRequest) (extensions.CommandResponse, error) {
	org := req.Org
	if org == "" {
		org = req.Caller.Org
	}
	unlock := r.rlock(org)
	defer unlock()
	if r.useTarget(org) && r.Target != nil {
		return r.Target.RunCommand(ctx, req)
	}
	return r.Legacy.HandleCommand(ctx, req)
}

func (r *CutoverRouter) Summary(ctx context.Context, org string) extensions.Summary {
	unlock := r.rlock(org)
	defer unlock()
	if r.useTarget(org) && r.Target != nil {
		if s, ok := r.Target.Summary(ctx, org); ok {
			return s
		}
	}
	return r.Legacy.Summary(ctx, org)
}

func (r *CutoverRouter) Disconnect(ctx context.Context, org string) (bool, error) {
	unlock := r.rlock(org)
	defer unlock()
	if r.useTarget(org) && r.Target != nil {
		return r.Target.Disconnect(ctx, org)
	}
	return r.Legacy.Disconnect(ctx, org)
}

func (r *CutoverRouter) ConnectURL(org, state string) (string, bool) {
	unlock := r.rlock(org)
	defer unlock()
	if r.useTarget(org) && r.Target != nil {
		return r.Target.ConnectURL(context.Background(), org, state)
	}
	return r.Legacy.ConnectURL(org, state)
}

func (r *CutoverRouter) FinishConnect(req *http.Request, org, by, code string) error {
	unlock := r.rlock(org)
	defer unlock()
	if r.useTarget(org) && r.Target != nil {
		return r.Target.FinishConnect(req, org, by, code, "")
	}
	return r.Legacy.FinishConnect(req, org, by, code)
}

func (r *CutoverRouter) SetupForm(ctx context.Context, org, by string, values map[string]string) error {
	unlock := r.rlock(org)
	defer unlock()
	if r.useTarget(org) && r.Target != nil {
		return r.Target.SetupForm(ctx, org, by, values)
	}
	return r.Legacy.SetupForm(ctx, org, by, values)
}

func (r *CutoverRouter) SetIcon(ctx context.Context, org, app string, image []byte) error {
	unlock := r.rlock(org)
	defer unlock()
	if r.useTarget(org) && r.Target != nil {
		return r.Target.SetIcon(ctx, org, app, image)
	}
	return r.Legacy.SetIcon(ctx, org, app, image)
}

func (r *CutoverRouter) SetAgentIcon(ctx context.Context, org, agent, app string, image []byte) error {
	unlock := r.rlock(org)
	defer unlock()
	if r.useTarget(org) && r.Target != nil {
		return r.Target.SetAgentIcon(ctx, org, agent, app, image)
	}
	return r.Legacy.SetAgentIcon(ctx, org, agent, app, image)
}

func (r *CutoverRouter) Apps(ctx context.Context, org, agent string) extensions.AgentSource {
	unlock := r.rlock(org)
	defer unlock()
	if r.useTarget(org) {
		if r.TargetExt != nil {
			return r.TargetExt.Apps(ctx, org, agent)
		}
		if r.TargetExtra != nil {
			return r.TargetExtra.Apps(ctx, org, agent)
		}
	}
	return r.Legacy.Apps(ctx, org, agent)
}

func (r *CutoverRouter) AddApp(ctx context.Context, org, by, agent, name string) (extensions.App, error) {
	unlock := r.rlock(org)
	defer unlock()
	if r.useTarget(org) {
		if r.TargetExt != nil {
			return r.TargetExt.AddApp(ctx, org, by, agent, name)
		}
		if r.TargetExtra != nil {
			return r.TargetExtra.AddApp(ctx, org, by, agent, name)
		}
	}
	return r.Legacy.AddApp(ctx, org, by, agent, name)
}

func (r *CutoverRouter) RemoveApp(ctx context.Context, org, agent, name string) error {
	unlock := r.rlock(org)
	defer unlock()
	if r.useTarget(org) {
		if r.TargetExt != nil {
			return r.TargetExt.RemoveApp(ctx, org, agent, name)
		}
		if r.TargetExtra != nil {
			return r.TargetExtra.RemoveApp(ctx, org, agent, name)
		}
	}
	return r.Legacy.RemoveApp(ctx, org, agent, name)
}

func (r *CutoverRouter) RemoveApps(ctx context.Context, org, agent string) error {
	unlock := r.rlock(org)
	defer unlock()
	if r.useTarget(org) {
		if r.TargetExt != nil {
			return r.TargetExt.RemoveApps(ctx, org, agent)
		}
		if r.TargetExtra != nil {
			return r.TargetExtra.RemoveApps(ctx, org, agent)
		}
	}
	return r.Legacy.RemoveApps(ctx, org, agent)
}

func (r *CutoverRouter) Places(ctx context.Context, org string, names []string) ([]string, error) {
	unlock := r.rlock(org)
	defer unlock()
	if r.useTarget(org) {
		if r.TargetExt != nil {
			return r.TargetExt.Places(ctx, org, names)
		}
		if r.TargetExtra != nil {
			return r.TargetExtra.Places(ctx, org, names)
		}
	}
	return r.Legacy.Places(ctx, org, names)
}

func (r *CutoverRouter) Attachment(ctx context.Context, org, agent string, a pool.Attachment) (extensions.File, error) {
	unlock := r.rlock(org)
	defer unlock()
	if r.useTarget(org) {
		if r.TargetExt != nil {
			return r.TargetExt.Attachment(ctx, org, agent, a)
		}
		if r.TargetExtra != nil {
			return r.TargetExtra.Attachment(ctx, org, agent, a)
		}
	}
	return r.Legacy.Attachment(ctx, org, agent, a)
}

func (r *CutoverRouter) Receipts(ctx context.Context, org string, rs []extensions.Receipt) {
	unlock := r.rlock(org)
	defer unlock()
	if r.useTarget(org) {
		if r.TargetExt != nil {
			r.TargetExt.Receipts(ctx, org, rs)
			return
		}
		if r.TargetExtra != nil {
			r.TargetExtra.Receipts(ctx, org, rs)
			return
		}
	}
	r.Legacy.Receipts(ctx, org, rs)
}
