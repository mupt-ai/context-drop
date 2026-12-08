# Contributing to Context Drop

Thanks for contributing to Context Drop!

## Repository Layout

- `cli/` — Go CLI (`cdrop`) and org/drop server (`context-drop-server`), plus embedded web UI (`cli/internal/orgserver/web/`)
- `agents-worker/` — Node/TypeScript worker service for persistent agents
- `docs/` — Mintlify documentation site
- `mods/` — Reference TypeScript org mods
- `deploy/terraform/` — Google Cloud Run / Cloud SQL / GCS Terraform deployment
- `skills/` — Agent skill definition for Context Drop

See [AGENTS.md](AGENTS.md) for codebase conventions (`cdrop` naming, harness setup/uninstall symmetry, and hands-off tool permissions).

## Running Tests Locally

### Go CLI and Server

```sh
cd cli
make test        # go test ./...
make race        # go test -race ./...
make coverage    # coverage run used in CI
```

To also run the Postgres integration tests:

```sh
cd cli
CONTEXT_DROP_TEST_POSTGRES="postgres://postgres:pw@localhost:5432/postgres?sslmode=disable" \
  go test -race -count=1 ./internal/orgserver ./internal/mods
```

To drive the real tmux, herdr, and Rex as well (the rest of the tests script them):

```sh
cd cli
make e2e         # CONTEXT_DROP_E2E=1 go test ./internal/agents -run EndToEnd
```

Each multiplexer gets a server of its own, started by the test with none of your environment, reached by its own socket, and killed when the test ends, so no session you have open is touched, also when you run it from inside one. A multiplexer that is not installed is skipped. T3 Code and Conductor have no such test: starting a thread there runs a real agent on a real account, and Conductor is started by a person in its window.

### Persistent Agents Worker

```sh
cd agents-worker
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
- Run `make fmt` (in `cli/`) before opening a PR.
- If you add or change a harness integration, update both `<kind>Steps` and `<kind>Removals` in `cli/internal/cli/harness_<kind>.go`.
- If you add or change CLI flags, commands, or server env vars, update the corresponding pages in `docs/`.
