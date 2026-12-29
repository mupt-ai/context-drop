# Hires' worker

Runs [hires](../docs/hires.mdx) on pi-durable. The org server owns the inbox, lease and journal. The worker owns one execution loop (`src/agent.ts`); pi-durable owns model and tool scheduling. Slack and other channels enter through the same inbox.

```
GET  /v1/agent   authenticated WebSocket: input, handoff, receipt
POST /v1/turn/status  read-only sender receipt recovery
POST /v1/read    a hire's transcript
POST /v1/check   try a model with one prompt
POST /v1/credentials/check  ask a provider whether it takes a key, without a prompt
POST /v1/forget  drop what this instance holds of a removed hire
POST /v1/computer/check try a sandbox key before an agent gets a computer with it
POST /v1/computer/kill  throw a hire's computer away
POST /v1/subscriptions/providers  the plans a person can sign in to
POST /v1/subscriptions/authorize  start a sign-in: a link and a code for the person, and a state for the server
POST /v1/subscriptions/complete   ask whether they approved, and get what the provider gave
POST /v1/subscriptions/refresh    renew what the provider gave
POST /v1/subscriptions/usage      how much of the plan is used
GET  /health
```

Every call but `/health` carries `X-Agents-Token`, which must equal `AGENTS_WORKER_TOKEN`; the worker refuses to start without one.

## Delivery and Isolation

```text
input committed → server wakes the lease owner → WebSocket → pi-durable → durable receipt
                                                        ├─ same scope: submit
                                                        └─ other scope: hand off
```

Postgres `LISTEN`/`NOTIFY` wakes the owner across replicas; SQLite signals in process. Reconnect catches up from durable state. There is no inbox polling, tool-boundary fetch or compatibility fallback. Before an outbound `send` executes, the worker drains received steering inputs and defers the send if a same-conversation follow-up is waiting locally or committed on the server, waiting briefly for delayed WebSocket delivery before continuing. After a tool round or a final answer, the worker waits for all compatible inputs it has received to enter the durable inbox. The next model request sees them together in arrival order. A parallel tool batch is one round; an already-sent model request cannot change.

Each input is independently authorized. A change in requester, conversation, policy or payer requires a clean context: no shared model history, tools, credentials or sandbox. Slack reads, sends and deliberate reactions are extension tools, not part of this loop. `react_slack` needs the tool grant, the bot's `reactions:write` scope and access to the target; no automatic acknowledgment is sent.

After disconnect, the inbox keeps the primary input and linked offers. The worker first checks the journal without calling a model. It records a lease-fenced intent before each logical generation or compaction call and resolves it in the same commit as the known outcome. An uncertain call parks that scope; unrelated scopes can continue. This does not prevent SDK-internal retries or make arbitrary tool effects exactly once.

## Rollout and Existing Data

Drain active legacy turns, then coordinate the server and worker upgrade: the old unary and steering-stream endpoints cannot bridge mixed legacy/current revisions. Verify authenticated WebSocket upgrades and request limits on the deployed path before opening traffic. Do not roll back scoped pending work into the legacy shared journal. No new broker is required.

Legacy shared journals and sandbox files do not have verified per-input provenance. They are not moved or deleted. Everyone in the org reads a legacy journal, except one of a hire that was a person's own, which nobody reads. **All new execution scopes start with empty model history and no legacy computer files**: console, enrolled machines, Slack conversations, peers, app conversations, and sender-funded inputs. The console adds the reader's own current console scope and up to 30 completed sender-funded journals from the reader's current org membership, even if they disconnected their provider. Reading cannot authorize a model request. An enrolled machine can add its own enrollment's current scope, but cannot read paid receipts on the member's behalf. Neither view adds another requester's history, or an app's or Slack conversation's private entries. An org API key sees only its current key scope. A hire app reads its own replies through its event API; its pending or archived inputs are not transcript grants.

If work parks, check provider activity before deciding whether to send it again. An owner of the org can `GET /api/agents/{name}/parked?org={org}` for IDs and timestamps, then `POST` to the same endpoint with `{"agent":"<exact hire ID>","input":"<parked input ID>","confirm":true}`. This archives the unresolved input and its offered follow-ups without rerunning them or declaring them completed. The old journal and computer files stay separate. New work for that conversation starts in a fresh scope; an archived legacy input never reopens the shared journal for execution. The endpoint does not show message contents. There is no console recovery button yet.

When the server bills the org for a computer on its own account, the message's `computer` is marked `metered`. The worker then pauses the computer when the message ends and answers with `computer_seconds`: how long it ran, from when the message first opened it until the pause.

```sh
npm ci
AGENTS_WORKER_TOKEN=secret node src/server.ts     # listens on $PORT, default 8080
npm test                                          # synthetic providers only
npm run check                                     # typecheck (tsc); Node runs the .ts files as they are
```

| Variable | Default | |
| --- | --- | --- |
| `AGENTS_WORKER_TOKEN` | required | the secret calls carry |
| `PORT` | `8080` | |
| `AGENTS_WORKER_CACHE_MB` | `256` | how much of the logs an instance keeps copies of in memory between messages |

A person's own subscription, such as a ChatGPT plan, goes through Dari's SDK (`@mupt-ai/dari-gateway/sdk`), which keeps nothing: the server keeps what the provider gave, sealed, and sends it with each call. A message on one is a turn whose model's provider is `subscription` and whose key is those credentials, as JSON; the SDK serves the model's requests in this process.

## Where to start

`src/agent.ts` is the loop. Every message uses `input`. The first carries the authorized session; subsequent inputs refer to its ID and scope. There is no separate delivery mode. `src/input.ts` fits a message's images to the model, `src/tools.ts` installs the granted tools, and `src/session.ts` binds model calls to the journal.

`src/journal.ts` stores pi’s writes, not a second chat transcript. Each server entry has a sequence, a unique commit ID and ordered pi batches (entries, tasks, submissions and documents). `src/trace.ts` reconstructs receipts from these records. A cold worker replays the journal; a warm worker checks its cursor and reads only the missing pages. A lost write acknowledgment is checked by commit ID. Reads project the same entries (`src/transcript.ts`) without starting a model.

`src/sandbox/types.ts` is the provider contract. The bare worker has no sandbox SDK or host-shell fallback. For the E2B provider, start Node with `--import ./src/sandbox/register.ts` before `src/server.ts`; `e2b` is an optional dependency only it needs. Build from the repository root with `docker build -f hires/Dockerfile --target worker .` (bare) or `--target managed`.
