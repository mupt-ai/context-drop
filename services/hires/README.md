# Hires' worker

Runs [hires](../docs/hires.mdx) on pi-durable. The org server owns the inbox, lease and journal. The worker owns one execution loop (`src/agent.ts`); pi-durable owns model and tool scheduling. Slack and other channels enter through the same inbox.

```
GET  /v1/agent   authenticated WebSocket: input, receipt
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
```

Postgres `LISTEN`/`NOTIFY` wakes the owner across replicas; SQLite signals in process. Reconnect catches up from durable state. There is no inbox polling, tool-boundary fetch or compatibility fallback.

A hire has one journal for its org, in the scope `org`: people's messages from every place, other hires, and what its coding agents report. All of them steer into the running turn. After a tool round or a final answer, the worker waits for the inputs it has received to enter the durable inbox, and the next model request sees them together in arrival order. A parallel tool batch is one round; an already-sent model request cannot change. After 10 minutes a turn takes only inputs from the chats it already has, so it ends; the rest start the next one.

These have scopes of their own and wait for the running turn: an API key, an app conversation, someone the server cannot name, a trigger's events, and each sender-funded input. They share no model history, tools, credentials or sandbox with the org's.

The server decides what a tool call may do, from the inputs the worker says the model has seen (`seen`). With several senders the turn acts for none of them in particular, so a machine owner's own permission does not count. A `send` is deferred when a newer message from the chat being answered is waiting. Slack reads, sends and deliberate reactions are extension tools, not part of this loop. `react_slack` needs the tool grant, the bot's `reactions:write` scope and access to the target; no automatic acknowledgment is sent.

Each input is stored with whose it is (`by`), which the model never sees. A read of the org's journal names its reader (`own`), and the worker returns only that reader's messages, and the answers and tool calls of turns that held nobody else's.

After disconnect, the inbox keeps the primary input and linked offers. The worker first checks the journal without calling a model. It records a lease-fenced intent before each logical generation or compaction call and resolves it in the same commit as the known outcome. An answer the provider stops over its content, such as by a content filter, is a known outcome, and the failure gives the reason.

A 400 or 422 about the content, or an answer stopped over it, does not end the turn: the worker asks again without what may be refused (`src/refused.ts`). Everything up to the last answer was taken before, so it looks only at what is newer: the images one at a time, then whole messages and tool results one at a time, then all of it. It looks for 10 seconds at most before it leaves out all of it. The model is told what is missing and to tell its sender; an edit in the journal keeps it out of later requests, and the journal keeps the original and the reason. When nothing helps, it was not about a message, and the turn fails with the provider's error.

An uncertain call fails the input and the offers the model had read; the journal goes on with the next message. This does not prevent SDK-internal retries or make arbitrary tool effects exactly once.

## Rollout and Existing Data

Server and worker can be upgraded in either order. An older server's `handoff` frame is ignored. An older worker neither stores whose an input is nor marks what is a reader's own: the hire remembers what it is told meanwhile, but the server shows it to nobody.

The org's journal starts empty. Journals and computers from before it, one for each person and place, are neither moved nor deleted, and no model is given them; each person still reads their own in the hire's Activity. Everyone in the org reads a journal from before there were scopes, except one of a hire that was a person's own, which nobody reads.

A change of model, credentials, tools or access keeps the org's journal. A turn under way when access is taken away is refused, and its messages are worked on again under the new settings. Taking away a repository also replaces the computer.

A person reads their own messages in the console, and up to 30 completed sender-funded journals from their current membership, even if they disconnected their provider. An enrolled machine reads what its own agents sent. An org API key sees only its key's scope. A hire app reads its own replies through its event API. Reading cannot authorize a model request.

Check provider activity and tool effects before resending failed work.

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

`src/sandbox/types.ts` is the provider contract. The bare worker has no sandbox SDK or host-shell fallback. For the E2B provider, start Node with `--import ./src/sandbox/register.ts` before `src/server.ts`; `e2b` is an optional dependency only it needs. Build from the repository root with `docker build -f services/hires/Dockerfile --target worker .` (bare) or `--target managed`.
