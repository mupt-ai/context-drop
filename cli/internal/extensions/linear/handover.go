package linear

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/extensions"
)

// HandoverResult summarizes a state handover from the core database into Linear's own database.
type HandoverResult struct {
	Imported []string `json:"imported,omitempty"`
	Skipped  []string `json:"skipped,omitempty"`
	Purged   []string `json:"purged,omitempty"`
}

// ImportOrgFromCore imports one org's existing Linear connection and active routes from the core DB's
// extension_state table, decrypting tokens with legacyKey (the old CONTEXT_DROP_TOKEN_KEY) and
// re-sealing them under this Store's own sealing key.
//
// It is idempotent: if this store already holds a row for org, it returns (false, nil) without
// overwriting it. The core DB is never modified by ImportOrgFromCore; call PurgeCoreOrg after
// verifying the extension is serving the org.
func (s *Store) ImportOrgFromCore(ctx context.Context, coreDB *db.DB, legacyKey, org string) (bool, error) {
	if coreDB == nil {
		return false, errors.New("nil core database")
	}
	if org == "" {
		return false, errors.New("org is required")
	}
	exists, err := s.HasOrgRow(org)
	if err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}

	var raw string
	err = coreDB.QueryRowContext(ctx, `SELECT data FROM extension_state WHERE name = ? AND org = ?`, Name, org).Scan(&raw)
	if db.NoRows(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read core linear state for %s: %w", org, err)
	}

	var st state
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return false, fmt.Errorf("decode core linear state for %s: %w", org, err)
	}

	legacy := NewSealer(legacyKey)
	for i := range st.Installs {
		if err := resealInstall(&st.Installs[i], legacy, s.sealer); err != nil {
			return false, fmt.Errorf("reseal linear credentials for %s: %w", org, err)
		}
	}

	// Keep active routes (within 30-day TTL); drop expired ones.
	now := time.Now().UTC()
	st.Routes = slices.DeleteFunc(st.Routes, func(r Route) bool {
		return now.Sub(r.At) > routeTTL
	})

	encoded, err := json.Marshal(st)
	if err != nil {
		return false, err
	}

	var inserted bool
	err = s.db.InTx(ctx, func(tx *db.Tx) error {
		res, err := tx.Exec(
			`INSERT INTO linear_state (org, data, handed_over_at) VALUES (?, ?, ?) ON CONFLICT (org) DO NOTHING`,
			org, string(encoded), now.UnixMilli(),
		)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		for _, in := range st.Installs {
			if in.LinearOrg == "" {
				continue
			}
			if _, err := tx.Exec(`INSERT INTO linear_keys (linear_org, org) VALUES (?, ?) ON CONFLICT (linear_org) DO NOTHING`, in.LinearOrg, org); err != nil {
				return err
			}
			var owner string
			if err := tx.QueryRow(`SELECT org FROM linear_keys WHERE linear_org = ?`, in.LinearOrg).Scan(&owner); err != nil {
				return err
			}
			if owner != org {
				return fmt.Errorf("workspace %s: %w", in.LinearOrg, extensions.ErrTaken)
			}
		}
		inserted = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("write handed-over linear state for %s: %w", org, err)
	}
	return inserted, nil
}

// ImportAllFromCore imports every org present in coreDB's extension_state for "linear" into this store.
func (s *Store) ImportAllFromCore(ctx context.Context, coreDB *db.DB, legacyKey string) (HandoverResult, error) {
	if coreDB == nil {
		return HandoverResult{}, errors.New("nil core database")
	}
	rows, err := coreDB.QueryContext(ctx, `SELECT org FROM extension_state WHERE name = ? ORDER BY org`, Name)
	if err != nil {
		return HandoverResult{}, fmt.Errorf("list core linear orgs: %w", err)
	}
	var orgs []string
	for rows.Next() {
		var org string
		if err := rows.Scan(&org); err != nil {
			rows.Close()
			return HandoverResult{}, err
		}
		orgs = append(orgs, org)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return HandoverResult{}, err
	}

	var res HandoverResult
	for _, org := range orgs {
		imported, err := s.ImportOrgFromCore(ctx, coreDB, legacyKey, org)
		if err != nil {
			return res, err
		}
		if imported {
			res.Imported = append(res.Imported, org)
		} else {
			res.Skipped = append(res.Skipped, org)
		}
	}
	return res, nil
}

// PurgeCoreOrg removes org's legacy Linear rows from coreDB after verifying that this store
// already holds handed-over state for org. It refuses to delete core state unless this store
// received the org via handover.
func (s *Store) PurgeCoreOrg(ctx context.Context, coreDB *db.DB, org string) error {
	if coreDB == nil {
		return errors.New("nil core database")
	}
	handedOver, err := s.IsHandedOver(org)
	if err != nil {
		return err
	}
	if !handedOver {
		return fmt.Errorf("refusing to remove core linear state for %s: not handed over to linear store", org)
	}
	return coreDB.InTx(ctx, func(tx *db.Tx) error {
		if _, err := tx.Exec(`DELETE FROM extension_state WHERE name = ? AND org = ?`, Name, org); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM extension_keys WHERE name = ? AND org = ?`, Name, org); err != nil {
			return err
		}
		return nil
	})
}

// TakeOverOrg imports org from coreDB into this store and, when purgeCore is true, removes
// the legacy rows from coreDB only if this call actually imported org's state.
func (s *Store) TakeOverOrg(ctx context.Context, coreDB *db.DB, legacyKey, org string, purgeCore bool) (bool, error) {
	imported, err := s.ImportOrgFromCore(ctx, coreDB, legacyKey, org)
	if err != nil {
		return false, err
	}
	if purgeCore && imported {
		if err := s.PurgeCoreOrg(ctx, coreDB, org); err != nil {
			return imported, err
		}
	}
	return imported, nil
}

// TakeOverAll imports every org from coreDB and, when purgeCore is true, purges legacy
// coreDB rows only for orgs actually imported by this call.
func (s *Store) TakeOverAll(ctx context.Context, coreDB *db.DB, legacyKey string, purgeCore bool) (HandoverResult, error) {
	res, err := s.ImportAllFromCore(ctx, coreDB, legacyKey)
	if err != nil {
		return res, err
	}
	if !purgeCore {
		return res, nil
	}
	for _, org := range res.Imported {
		if err := s.PurgeCoreOrg(ctx, coreDB, org); err != nil {
			return res, err
		}
		res.Purged = append(res.Purged, org)
	}
	return res, nil
}

func resealInstall(in *Install, from, to *Sealer) error {
	reseal := func(val *string) error {
		if *val == "" {
			return nil
		}
		plain, err := from.Unseal(*val)
		if err != nil {
			return err
		}
		sealed, err := to.Seal(plain)
		if err != nil {
			return err
		}
		*val = sealed
		return nil
	}
	for _, ptr := range []*string{&in.KeySealed, &in.SecretSealed, &in.TokenSealed, &in.RefreshSealed} {
		if err := reseal(ptr); err != nil {
			return err
		}
	}
	return nil
}
