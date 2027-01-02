# Inbox direct-send browser regression

Run from the repository root with Go, Node, PostgreSQL binaries and Playwright
with Chromium installed (the same setup as the [People fixture](../people)):

```sh
PLAYWRIGHT_MODULE=/absolute/path/to/node_modules/playwright/index.mjs \
  bash mods/console/testdata/people/run.sh mods/console/testdata/inbox/browser.mjs
```

The shared loopback fixture runs the real console and messages mod on temporary
PostgreSQL. Only the first reply to each selected send is dropped, after the
server has committed. The test checks the recipient mailbox, draft recovery,
attachment bytes, and which submissions reuse or replace the request ID.
