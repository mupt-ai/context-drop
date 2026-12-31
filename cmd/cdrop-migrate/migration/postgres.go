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
	"contextdrop.dev/context-drop/mods/files"
	"contextdrop.dev/context-drop/mods/groups"
	groupapi "contextdrop.dev/context-drop/mods/groups/api"
	"contextdrop.dev/context-drop/mods/hires"
	"contextdrop.dev/context-drop/mods/messages"
	directory "contextdrop.dev/context-drop/mods/people"
	peopleapi "contextdrop.dev/context-drop/mods/people/api"
	store "contextdrop.dev/context-drop/mods/storage"

	"github.com/jackc/pgx/v5"
)

type Options struct {
	Org, Socket, Database  string
	Apply, ArchiveJournals bool
}

type Counts struct {
	Inserts   int `json:"inserts"`
	Unchanged int `json:"unchanged"`
}
type Report struct {
	Domains   map[string]Counts `json:"domains"`
	Excluded  *Excluded         `json:"excluded,omitempty"`
	Org       string            `json:"org"`
	Applied   bool              `json:"applied"`
	Inserts   int               `json:"inserts"`
	Unchanged int               `json:"unchanged"`
}

var dbName = regexp.MustCompile("^[a-zA-Z0-9_-]{1,63}$")

// Run validates the whole source before opening a local connection. Only apply
// starts storage, since its startup migrations commit independently of imports.
func Run(ctx context.Context, r io.Reader, o Options) (Report, error) {
	manifest, err := parse(r, o.Org)
	if err != nil {
		return Report{}, err
	}
	if manifest.Domains.Journals != nil && !o.ArchiveJournals {
		return Report{}, errors.New("journals require explicit --archive-journals")
	}
	batches, err := manifest.batches()
	if err != nil {
		return Report{}, err
	}
	if !filepath.IsAbs(o.Socket) || strings.ContainsAny(o.Socket, ",\x00") || !dbName.MatchString(o.Database) {
		return Report{}, errors.New("specify a local socket directory and target database")
	}
	dsn := "postgres:///" + o.Database + "?host=" + url.QueryEscape(o.Socket) + "&port=5432&sslmode=disable&passfile=/dev/null&connect_timeout=5"
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return Report{}, errors.New("cannot connect to target database")
	}
	defer conn.Close(context.Background())
	report, err := inspect(ctx, conn, batches, manifest, false)
	if err != nil || !o.Apply {
		return report, err
	}

	// Let storage verify and install the native migrations. No RPC is exposed.
	// A single offline transaction then spans the independent module schemas.
	relay := core.New(core.Config{})
	defer relay.Close()
	host := modkit.NewHost(relay, "org")
	defer host.Close()
	var schemas []store.Schema
	for _, b := range batches {
		schemas = append(schemas, b.schema)
	}
	if err := host.Install(store.Postgres(dsn, "org", schemas...)); err != nil {
		return Report{}, errors.New("cannot initialize storage or verify migrations")
	}
	return inspect(ctx, conn, batches, manifest, true)
}

// All identifiers and SQL fragments are constants owned by the importer.
type batch struct {
	schema                      store.Schema
	source, match, equal, write string
	args                        []byte
	size                        int
}

