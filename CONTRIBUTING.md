# Working on the rebuild

Use the Go version in `go.mod`. Run these commands from the repository root.

```sh
make build        # bin/cdrop, bin/context-drop-relay, bin/modkit-demo
make test         # root and core modules
make race         # both modules under the race detector
make e2e          # real relay and mod host binaries
make fmt
```

Run `go test -count=1 ./e2e/core` for the standalone relay. Each native mod
gets its own directory under `e2e/mods/`. The [storage](e2e/mods/storage/README.md) and [people](mods/people/README.md#verify) suites
use `CONTEXT_DROP_TEST_POSTGRES` for persistence and restart tests. The
shared process helpers live in `e2e/internal/harness/`. Mod tests share the CLI,
demo host and database setup in `e2e/mods/internal/demo/`.

A mod imports other mods only through their `api/` packages. Keep typed clients
and public request and response types there. See [composition](modkit/README.md#compose).

The [Go mod guide](modkit/README.md) describes the invocation contract.
The root module uses a local replacement for [core](core/README.md).

## Existing product

The [legacy module](legacy/CONTRIBUTING.md) has its own source, dependencies
and Makefile. From the repository root, use `make -C legacy build`,
`make -C legacy test` or `make -C legacy e2e-stack`. The last command
requires Deno and Python. CI tests both trees. Release and deployment workflows
continue to package the legacy product.

`make install` installs the relay CLI. `make -C legacy install` installs the
existing product CLI. Both use the name `cdrop`, so use the binaries in
`bin/` and `legacy/bin/` to compare them without replacing an installation.
