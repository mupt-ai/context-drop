# Inbox browser regressions

Run from the repository root with Go, Node, PostgreSQL binaries and Playwright
with Chromium installed (the same setup as the [People fixture](../people)):

```sh
PLAYWRIGHT_MODULE=/absolute/path/to/node_modules/playwright/index.mjs \
  bash mods/console/testdata/people/run.sh mods/console/testdata/inbox/browser.mjs
PLAYWRIGHT_MODULE=/absolute/path/to/node_modules/playwright/index.mjs \
  bash mods/console/testdata/people/run.sh mods/console/testdata/inbox/groups.mjs
PLAYWRIGHT_MODULE=/absolute/path/to/node_modules/playwright/index.mjs \
  bash mods/console/testdata/people/run.sh mods/console/testdata/inbox/recipients.mjs
```

The shared loopback fixture runs the real console and native mods on temporary
PostgreSQL. All scripts exercise desktop and mobile viewports.

- `browser.mjs` drops selected direct-send responses after the server commits,
  including an attachment-only send. It checks file selection and body limits,
  the recipient mailbox, draft recovery, attachment bytes, and which
  submissions reuse or replace the request ID.
- `groups.mjs` exercises a paginated, membership-scoped Inbox recipient picker,
  attachment-only group fanout without a sender inbox copy, and an attachment-only
  reply to a bounded ask. It checks that unsupported group sizes cannot be
  composed to, a temporary directory outage preserves an open draft, and a
  removed member cannot send even from an already-open composer.
- `recipients.mjs` checks confirmation for an unverified person ID, draft
  preservation on cancel, and delivery to an actual member omitted from the
  directory response. An unchanged retry after response loss reuses the key
  without prompting, while canceling an edited draft preserves that retry.
