# Hires' worker

Runs [hires](../docs/hires.mdx) on pi-durable. The org server owns the inbox, lease and journal. The worker owns one execution loop (`src/agent.ts`); pi-durable owns model and tool scheduling. Slack and other channels enter through the same inbox.

```
GET  /v1/agent   authenticated WebSocket: run, offer/handoff, receipt
POST /v1/turn/status  read-only sender receipt recovery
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

```text
input committed → server wakes the lease owner → WebSocket → pi-durable → durable receipt
                                                        ├─ same scope: steer
                                                        └─ other scope: hand off
```

Postgres `LISTEN`/`NOTIFY` wakes the owner across replicas; SQLite signals in process. Reconnect catches up from durable state. There is no inbox polling, tool-boundary fetch or compatibility fallback. Already-received compatible inputs steer after the current tool round and before the next model request. A parallel tool batch is one round; an already-sent model request cannot change.

Each input is independently authorized. A change in requester, conversation, policy or payer requires a clean context: no shared model history, tools, credentials or sandbox. Slack reads, sends and deliberate reactions are extension tools, not part of this loop. `react_slack` needs the tool grant, the bot's `reactions:write` scope and access to the target; no automatic acknowledgment is sent.

After disconnect, the inbox keeps the primary input and linked offers. The worker first checks the journal without calling a model. It records a lease-fenced intent before each logical generation or compaction call and resolves it in the same commit as the known outcome. An uncertain call parks that scope; unrelated scopes can continue. This does not prevent SDK-internal retries or make arbitrary tool effects exactly once.

## Rollout and Existing Data

Drain active legacy turns, then coordinate the server and worker upgrade: the old unary and steering-stream endpoints cannot bridge mixed legacy/current revisions. Verify authenticated WebSocket upgrades and request limits on the deployed path before opening traffic. Do not roll back scoped pending work into the legacy shared journal. No new broker is required.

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

Files: `src/server.ts` (the API), `src/subscriptions.ts` (subscriptions, through Dari's SDK), `src/agent.ts` (pi-durable input and receipt), `src/session.ts` (tool and model adapters, transcript reads), `src/journal.ts` (pi-durable's storage: its writes in the server's log, a copy in memory, and snapshots), `src/store.ts` (the log's client), `src/sandbox/` (a hire's computer: `types.ts` is what a sandbox provider implements, `e2b.ts` the one there is, `index.ts` what pi-durable's tools run on), `src/util.ts` (one call at a time per agent), `src/types.ts` (what the server sends), `src/models.ts`. Needs Node 24.
