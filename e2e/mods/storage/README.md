# Storage mod end-to-end tests

Run `go test -count=1 -v ./e2e/mods/storage` from the repository root. This suite builds and drives
`cdrop` and `modkit-demo` on loopback. It runs independently of the legacy
stack, Deno, local agents and cloud credentials.

- `TestMemoryCounter` checks discovery, schema help, both invocation forms,
  direct storage denial and caller spoofing with in-memory storage.
- `TestPostgresCounter` starts 16 CLI processes against one Postgres-backed
  counter, checks that each value from 1 through 16 appears once, stops the
  server and starts a new process with a fresh home. The next value must be 17.

The Postgres test requires `CONTEXT_DROP_TEST_POSTGRES` to be a test server
URL with permission to create databases. It creates and drops a random database
for each run. Without the variable, only the in-memory test runs. CI supplies
the URL in the Postgres job.

```sh
CONTEXT_DROP_TEST_POSTGRES='postgres://postgres:pw@localhost:5432/postgres?sslmode=disable' \
  go test -count=1 -v ./e2e/mods/storage
```

Keep storage scenarios in this package. Use the
shared process harness for setup and make assertions through public interfaces.
The database driver is only for provisioning and cleanup.