func makeBatches(people []peopleapi.Person, rosters []groupapi.Group, workers []Hire, history []dm, attachments []attachment, archive []record, journals []archivedJournal) ([]batch, error) {
	var batches []batch
	for _, spec := range []struct {
		name                         string
		migrations                   []string
		rows                         any
		size                         int
		columns, match, equal, write string
	}{
		{"migration", []string{`CREATE TABLE migration (id boolean PRIMARY KEY CHECK(id), org text NOT NULL)`}, nil, 0, "", "", "", ""},
		{"people", directory.Migrations(), people, len(people),
			"id uuid,name text,email text,created_at timestamptz,updated_at timestamptz",
			"p.id=i.id OR lower(p.email)=i.email",
			`p.id=i.id AND p.name=i.name AND p.email=i.email AND p.avatar_url IS NULL
 AND p.created_at=i.created_at AND p.updated_at=i.updated_at
 AND EXISTS (SELECT FROM imported a WHERE a.id=i.id AND a.email=i.email)`,
			`, added AS (INSERT INTO people(id,name,email,created_at,updated_at) SELECT * FROM missing RETURNING id,email)
 INSERT INTO imported SELECT * FROM added`},
		{"groups", groups.Migrations(), rosters, len(rosters),
			"id uuid,name text,owner text,members text[]", "p.id=i.id",
			"p.name=i.name AND p.owner=i.owner AND p.members=i.members",
			"INSERT INTO groups(id,name,owner,members) SELECT * FROM missing"},
		{"hires", hires.Migrations(), workers, len(workers),
			"session uuid,name text,owner text,model text,instructions text,memory text", "p.id=i.session",
			`p.name=i.name AND p.owner=i.owner AND p.model=i.model AND p.instructions=i.instructions AND p.memory=i.memory
 AND p.state='paused' AND p.delegate='' AND p.submitted=0 AND p.revision=0 AND p.lease IS NULL
 AND p.attempts=0 AND p.lease_limit IS NULL AND p.worker_credential IS NULL`,
			`INSERT INTO hires(id,name,owner,model,instructions,memory,state) SELECT *, 'paused' FROM missing`},
		{"messages", messages.Migrations(), history, len(history),
			"id uuid,sender text,recipient text,body text,created_at timestamptz,read_at timestamptz,kind text,parent_id uuid,depth int,replies int,reply_limit int", "p.id=i.id",
			`p.kind=i.kind AND p."from"=i.sender AND p.invoker=i.sender AND p."to"=i.recipient AND p.body=i.body
 AND p.created_at=i.created_at AND p.read_at IS NOT DISTINCT FROM i.read_at
 AND p.delivered_at IS NULL AND p.parent_id IS NOT DISTINCT FROM i.parent_id AND p.depth=i.depth AND p.max_replies=i.reply_limit AND p.reply_count=i.replies`,
			`INSERT INTO messages(id,kind,"from",invoker,"to",body,created_at,read_at,parent_id,depth,reply_count,max_replies)
 SELECT id,kind,sender,sender,recipient,body,created_at,read_at,parent_id,depth,replies,reply_limit FROM missing ORDER BY created_at,ordinality`},
		{"files", files.Migrations(), attachments, len(attachments),
			"id uuid,name text,owner text,recipient text,data text,sha256 text,created_at timestamptz", "p.id=i.id",
			`p.name=i.name AND p.owner=i.owner AND p.recipient=i.recipient AND p.readers=ARRAY[i.recipient]
 AND p.content=decode(i.data,'base64') AND p.sha256=i.sha256 AND p.created_at=i.created_at`,
			`INSERT INTO attachments(id,name,owner,recipient,readers,content,sha256,created_at)
 SELECT id,name,owner,recipient,ARRAY[recipient],decode(data,'base64'),sha256,created_at FROM missing`},
		{"journals", []string{`CREATE TABLE journals(
 org text NOT NULL, session text NOT NULL, source_name text NOT NULL, scope text NOT NULL,
 principal text NOT NULL, entries jsonb NOT NULL, hire_id uuid NOT NULL, person text NOT NULL,
 PRIMARY KEY(org,session,scope))`}, journals, len(journals),
			"org text,session text,source_name text,scope text,principal text,entries jsonb,hire_id uuid,person text",
			"p.org=i.org AND p.session=i.session AND p.scope=i.scope",
			"p.source_name=i.source_name AND p.principal=i.principal AND p.entries=i.entries AND p.hire_id=i.hire_id AND p.person=i.person",
			"INSERT INTO journals(org,session,source_name,scope,principal,entries,hire_id,person) SELECT * FROM missing"},
		{"provenance", []string{`CREATE TABLE provenance(id uuid PRIMARY KEY, kind text NOT NULL, aliases text[], thread text, files uuid[])`}, archive, len(archive),
			"id uuid,kind text,aliases text[],thread text,files uuid[]", "p.id=i.id",
			`p.kind=i.kind AND p.aliases IS NOT DISTINCT FROM i.aliases AND p.thread IS NOT DISTINCT FROM i.thread AND p.files IS NOT DISTINCT FROM i.files`,
			"INSERT INTO provenance(id,kind,aliases,thread,files) SELECT * FROM missing"},
	} {
		b := batch{schema: store.Schema{Mod: spec.name, Migrations: spec.migrations}, match: spec.match, equal: spec.equal, write: spec.write}
		if spec.rows != nil {
			if spec.size == 0 {
				continue
			}
			args, err := json.Marshal(spec.rows)
			if err != nil {
				return nil, errors.New("cannot encode input")
			}
			b.size = spec.size
			b.args = args
			b.source = "WITH incoming AS (SELECT * FROM jsonb_to_recordset($1::jsonb) AS i(" + spec.columns + ")) "
			if spec.name == "messages" {
				b.source = "WITH incoming AS (SELECT * FROM ROWS FROM(jsonb_to_recordset($1::jsonb) AS (" + spec.columns + ")) WITH ORDINALITY) "
			}
		}
		batches = append(batches, b)
	}
	return batches, nil
}

