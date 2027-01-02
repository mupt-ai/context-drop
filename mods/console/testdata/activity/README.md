# Activity identity browser regression

From the repository root, with Go, Node, PostgreSQL and Playwright Chromium:

```sh
PLAYWRIGHT_MODULE=/absolute/path/to/node_modules/playwright/index.mjs \
  bash mods/console/testdata/people/run.sh mods/console/testdata/activity/browser.mjs
```

The shared fixture starts a private PostgreSQL cluster and a loopback console
with synthetic login. At 1440×900 and 390×844 the browser checks exact readable
labels for authorized participants, same-name disambiguation by full principal,
raw typed IDs for denied/missing/unloaded identities, and wrapping. It loads
one more hire roster page without fetching history again, switches to a hire's
history, and confirms that tool resource strings are not mistaken for principals.
Activity must not fetch a directory or change message receipts.

Set `ACTIVITY_SCREENSHOTS` to an existing output directory to keep screenshots.
