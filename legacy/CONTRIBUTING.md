# Contributing to Context Drop

Run these commands from `legacy/`. For the rebuild, see the [root guide](../CONTRIBUTING.md).

## Repository Layout

- `cmd/` — the programs; `client/` — `cdrop` and the agents it finds; `services/server/` — the org server; `web/` — the dashboard; `shared/` — common product helpers
- `extensions/` — Slack, Linear and GitHub, and the SDK they are written with
- `services/hires/` — Node/TypeScript worker service for hires, with the E2B computers it may give them in `services/hires/src/sandbox/`
- `docs/` — Mintlify documentation site
- [Mod runtime and API packages](LAYOUT.md)
- `deploy/terraform/` — Google Cloud Run / Cloud SQL / GCS Terraform deployment
- `skills/` — Agent skill definition for Context Drop

See [AGENTS.md](AGENTS.md) for codebase conventions (`cdrop` naming, harness setup/uninstall symmetry, and hands-off tool permissions).

## Running Tests Locally

### Go CLI and Server

```sh
make test
make e2e-stack   # product and communication apps (requires Deno and Python)
make race
make coverage
```

To also run the Postgres integration tests:

```sh
CONTEXT_DROP_TEST_POSTGRES="postgres://postgres:pw@localhost:5432/postgres?sslmode=disable" \
  go test -race -count=1 ./services/server/... ./modsserver/... ./mods/... ./agentapi/... ./hireapi/... ./bundled/... ./extensions/...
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
