# Legacy Machine permissions link notice

From the repository root, with Go, Node, PostgreSQL and Playwright Chromium
installed (see the [People fixture](../people)):

```sh
PLAYWRIGHT_MODULE=/absolute/path/to/node_modules/playwright/index.mjs \
  bash mods/console/testdata/people/run.sh mods/console/testdata/machine-permission-notice/browser.mjs
```

The real Console assets and root redirect come from the disposable loopback
server. Only synthetic session, discovery and Agents/Machines reads are
intercepted; no sign-in, device enrollment or permission operation runs.
Desktop and touch Chromium exercise exact legacy hashes and query selectors,
ordinary and ambiguous links, query loss at `/`, reload, and history. The notice
must be visible and accessible without taking focus, adding controls or changing
the route or roster. All other browser requests are blocked.
