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

A hire has one journal for its org, in the scope `org`: people's messages from every place, other hires, and what its coding agents report. All of them steer into the running turn. After a tool round or a final answer, the worker waits for the inputs it has received to enter the durable inbox, and the next model request sees them together in arrival order. A parallel tool batch is one round; an already-sent model request cannot change. After 10 minutes a turn takes only inputs from the chats it already has, so it ends; the rest start the next one. The server gives a turn 20 minutes, again from each input that joins, and 40 at most.

Only what the server knows to be from the org goes there: a person in it, a machine of its, or the org itself, such as a mod. These have scopes of their own and wait for the running turn: an API key, an app conversation, anything whose author the server cannot name, a trigger's events, and each sender-funded input. They share no model history, tools, credentials or sandbox with the org's.

The server decides what a tool call may do, from the inputs the worker says the model has seen (`seen`). With several senders the turn acts for none of them in particular, so a machine owner's own permission does not count. A `send` is deferred when a newer message from the chat being answered is waiting. Slack reads, sends and deliberate reactions are extension tools, not part of this loop. `react_slack` needs the tool grant, the bot's `reactions:write` scope and access to the target; no automatic acknowledgment is sent.

Each input is stored with whose it is (`by`), which the model never sees. A coding agent's report is stored with who asked for the work, and is theirs to read. A read of the org's journal names its reader (`own`), and the worker returns only that reader's messages, and the answers and tool calls of turns that held nobody else's.

After disconnect, the inbox keeps the primary input and linked offers. The worker first checks the journal without calling a model. It records a lease-fenced intent before each logical generation or compaction call and resolves it in the same commit as the known outcome. An answer the provider stops over its content, such as by a content filter, is a known outcome, and the failure gives the reason.

A 400 or 422 about the content, or an answer stopped over it, does not end the turn: the worker asks again without what may be refused (`src/refused.ts`). It looks first at what is newer than the last answer: the images one at a time, then whole messages and tool results one at a time, then all of it. If that does not help, as after a switch to another provider, it looks at older content, in up to 16 parts, and leaves out the hire's own summary only when nothing less will do. Each of the two looks takes about 10 seconds at most before more is left out at once. The model is told what is missing, and to tell the sender of a new message; an edit in the journal keeps it out of later requests, and the journal keeps the original and the reason. When nothing helps, it was not about a message, and the turn fails with the provider's error. Google, OpenRouter, xAI and OpenAI also refuse content in other ways, such as a 403 or an error in an answer that began; those are known by their words (`src/session.ts`).

A request that is too long is first made shorter by pi, which sums up all but the latest messages. When there is nothing left to sum up, the worker leaves out the longest messages until the rest fits. It tries after each omission for ten seconds, then only when the number omitted is a power of two or nothing more can be left out. A summary that is too long to make, refused, empty or cut off is made in parts (`src/summary.ts`), each folded into the summary so far. A part that cannot be summed up is halved, and at last skipped, with a note that says so. This takes about 3 minutes at most; of what is left then, the end is kept as it was. When no part can be summed up, the start and the end of the older messages are kept as they were. Before anything is cut because a summary was refused, the worker sends one harmless request: a provider that refuses that too, as with a wrong key, fails the turn. A rate limit or an unpaid bill is none of this either: it fails the turn as before, and leaves nothing out. Only a rate limit after some part is summed up is waited out, within the 3 minutes.

An uncertain call fails the input and the offers the model had read; the journal goes on with the next message. This does not prevent SDK-internal retries or make arbitrary tool effects exactly once.

## Rollout and Existing Data

Upgrade the worker first, or both together. Going back to an older version leaves out what was said since the upgrade. During the upgrade to one memory per hire, replacing a worker in the middle of a `handoff` can freeze the hire. An older server's `handoff` frame is ignored. An older worker behind a newer server neither stores whose an input is nor marks what is a reader's own: the hire remembers what it is told meanwhile, but the server shows it to nobody. It brings in no older chats either; the first turn on a newer one does.

What was said in the journals from before the org's comes into it with the first turn there. The server reads those it knows to be a current member's, and the one from before there were scopes unless it was one person's own (`services/server/hires/older.go`). It sends the worker what people wrote and what the hire answered or sent, without other tools' output, as one timeline of 1 MB at most, latest kept. The worker writes it ahead of the turn's message, in entries of about 30,000 characters, so that pi can sum up the older ones (`src/older.ts`). Each entry has a request ID and says how far it got, so a turn that starts over writes nothing twice. Nobody is shown them as part of their own conversation. When a journal cannot be read, the turn goes on without any, and later turns try again, five times in all; then the others come in without it. Journals of former members, outsiders, API keys, apps, triggers and sender-funded messages stay out, as does any whose owner the server cannot tell.

The old journals and computers are neither moved nor deleted; each person still reads their own in the hire's Activity. Everyone in the org reads a journal from before there were scopes, except one of a hire that was a person's own, which nobody reads.

A change of model, credentials, tools or access keeps the org's journal. A turn under way ends on the model it was claimed with, as long as the key or plan it uses there still stands. It takes no more inputs in; they start the next turn, on the new model. When access is taken away, or someone whose message is in the turn leaves the org, the turn is stopped at once. The next turn finds in the journal what was read, and does not run that again. Taking away a repository also replaces the computer.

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
