# Personal task board

Run this example on a machine you trust. The browser holds your personal Context Drop key in memory and sends it to the board server, which calls `https://cdrop.dev/v1`. Keep the server private and use HTTPS. Anyone operating that host can see your key. Never put it in a URL, config file or chat.

From the repository root, create `.data/board.json` (ignored by Git) using your owner ID, machine and working folder from `cdrop list --all --json`. Use the last component of the folder path.

```json
{
  "owner": "u_example",
  "machine": "mini",
  "folder": "demo",
  "repo": "example/demo",
  "branches": { "cx-12345678": "fix-layout" },
  "titles": { "cx-12345678": "Fix layout" }
}
```

Run `tunnel up --name task-board . -- bun examples/board/server.js` with an HTTPS tunnel. Open the URL and enter a personal **Message** key from [API Keys](https://app.cdrop.dev/#api-keys). A Read key disables sending. Sign out or reload to clear the key.

- **All sessions** follows every shared main agent you own on that machine in that folder. The board refreshes every 15 seconds. Idle means the agent is waiting.
- **Pinned tasks** comes from the optional `branches` map. Add a session ID and its exact branch to pin a task. Missing sessions stay visible and cannot receive messages. Optional titles label missing sessions.
- To show PRs, configure `repo` and authenticate the host's GitHub CLI. Only use repositories the board owner may see. The board checks the 50 newest PRs at most once a minute and matches same-repository branches. A missing match or unavailable CLI leaves the card without PR details.
- **Needs review** includes blocked agents and open non-draft PRs without an approved review decision. Check the PR itself before taking action. The board only sends the words you type.

Run `bun test examples/board` for fixture tests without credentials or live messages.
