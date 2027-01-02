# Machines login command clipboard regression

Run from the repository root with Node and Playwright's Chromium installed:

```sh
PLAYWRIGHT_MODULE=/absolute/path/to/node_modules/playwright \
  node mods/console/testdata/setup-copy/browser.cjs
```

`FIXTURE_CHROMIUM` can point to an existing compatible Chromium binary. An
optional first argument points to an alternate revision's `mods/console`
directory for a red/green comparison.

This loads the Console HTML, styles, and modules in disposable Chromium
contexts. All requests are intercepted; only synthetic session and read-only
roster responses are served. At 1440px and 390px, the fixture checks both login
commands on empty Machines and in Add a Machine against successful, rejected,
and absent clipboard APIs. It also checks keyboard activation and a delayed
rejection after focus moves. It never uses the host clipboard, runs a command,
follows the install link, or submits device approval.
