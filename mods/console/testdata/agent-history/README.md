# Legacy Agent Messages bookmark regression

Run from the repository root with Go, Node, PostgreSQL, and Playwright with
Chromium (see the [People fixture](../people) for setup):

```sh
PLAYWRIGHT_MODULE=/absolute/path/to/node_modules/playwright/index.mjs \
  bash mods/console/testdata/people/run.sh mods/console/testdata/agent-history/browser.mjs
```

The shared fixture uses the real loopback server and disposable PostgreSQL.
Desktop and mobile Chromium check signed-out bookmarks, authenticated cold and
warm navigation, suffix handling, reload and Back/Forward, private mailbox
visibility, and the difference between a preview and opening a native thread.
Only synthetic identities and agent registration metadata are used; no agent
process runs.
