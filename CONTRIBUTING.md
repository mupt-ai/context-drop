# Contributing to Context Drop

Thanks for contributing to Context Drop!

## Repository Layout

- `cmd/` — the programs; `client/` — `cdrop` and the agents it finds; `services/server/` — the org server; `web/` — the dashboard; `shared/` — common product helpers; [`core/`](core/README.md) — independent relay module
- `extensions/` — Slack, Linear and GitHub, and the SDK they are written with
- `services/hires/` — Node/TypeScript worker service for hires, with the E2B computers it may give them in `services/hires/src/sandbox/`
- `docs/` — Mintlify documentation site
- `mods/` contains native Go mods written with `modkit/`.
- [`legacy/`](legacy/README.md) holds the previous mod runtime, bundled commands and product API contracts.
- `deploy/terraform/` — Google Cloud Run / Cloud SQL / GCS Terraform deployment
- `skills/` — Agent skill definition for Context Drop

See [modkit](modkit/README.md) for the native Go mod contract.

See [AGENTS.md](AGENTS.md) for codebase conventions (`cdrop` naming, harness setup/uninstall symmetry, and hands-off tool permissions).

## Running Tests Locally

### Go CLI and Server

```sh
make test        # product and standalone relay modules
make test-modkit # native Go host and example mods under the race detector
make e2e-stack   # legacy product and communication apps (requires Deno)
make e2e-native  # standalone relay and native mod suites
make race        # both modules under the race detector
make coverage    # coverage run used in CI
```

Run `go test -count=1 ./e2e/core` for the standalone relay. Each native mod
gets its own directory under `e2e/mods/`, such as
[storage](e2e/mods/storage/README.md). Only binary builds and process management
are shared in `e2e/internal/harness/`.

To also run the Postgres integration tests:

```sh
CONTEXT_DROP_TEST_POSTGRES="postgres://postgres:pw@localhost:5432/postgres?sslmode=disable" \
  go test -race -count=1 ./services/server/... ./legacy/... ./mods/... ./extensions/... ./e2e/mods/storage
```

To drive the real tmux, herdr, and Rex as well (the rest of the tests script them):

```sh
make e2e         # CONTEXT_DROP_E2E=1 go test ./client/agents -run EndToEnd
```

Each multiplexer gets a server of its own, started by the test with none of your environment, reached by its own socket, and killed when the test ends, so no session you have open is touched, also when you run it from inside one. A multiplexer that is not installed is skipped. T3 Code and Conductor have no such test: starting a thread there runs a real agent on a real account, and Conductor is started by a person in its window.

### Hires Worker

```sh
cd services/hires
npm ci --ignore-scripts
npm run check
npm test
```

### Documentation

Requires Node.js 22 or 24:

```sh
cd docs
npm ci --ignore-scripts
npm run validate
```

## Pull Requests

- Keep changes focused and add or update tests for behavior changes.
- Run `make fmt` before opening a PR.
- If you add or change a harness integration, update both `<kind>Steps` and `<kind>Removals` in `client/cli/harness_<kind>.go`.
- If you add or change CLI flags, commands, or server env vars, update the corresponding pages in `docs/`.
