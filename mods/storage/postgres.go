package storage

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/modkit"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Schema is trusted code supplied by the distribution, never by an RPC.
// Each statement takes one JSONB parameter and returns one JSON column per row.
type Schema struct {
	Mod        string
	Migrations []string
	Statements map[string]string
}

type postgres struct {
	namespace string
	pool      *pgxpool.Pool
	schemas   map[string]Schema
	table     string
}

// Postgres creates one storage definition per host. Use the host's namespace.
// Installation opens the pool and migrates all registered schemas before use.
func Postgres(url, namespace string, schemas ...Schema) modkit.Definition {
	p := &postgres{namespace: namespace, schemas: make(map[string]Schema), table: schemaName(namespace, "storage") + ".kv"}
	for _, s := range schemas {
		p.schemas[s.Mod] = Schema{s.Mod, slices.Clone(s.Migrations), maps.Clone(s.Statements)}
	}
	d := definition(p)
	d.Version = "1.1.0"
	d.Description = "Persistent private values and named relational queries"
	d.Methods["query"] = modkit.Handle("Run one registered statement", p.query)
	d.Methods["transaction"] = modkit.Handle("Run registered statements atomically", p.transaction)
	d.Start = func(ctx context.Context) error {
		if namespace == "" || strings.TrimSpace(url) == "" || len(p.schemas) != len(schemas) {
			return errors.New("storage requires a database URL, namespace and distinct schema owners")
		}
		for name, s := range p.schemas {
			if name == "" || name == "storage" {
				return errors.New("invalid storage schema owner")
			}
			for key, sql := range s.Statements {
				if key == "" || strings.TrimSpace(sql) == "" {
					return errors.New("empty statement name or SQL")
				}
			}
		}
		cfg, err := pgxpool.ParseConfig(url)
		if err != nil {
			return errors.New("invalid storage database configuration")
		}
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		p.pool, err = pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			return err
		}
		return p.migrate(ctx)
	}
	d.Stop = func() error {
		if p.pool != nil {
			p.pool.Close()
		}
		return nil
	}
	return d
}

func (p *postgres) owner(ctx modkit.Context) (string, error) {
	k, err := private(ctx, "")
	if err != nil {
		return "", err
	}
	if k.owner.Namespace != p.namespace || k.owner.ID == "" {
		return "", denied()
	}
	return k.owner.ID, nil
}

func denied() error { return &modkit.Error{Code: "denied", Message: "storage operation unavailable"} }

func (p *postgres) get(ctx modkit.Context, q lookup) (record, error) {
	owner, err := p.owner(ctx)
	if err != nil {
		return record{}, err
	}
	var r record
	err = p.pool.QueryRow(ctx, "SELECT value,revision FROM "+p.table+" WHERE owner=$1 AND key=$2", owner, q.Key).Scan(&r.Value, &r.Revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return record{}, nil
	}
	return r, err
}

func (p *postgres) set(ctx modkit.Context, q write) (string, error) {
	owner, err := p.owner(ctx)
	if err != nil {
		return "", err
	}
	rev := rand.Text()
	_, err = p.pool.Exec(ctx, "INSERT INTO "+p.table+` (owner,key,value,revision) VALUES ($1,$2,$3,$4)
 ON CONFLICT (owner,key) DO UPDATE SET value=excluded.value, revision=excluded.revision`, owner, q.Key, q.Value, rev)
	return rev, err
}

func (p *postgres) cas(ctx modkit.Context, q swap) (bool, error) {
	owner, err := p.owner(ctx)
	if err != nil {
		return false, err
	}
	if q.Expected == "" {
		tag, err := p.pool.Exec(ctx, "INSERT INTO "+p.table+" (owner,key,value,revision) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING", owner, q.Key, q.Value, rand.Text())
		return tag.RowsAffected() == 1, err
	}
	tag, err := p.pool.Exec(ctx, "UPDATE "+p.table+" SET value=$3,revision=$4 WHERE owner=$1 AND key=$2 AND revision=$5", owner, q.Key, q.Value, rand.Text(), q.Expected)
	return tag.RowsAffected() == 1, err
}

func (p *postgres) remove(ctx modkit.Context, q lookup) (bool, error) {
	owner, err := p.owner(ctx)
	if err != nil {
		return false, err
	}
	tag, err := p.pool.Exec(ctx, "DELETE FROM "+p.table+" WHERE owner=$1 AND key=$2", owner, q.Key)
	return tag.RowsAffected() == 1, err
}

func (p *postgres) list(ctx modkit.Context, q query) ([]string, error) {
	owner, err := p.owner(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := p.pool.Query(ctx, "SELECT key FROM "+p.table+` WHERE owner=$1 AND starts_with(key,$2) ORDER BY key COLLATE "C"`, owner, q.Prefix)
	if err != nil {
		return nil, err
	}
	budget := resultLimit
	return collect[string](rows, &budget)
}

// Bound results while reading, so an oversized RETURNING rolls back before
// commit. Allow for JSON array separators and escaping on the wire.
const resultLimit = 1 << 20

func collect[T any](rows pgx.Rows, budget *int) ([]T, error) {
	*budget -= 2
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (T, error) {
		v, err := pgx.RowTo[T](row)
		if err != nil {
			return v, err
		}
		data, err := json.Marshal(v)
		if err != nil {
			return v, err
		}
		*budget -= len(data) + 1
		if *budget < 0 {
			return v, &modkit.Error{Code: "too_large", Message: "storage result exceeds 1 MiB"}
		}
		return v, nil
	})
}

type statement struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}
type batch struct {
	Statements []statement `json:"statements"`
}

func (p *postgres) query(ctx modkit.Context, q statement) ([]json.RawMessage, error) {
	results, err := p.transaction(ctx, batch{[]statement{q}})
	if err != nil {
		return nil, err
	}
	return results[0], nil
}

func (p *postgres) transaction(ctx modkit.Context, q batch) ([][]json.RawMessage, error) {
	owner, err := p.owner(ctx)
	if err != nil {
		return nil, err
	}
	if len(q.Statements) == 0 || len(q.Statements) > 64 {
		return nil, &modkit.Error{Code: "invalid_input", Message: "expected 1 to 64 statements"}
	}
	sql := p.schemas[owner].Statements
	for _, s := range q.Statements {
		if sql[s.Name] == "" {
			return nil, denied()
		}
	}
	results := make([][]json.RawMessage, len(q.Statements))
	err = pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL search_path TO "+schemaName(p.namespace, owner)+", pg_temp"); err != nil {
			return err
		}
		budget := resultLimit - 2 - len(q.Statements)
		for i, s := range q.Statements {
			rows, err := tx.Query(ctx, sql[s.Name], pgx.QueryExecModeDescribeExec, s.Args)
			if err != nil {
				return err
			}
			results[i], err = collect[json.RawMessage](rows, &budget)
			if err != nil {
				return err
			}
		}
		return nil
	})
	// Report a constraint conflict without exposing SQL, table names or values.
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return nil, &modkit.Error{Code: "conflict", Message: "duplicate value"}
	}
	if err != nil {
		return nil, err
	}
	return results, nil
}
