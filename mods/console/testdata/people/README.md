# People browser regression test

Run from the repository root with Go, Node, PostgreSQL client/server binaries
(put them on PATH or set `PG_BINDIR`), and Playwright with Chromium installed. Set
`PLAYWRIGHT_MODULE` to the installed Playwright ES module; optionally set `CHROME`
to an existing Chromium executable.

```sh
PLAYWRIGHT_MODULE=/absolute/path/to/node_modules/playwright/index.mjs \
  bash mods/console/testdata/people/run.sh
```

The fixture starts a loopback-only native organization server, a deterministic
OAuth issuer with `example.invalid` identities, and a temporary PostgreSQL cluster.
It exercises the shipped browser console without stubbing the org API. Two
agent records are seeded directly to avoid launching agents. Browser requests
are limited to the two fixture origins; no external IDs, accounts, or databases
are used. The runner shuts down the server and destroys its cluster on exit.