// Mirror storage.schemaName for the native distribution's fixed namespace.
func schemaName(mod string) string {
	sum := sha256.Sum256([]byte("3:org" + mod))
	return fmt.Sprintf("cdrop_%x", sum[:24])
}

func inspect(ctx context.Context, conn *pgx.Conn, batches []batch, m *Manifest, apply bool) (Report, error) {
	opts := pgx.TxOptions{AccessMode: pgx.ReadOnly, IsoLevel: pgx.RepeatableRead}
	if apply {
		opts = pgx.TxOptions{IsoLevel: pgx.Serializable}
	}
	report := Report{Org: m.Org, Applied: apply, Domains: map[string]Counts{}, Excluded: m.Excluded}
	failed := errors.New("cannot inspect target database or schema")
	if apply {
		failed = errors.New("import failed; verify target with a dry run")
	}
	if m.Version == 2 {
		for _, name := range []string{"groups", "messages", "hires"} {
			report.Domains[name] = Counts{}
		}
	}
	var conflict error
	err := pgx.BeginTxFunc(ctx, conn, opts, func(tx pgx.Tx) error {
		for _, b := range batches {
			name := b.schema.Mod
			table := name
			if name == "files" {
				table = "attachments"
			}
			schema := schemaName(name)
			var exists bool
			if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM pg_namespace WHERE nspname=$1)", schema).Scan(&exists); err != nil {
				return err
			}
			if apply && !exists {
				return failed
			}
			if exists {
				if _, err := tx.Exec(ctx, "SET LOCAL search_path TO "+schema+", pg_temp"); err != nil {
					return err
				}
			}
			if name == "migration" {
				if !exists {
					continue
				}
				if apply {
					if _, err := tx.Exec(ctx, "INSERT INTO migration VALUES(true,$1) ON CONFLICT DO NOTHING", m.Org); err != nil {
						return err
					}
				}
				var mismatch bool
				if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM migration WHERE org<>$1)", m.Org).Scan(&mismatch); err != nil {
					return err
				}
				if mismatch {
					conflict = errors.New("org conflict: database already bound to another source")
					return conflict
				}
				continue
			}
			var matches, same int
			if exists {
				// Preflight runs before storage migrations. Only the previous
				// hires schema may omit the v4 checks. Apply always checks them.
				if name == "hires" {
					var previous, beforeFeed bool
					if !apply {
						err := tx.QueryRow(ctx, `SELECT array_agg(version ORDER BY version)=ARRAY[1,2,3]
                        AND NOT EXISTS(SELECT FROM pg_attribute WHERE attrelid='hires'::regclass
                         AND attname IN ('tools','tool_epoch','delegate_epoch','delegate_memory','delegate_revision')
                         AND NOT attisdropped),
                        array_agg(version ORDER BY version) IN (ARRAY[1,2,3],ARRAY[1,2,3,4])
                        AND NOT EXISTS(SELECT FROM pg_attribute WHERE attrelid='hires'::regclass
                         AND attname='subscription' AND NOT attisdropped) FROM _cdrop_migrations`).Scan(&previous, &beforeFeed)
						if err != nil {
							return err
						}
					}
					if !beforeFeed {
						b.equal += " AND p.subscription IS NULL"
					}
					if !previous {
						b.equal += `
 AND p.tools='[]' AND p.tool_epoch=0 AND p.delegate_epoch=0 AND p.delegate_memory='' AND p.delegate_revision=0`
					}
				}
				query := b.source + "SELECT count(*),count(*) FILTER (WHERE " + b.equal + ") FROM incoming i JOIN " + table + " p ON " + b.match
				if err := tx.QueryRow(ctx, query, b.args).Scan(&matches, &same); err != nil {
					return err
				}
				if matches != same {
					conflict = fmt.Errorf("%s conflict: existing data differs", name)
					return conflict
				}
			}
			counts := Counts{b.size - same, same}
			report.Domains[name] = counts
			report.Inserts += counts.Inserts
			report.Unchanged += same
			if apply && counts.Inserts > 0 {
				query := b.source + ", missing AS (SELECT i.* FROM incoming i WHERE NOT EXISTS (SELECT FROM " + table + " p WHERE " + b.match + ")) " + b.write
				tag, err := tx.Exec(ctx, query, b.args)
				if err != nil {
					return err
				}
				if tag.RowsAffected() != int64(counts.Inserts) {
					return failed
				}
			}
		}
		return nil
	})
	if conflict != nil {
		return Report{}, conflict
	}
	if err != nil {
		return Report{}, failed
	}
	return report, nil
}
