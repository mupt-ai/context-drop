# Agents layout browser regression

From the repository root, with PostgreSQL tools on PATH, Node able to load Playwright, and a Playwright Chromium installed:

```sh
bash mods/console/testdata/agents-layout/run.sh
```

The runner builds the native server, starts private PostgreSQL (Unix socket only), and serves two independent loopback organizations seeded with matching synthetic people and machines. Only the identity provider is stubbed. Each desktop and touch run uses fresh databases and two independent headless Chromium instances. No real authentication provider, external service, or agent process is used. The runner closes its browsers and servers and removes its temporary cluster.

Optional: set `FIXTURE_CHROMIUM` to a Chromium binary and `SHOTS` to an existing directory for default-screen captures. Set `BASELINE` to run against an archived native tree. Use `PRE_SYNC=1` with a commit before layout sync to reproduce the fresh-browser regression (expected failure), or `DEFAULT_ONLY=1` for a screenshot-only run. `MIGRATION_ONLY=1` isolates the test of correcting a rejected local layout.
