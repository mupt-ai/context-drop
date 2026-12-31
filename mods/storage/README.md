# Storage

Install one storage definition per host. The host namespace identifies an
organization. Use a stable ID so renaming the organization preserves its data.

```go
host := modkit.NewHost(relay, orgID)
db := storage.Postgres(os.Getenv("DATABASE_URL"), orgID, peopleSchema)
if err := host.Install(db, peopleMod); err != nil {
    return err
}
defer host.Close()
```

The storage mod owns a pgx pool for its lifetime. The database role needs
permission to create schemas and manage its own objects. Set `pool_max_conns`
in the connection URL to budget connections per host. Keep database credentials
on the server. The distribution chooses the backend explicitly. `storage.Mod()`
provides only in-memory key-value methods for local development and tests.

## Try persistence

Follow the [demo instructions](../../modkit/README.md#try-it-with-two-real-mods)
with `DATABASE_URL` set to a disposable development database. Add `-postgres`
to the `bin/modkit-demo` command. Stop and restart the process with the same
database. The next `bin/cdrop counter increment` continues the count. With
`-postgres`, missing configuration or a failed migration stops startup.

## Key-value storage

Both backends export `storage.get`, `storage.set`, `storage.delete`,
`storage.list` and `storage.cas`. The Postgres backend keeps a private schema
per namespace with a primary key on the calling provider ID and key. Keys use
literal prefix matching. An empty revision means absent. Use `cas` with the
revision returned by `get` to update atomically. See [counter](../counter/counter.go).

## Relational storage

Each mod owns its migrations and named statements. The distribution supplies
these to storage at startup. For example, a future people mod could provide
the following SQL.

```go
peopleSchema := storage.Schema{
    Mod: "people",
    Migrations: []string{
        `CREATE TABLE people (id uuid PRIMARY KEY, name text NOT NULL)`,
        `CREATE INDEX people_name ON people (name)`,
    },
    Statements: map[string]string{
        "create": `INSERT INTO people (id, name)
                   VALUES (gen_random_uuid(), $1::jsonb->>'name')
                   RETURNING to_jsonb(people)`,
        "find": `SELECT to_jsonb(p) FROM people p
                 WHERE id = ($1::jsonb->>'id')::uuid`,
    },
}
```

Require storage version `1.1.0` and declare `storage.query` or
`storage.transaction` in the calling mod's permissions. Relay policy must
also authorize the nested call. Inside the people handler, use the normal
modkit invocation path.

```go
rows, err := modkit.Invoke[[]Person](ctx, "storage.query", map[string]any{
    "name": "create",
    "args": map[string]string{"name": "Avyay"},
})
```

Each statement binds one JSON parameter as `$1::jsonb`. Return a single JSON
column per row. Writes without `RETURNING` produce an empty array. For an
atomic batch, call `storage.transaction` with this input shape.

```json
{"statements":[
  {"name":"create","args":{"name":"Avyay"}},
  {"name":"create","args":{"name":"Ben"}}
]}
```

The result contains one row array per statement, in order. A batch accepts
1–64 statements from the same mod. A database error rolls back the batch.
Page large results in SQL. Storage budgets 1 MiB for encoded query, batch
and key-list results. The relay can impose a smaller limit on delivery.

## Isolation and migrations

The verified immediate invoker selects the statements and the schema. Direct
user calls are denied. The wire accepts neither SQL nor a target schema.
Storage derives a schema name from the organization and mod IDs and sets a
transaction-local search path. Use unqualified names for mod tables. Trusted
Go code and registered SQL share the database role. This design assumes the
operator trusts both and provides no sandbox for untrusted code.

Startup runs migrations in order under a transaction-scoped advisory lock
per organization. Append new entries. Editing or removing a recorded entry
fails startup. Each schema reserves `_cdrop_migrations` for versions and
checksums. Use transactional DDL and leave transaction control to storage.
Removing a mod keeps its tables. Changing its ID requires a data migration.

## Tests

Set `CONTEXT_DROP_TEST_POSTGRES` to a test database URL and run
`go test -race -count=1 -v ./mods/storage`. The tests create and drop
randomly named schemas in that database. Without the variable, the Postgres
cases skip. The repository's Postgres CI job already supplies it.
