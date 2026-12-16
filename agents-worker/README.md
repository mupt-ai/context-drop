# Persistent agents' worker

Runs [persistent agents](../docs/persistent-agents.mdx) on pi-durable. The Context Drop server calls it for each message a persistent agent gets, and it calls the server back for the persistent agent's conversation log and for its tools (the server checks and runs those). On a persistent agent's own computer, a sandbox (E2B for now), it runs pi-durable's own `bash`, `read`, `write` and `edit`, the ones the server lets the agent use, with the E2B key the server sends for the message. It keeps nothing a persistent agent needs: what it holds is a copy of the log the server keeps in its database (pi-durable's own writes, in memory), so any number of instances can run and any can take any persistent agent's next message.

```
POST /v1/turn    run one message to its end
POST /v1/read    a persistent agent's transcript
POST /v1/check   try a model with one prompt
POST /v1/forget  drop what this instance holds of a removed persistent agent
POST /v1/computer/check try an E2B key before an agent gets a computer with it
POST /v1/computer/kill  throw a persistent agent's computer away
GET  /health
```

Every call but `/health` carries `X-Agents-Token`, which must equal `AGENTS_WORKER_TOKEN`; the worker refuses to start without one.

When the server bills the org for a computer on its own E2B account, the message's `computer` is marked `metered`. The worker then pauses the computer when the message ends and answers with `computer_seconds`: how long it ran, from when the message first opened it until the pause.

```sh
npm ci
AGENTS_WORKER_TOKEN=secret node src/server.ts     # listens on $PORT, default 8080
npm test                                          # E2B_API_KEY=… runs the test against a real sandbox too
npm run check                                     # typecheck (tsc); Node runs the .ts files as they are
```

| Variable | Default | |
| --- | --- | --- |
| `AGENTS_WORKER_TOKEN` | required | the secret calls carry |
| `PORT` | `8080` | |
| `AGENTS_WORKER_DIR` | `/tmp/agents-worker` | where an instance runs a log from before pi-durable's writes were the log again, to move it (`src/legacy.ts`) |
| `AGENTS_WORKER_CACHE_MB` | `256` | how much of the logs an instance keeps copies of in memory between messages |

Files: `src/server.ts` (the API), `src/session.ts` (a message and a read), `src/journal.ts` (pi-durable's storage: its writes in the server's log, a copy in memory, and snapshots), `src/legacy.ts` (a log of SQLite statements from before, read out as pi-durable's writes to move it), `src/store.ts` (the log's client), `src/sandbox/` (a persistent agent's computer: `types.ts` is what a sandbox provider implements, `e2b.ts` the one there is, `index.ts` what pi-durable's tools run on), `src/util.ts` (one call at a time per agent), `src/types.ts` (what the server sends), `src/models.ts`. Needs Node 24 (`node:sqlite`, to move older logs).
