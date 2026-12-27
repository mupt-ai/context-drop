# Hires' worker

Runs [hires](../docs/hires.mdx) on pi-durable. The Context Drop server calls it for each message a hire gets, and it calls the server back for the hire's conversation log and for its tools (the server checks and runs those). On a hire's own computer, a sandbox (E2B for now), it runs pi-durable's own `bash`, `read`, `write` and `edit`, the ones the server lets the agent use, with the E2B key the server sends for the message. It keeps nothing a hire needs: what it holds is a copy of the log the server keeps in its database (pi-durable's own writes, in memory), so any number of instances can run and any can take any hire's next message.

```
POST /v1/turn    run one message and any compatible follow-ups to completion
POST /v1/read    a hire's transcript
POST /v1/check   try a model with one prompt
POST /v1/credentials/check  ask a provider whether it takes a key, without a prompt
POST /v1/forget  drop what this instance holds of a removed hire
POST /v1/computer/check try an E2B key before an agent gets a computer with it
POST /v1/computer/kill  throw a hire's computer away
POST /v1/subscriptions/providers  the plans a person can sign in to
POST /v1/subscriptions/authorize  start a sign-in: a link and a code for the person, and a state for the server
POST /v1/subscriptions/complete   ask whether they approved, and get what the provider gave
POST /v1/subscriptions/refresh    renew what the provider gave
POST /v1/subscriptions/usage      how much of the plan is used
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
| `AGENTS_WORKER_CACHE_MB` | `256` | how much of the logs an instance keeps copies of in memory between messages |

A person's own subscription, such as a ChatGPT plan, goes through Dari's SDK (`@mupt-ai/dari-gateway/sdk`), which keeps nothing: the server keeps what the provider gave, sealed, and sends it with each call. A message on one is a turn whose model's provider is `subscription` and whose key is those credentials, as JSON; the SDK serves the model's requests in this process.

Files: `src/server.ts` (the API), `src/subscriptions.ts` (subscriptions, through Dari's SDK), `src/session.ts` (a message and a read), `src/input.ts` (a message with its images), `src/tools.ts` (an agent's tools), `src/transcript.ts` (what a read shows), `src/steer.ts` (messages that join a running one), `src/journal.ts` (pi-durable's storage: its writes in the server's log, a copy in memory, and snapshots), `src/store.ts` (the log's client), `src/sandbox/` (a hire's computer: `types.ts` is what a sandbox provider implements, `e2b.ts` the one there is, `index.ts` what pi-durable's tools run on), `src/util.ts` (one call at a time per agent), `src/types.ts` (what the server sends), `src/models.ts`. Needs Node 24.
