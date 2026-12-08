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
