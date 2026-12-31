# Native mod end-to-end tests

Run `make e2e-native` from the repository root. This suite builds and drives
`cdrop` and `modkit-demo` on loopback. It runs independently of the legacy
stack, Deno, local agents and cloud credentials.

- `TestNativeMods` checks discovery, schema help, both invocation forms,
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
  make e2e-native
```

Keep new scenarios in this package with a test file per feature. Use the
shared process harness for setup and make assertions through public interfaces.
The database driver is only for provisioning and cleanup.
