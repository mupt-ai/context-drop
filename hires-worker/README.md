# Hires' worker

Runs [hires](../docs/hires.mdx) on pi-durable. The org server owns the durable inbox and opens an authenticated WebSocket to the worker when work is available. The worker claims inputs, submits them to pi-durable, and receives pushes while pi is working. It calls back to the org server for journal commits and permitted tools. It can run file and shell tools on the hire's scoped E2B sandbox. It keeps only disposable copies of the durable journal in memory.

```
GET  /v1/agent   authenticated WebSocket: available, claim, run, offer/handoff, receipt
POST /v1/turn    compatibility endpoint for pre-WebSocket servers
POST /v1/read    a hire's transcript
POST /v1/check   try a model with one prompt
POST /v1/forget  drop what this instance holds of a removed hire
POST /v1/computer/check try an E2B key before an agent gets a computer with it
POST /v1/computer/kill  throw a hire's computer away
POST /v1/subscriptions/providers  the plans a person can sign in to
POST /v1/subscriptions/authorize  start a sign-in: a link and a code for the person, and a state for the server
POST /v1/subscriptions/complete   ask whether they approved, and get what the provider gave
POST /v1/subscriptions/refresh    renew what the provider gave
GET  /health
```

Every call but `/health` carries `X-Agents-Token`, which must equal `AGENTS_WORKER_TOKEN`; the worker refuses to start without one.

## Delivery and Isolation

A queue write notifies the runner after commit. Postgres `LISTEN`/`NOTIFY` wakes the owning replica; reconnect wakes it to catch up from durable state. SQLite signals in process after commit. There is no inbox poll, heartbeat, or fetch at a tool boundary. The worker waits for already-received admissions, and pi places compatible follow-ups after the current tool round before its next model request. Parallel tools form one round. A message cannot alter a request already sent to the provider.

A different requester, conversation, policy or payer does not join a running context. The worker hands off at the next safe tool boundary and opens the new input's independently authorized history, computer and tools. App inputs also keep their own reply routing; sender-funded inputs keep their individual consent and journal. Slack read, messaging and deliberate `react_slack` are extension tools; receiving a Slack input sends no acknowledgment. Reactions require the extension's tool grant and the selected bot's `reactions:write` scope and existing access to the conversation.

On a lost connection the inbox keeps the input and linked offers. Recovery first inspects the committed journal without running the model to find a receipt or an unresolved provider invocation. Generation and compaction write a lease-fenced invocation marker before entering the SDK. The marker clears only in the journal commit that advances pi after a known provider outcome. A crash or ambiguous result can park the scope rather than redispatch a paid request; unrelated scopes can continue. This does not fence retries internal to a provider SDK or promise exactly-once side effects from arbitrary tools.

## Rollout and Existing Data

Coordinate server and worker revisions. The new server requires the authenticated `/v1/agent` upgrade; an old worker cannot drain the new inbox. Drain active legacy turns first. Do not roll back a server owning scoped pending work to one that can run those inputs in the old shared journal. Check WebSocket upgrades and request limits on the actual Cloud Run path only after deployment is approved. No new broker is required.

Legacy shared journals and sandbox files do not have verified per-input provenance, including for currently personal hires. They are not moved or deleted, and previous transcript permissions still apply to legacy entries. **All new execution scopes start with empty model history and no legacy computer files**: console, enrolled machines, Slack conversations, peers, app conversations, and sender-funded inputs. The console adds the reader's own current console scope and up to 30 completed sender-funded journals from the reader's current org membership, even if they disconnected their provider. Reading cannot authorize a model request. An enrolled machine can add its own enrollment's current scope, but cannot read paid receipts on the member's behalf. Neither view adds another requester's history, or an app's or Slack conversation's private entries. An org API key sees only its current key scope. A hire app reads its own replies through its event API; its pending or archived inputs are not transcript grants.

If work parks, check provider activity before deciding whether to send it again. An authorized hire editor can `GET /api/agents/{name}/parked?org={org}` for IDs and timestamps, then `POST` to the same endpoint with `{"agent":"<exact hire ID>","input":"<parked input ID>","confirm":true}`. This archives the unresolved input and its offered follow-ups without rerunning them or declaring them completed. The old journal and computer files stay separate. New work for that conversation starts in a fresh scope; an archived legacy input never reopens the shared journal for execution. The endpoint does not show message contents. There is no console recovery button yet.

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

A person's own subscription, such as a ChatGPT plan, goes through Dari's SDK (`@mupt-ai/dari-gateway/sdk`), which keeps nothing: the server keeps what the provider gave, sealed, and sends it with each call. A message on one is a turn whose model's provider is `subscription` and whose key is those credentials, as JSON; the SDK serves the model's requests in this process. The SDK is loaded when it is first asked for. A worker without the package installed lists no providers and answers the other three calls `501`.

Files: `src/server.ts` (the API), `src/subscriptions.ts` (subscriptions, through Dari's SDK), `src/agent.ts` (a message and a read), `src/journal.ts` (pi-durable's storage: its writes in the server's log, a copy in memory, and snapshots), `src/store.ts` (the log's client), `src/sandbox/` (a hire's computer: `types.ts` is what a sandbox provider implements, `e2b.ts` the one there is, `index.ts` what pi-durable's tools run on), `src/util.ts` (one call at a time per agent), `src/types.ts` (what the server sends), `src/models.ts`. Needs Node 24 (`node:sqlite`, to move older logs).
