package migration

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/modkit"
	directory "contextdrop.dev/context-drop/mods/people"
	people "contextdrop.dev/context-drop/mods/people/api"
	store "contextdrop.dev/context-drop/mods/storage"
	storage "contextdrop.dev/context-drop/mods/storage/api"
	"github.com/jackc/pgx/v5"
)

type Options struct {
	Org, Socket, Database string
	Apply                 bool
}

type Report struct {
	Org       string `json:"org"`
	Applied   bool   `json:"applied"`
	Inserts   int    `json:"inserts"`
	Unchanged int    `json:"unchanged"`
}

var dbName = regexp.MustCompile("^[a-zA-Z0-9_-]{1,63}$")

// Run validates the whole source before opening a local connection. Only apply
// starts storage, since its startup migrations commit independently of imports.
func Run(ctx context.Context, r io.Reader, o Options) (Report, error) {
	rows, err := profiles(r, o.Org)
	if err != nil {
		return Report{}, err
	}
	if !filepath.IsAbs(o.Socket) || strings.ContainsAny(o.Socket, ",\x00") || !dbName.MatchString(o.Database) {
		return Report{}, errors.New("specify a local socket directory and target database")
	}
	dsn := "postgres:///" + o.Database + "?host=" + url.QueryEscape(o.Socket) + "&port=5432&sslmode=disable&passfile=/dev/null&connect_timeout=5"
	args, err := json.Marshal(rows)
	if err != nil {
		return Report{}, errors.New("cannot encode people")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	unchanged, err := check(ctx, dsn, "org", args)
	if err != nil {
		return Report{}, err
	}
	report := Report{Org: o.Org, Applied: o.Apply, Inserts: len(rows) - unchanged, Unchanged: unchanged}
	if o.Apply {
		count, err := apply(ctx, dsn, "org", args)
		if err != nil {
			return Report{}, err
		}
		report.Inserts, report.Unchanged = count, len(rows)-count
	}
	return report, nil
}

const incoming = `WITH incoming AS (
 SELECT * FROM jsonb_to_recordset($1::jsonb)
 AS i(id uuid, name text, email text, created_at timestamptz, updated_at timestamptz)
) `

const identical = `p.id=i.id AND p.name=i.name AND p.email=i.email AND p.avatar_url IS NULL
 AND p.created_at=i.created_at AND p.updated_at=i.updated_at`

const inspect = incoming + `SELECT count(*),count(*) FILTER (WHERE ` + identical + `)
 FROM incoming i JOIN people p ON p.id=i.id OR p.email=i.email`

// Repeat the comparison inside the write statement. Changed profiles hit
// the primary key or email constraint and abort the whole transaction.
const insert = incoming + `, added AS (
 INSERT INTO people(id,name,email,created_at,updated_at)
 SELECT i.* FROM incoming i
 WHERE NOT EXISTS (SELECT FROM people p WHERE ` + identical + `)
 RETURNING id,email
), marked AS (INSERT INTO imported(id,email) SELECT * FROM added RETURNING id) SELECT to_jsonb(count(*)) FROM marked`

var conflict = errors.New("people conflict: target ID or email has different profile data")

func check(ctx context.Context, dsn, org string, args []byte) (int, error) {
	failed := errors.New("cannot inspect target database or people schema")
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return 0, failed
	}
	defer conn.Close(ctx)
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly, IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return 0, failed
	}
	defer tx.Rollback(ctx)
	// Mirror storage.schemaName only for read-only preflight. Storage owns all DDL and writes.
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%s%s", len(org), org, people.Name)))
	schema := fmt.Sprintf("cdrop_%x", sum[:24])
	var exists bool
	if tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM pg_namespace WHERE nspname=$1)", schema).Scan(&exists) != nil {
		return 0, failed
	}
	if !exists {
		return 0, nil
	}
	if _, err := tx.Exec(ctx, "SET LOCAL search_path TO "+schema+", pg_temp"); err != nil {
		return 0, failed
	}
	var matches, same int
	if tx.QueryRow(ctx, inspect, args).Scan(&matches, &same) != nil {
		return 0, failed
	}
	if matches != same {
		return 0, conflict
	}
	return same, nil
}

func apply(ctx context.Context, dsn, org string, args []byte) (int, error) {
	owner := core.Identity{Namespace: org, ID: people.Name, Provider: true}
	relay := core.New(core.Config{
		Limits: core.Limits{Bytes: 4 * maxBytes, Timeout: time.Minute},
		Authorize: func(_ context.Context, _ core.Identity, a core.Access) bool {
			return a.Caller == owner && (a.Name == "people.import" || a.Name == storage.TransactionMethod)
		},
	})
	defer relay.Close()
	host := modkit.NewHost(relay, org)
	defer host.Close()
	schema := store.Schema{Mod: people.Name, Migrations: directory.Migrations(), Statements: map[string]string{"import": insert}}
	if err := host.Install(store.Postgres(dsn, org, schema)); err != nil {
		return 0, errors.New("cannot initialize storage or verify migrations")
	}
	var count int
	err := relay.WithProvider(ctx, owner, "invoke", "people.import", func(call *core.Call) error {
		result, err := storage.Transaction(call, storage.Statement{Name: "import", Args: args})
		if err != nil {
			return err
		}
		if len(result) != 1 || len(result[0]) != 1 {
			return errors.New("unexpected import result")
		}
		return json.Unmarshal(result[0][0], &count)
	})
	if err != nil {
		var e *core.Error
		if errors.As(err, &e) && e.Code == "conflict" {
			return 0, conflict
		}
		return 0, errors.New("people import failed; verify target with a dry run")
	}
	return count, nil
}
