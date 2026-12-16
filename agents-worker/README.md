# Persistent agents' worker

Runs [persistent agents](../docs/persistent-agents.mdx) on pi-durable. The Context Drop server calls it for each message a persistent agent gets, and it calls the server back for the persistent agent's conversation log and for its tools (the server checks and runs those). On a persistent agent's own computer, a sandbox (E2B for now), it runs pi-durable's own `bash`, `read`, `write` and `edit`, the ones the server lets the agent use, with the E2B key the server sends for the message. It keeps nothing a persistent agent needs: its files are a copy of the log the server keeps in its database, so any number of instances can run and any can take any persistent agent's next message.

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

A message the server sends with `steer_until` may be joined by others while it runs. Until then, the worker asks the server (`POST /v1/{org}/agents/steer`) every couple of seconds for the messages that may join the turn, and steers each into the running work, which pi-durable places after the current tool round. The server decides which may join (the same requester, no app on either side; see the server's `persistent/steer.go`), and the turn's answer names in `steered` those the conversation took; the others wait for turns of their own. A message is submitted under its ID, or the next one after an ID it was withdrawn under unseen, so one taken in before a restart is never given to the model twice.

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
| `AGENTS_WORKER_DIR` | `/tmp/agents-worker` | where an instance keeps its copy of logs |
| `AGENTS_WORKER_STEER_MS` | `2000` | how often a running turn asks for messages that may join it |

Files: `src/server.ts` (the API), `src/session.ts` (a message and a read), `src/steer.ts` (messages that join a running turn), `src/store.ts` (pi-durable's storage over the server's log), `src/sandbox/` (a persistent agent's computer: `types.ts` is what a sandbox provider implements, `e2b.ts` the one there is, `index.ts` what pi-durable's tools run on), `src/util.ts` (one call at a time per agent), `src/types.ts` (what the server sends), `src/models.ts`. Needs Node 24 (`node:sqlite`).
