package storage

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

const createKV = `CREATE TABLE kv (
 owner text NOT NULL, key text NOT NULL, value json NOT NULL, revision text NOT NULL,
 PRIMARY KEY (owner,key)
)`

// SchemaName returns the fixed identifier for trusted host composition.
// Only the distribution selects the namespace and mod, never wire input.
func SchemaName(namespace, owner string) string { return schemaName(namespace, owner) }

// Fixed-size lowercase identifiers fit PostgreSQL's 63 byte limit. Length
// framing keeps different namespace/owner pairs distinct even with separators.
func schemaName(namespace, owner string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%s%s", len(namespace), namespace, owner)))
	return fmt.Sprintf("cdrop_%x", sum[:24])
}

func (p *postgres) migrate(ctx context.Context) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		// Serialize simultaneous starts of the same organization across replicas.
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", p.table); err != nil {
			return err
		}
		if err := migrate(ctx, tx, schemaName(p.namespace, "storage"), []string{createKV}); err != nil {
			return fmt.Errorf("storage: %w", err)
		}
		for _, name := range slices.Sorted(maps.Keys(p.schemas)) {
			if err := migrate(ctx, tx, schemaName(p.namespace, name), p.schemas[name].Migrations); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		return nil
	})
}

func migrate(ctx context.Context, tx pgx.Tx, schema string, migrations []string) error {
	if _, err := tx.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+schema+"; SET LOCAL search_path TO "+schema+`, pg_temp;
 CREATE TABLE IF NOT EXISTS _cdrop_migrations (version integer PRIMARY KEY, checksum text NOT NULL)`); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, "SELECT version,checksum FROM _cdrop_migrations ORDER BY version", pgx.QueryExecModeDescribeExec)
	if err != nil {
		return err
	}
	type applied struct {
		version  int
		checksum string
	}
	history, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (applied, error) {
		var a applied
		err := row.Scan(&a.version, &a.checksum)
		return a, err
	})
	if err != nil {
		return err
	}
	if len(history) > len(migrations) {
		return fmt.Errorf("missing migration %d", len(migrations)+1)
	}
	for i, sql := range migrations {
		checksum := fmt.Sprintf("%x", sha256.Sum256([]byte(sql)))
		if i < len(history) {
			if history[i] != (applied{i + 1, checksum}) {
				return fmt.Errorf("migration %d changed", i+1)
			}
			continue
		}
		if strings.TrimSpace(sql) == "" {
			return fmt.Errorf("empty migration %d", i+1)
		}
		if _, err := tx.Exec(ctx, sql); err != nil {
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.Exec(ctx, "INSERT INTO _cdrop_migrations VALUES ($1,$2)", pgx.QueryExecModeDescribeExec, i+1, checksum); err != nil {
			return err
		}
	}
	return nil
}
