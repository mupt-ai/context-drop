# Hosted hires

## Personal model subscriptions

On a configured tenant, open **Credentials**, select a provider and approve the device code on the provider's site. Choose your account and model in **Hires** when creating a hire or editing its settings. This is separate from event subscriptions. A sender you authorize to message the hire can consume your plan; revoke unwanted delegations before switching. Disconnecting prevents future completions, not calls already sent. Select a new account in settings before resuming. Disconnect locally and revoke at the provider to fully invalidate access.

The hires mod exposes `plans`, `planStart`, `planFinish`, `planRename` and `planRemove` to direct human callers. The model field stores `plan:<account UUID>:<model>`, not credentials. Only a bound hire worker with a live lease can invoke `planComplete`; it cannot select a different payer or model. Up to five provider requests per lease are admitted, including retries. A worker is still required. A plan-only worker can omit HIRE_MODEL, HIRE_MODEL_KEY and HIRE_MODEL_URL. The worker never receives sign-in state or provider credentials. The selected provider processes the hire's model context, including relevant memory and tool results.

### Operator setup

Install the [trusted device-code adapter](gateway/README.md) and its pinned dependencies outside writable tenant paths. Set these on the **tenant server only**:

- HIRE_PLANS_ADAPTER: absolute path to its executable index.mjs, with Node on the service PATH.
- HIRE_PLANS_DIR: durable, private 0700 directory owned by the server user. No shared mounts between tenants.
- HIRE_PLANS_KEY: base64 of 32 random bytes unique to this tenant, delivered via a protected service environment file. Do not pass on the command line or add to a worker environment.

Omit all three to disable subscription methods. Keep the directory and key through upgrades. Back up encrypted state and key separately, restore together, and avoid stale restores that resurrect disconnected accounts. Losing the key requires reconnecting accounts. Do not log RPC bodies or adapter output. Treat device links and codes as private.


A hire owns one FIFO inbox and sender-scoped memory in its organization's
Postgres schema. A new hire starts active
with empty memory at revision zero, even when another hire has the same name
and model. A worker can restart or move between hosts without copying state.

## Install

In the distribution, import `mods/hires` and `mods/storage` under
`contextdrop.dev/context-drop`. Include the schema alongside the other mod
schemas in the host's single Postgres backend.

```go
schema := storage.Schema{
    Mod: hires.Mod().Name,
    Migrations: hires.Migrations(),
    Statements: hires.Statements(),
}
db := storage.Postgres(databaseURL, orgID, schema)
if err := host.Install(db, hires.Mod()); err != nil {
    return err
}
```

Use the same stable org ID for the host and storage. Allow the nested
`storage.query` call through hires in relay policy. Other mods use
[the typed API](api/client.go) and declare only the methods they need.
The relay supplies the original caller. The host must authenticate people
and bind each worker to the exact non-provider identity returned in
`Hire.Agent` (`agent:<hire UUID>`) in that organization. The UUID is public.
Possessing it grants no authority. Reserve these identities when issuing
credentials. Provisioning, scheduling and runner selection belong to the
host. This mod starts no sandbox, calls no model provider and handles no billing.

## Access and lifecycle

| Caller | Methods |
| --- | --- |
| Person | `create` sets the caller as permanent owner |
| Owner | `delegate`, `pause`, `resume`, `fire`, `readMemory`, `readSettings`, `update` |
| Owner and current delegate | `get`, `list`, `send`, `history`, `activity` and sender-only `steer` |
| Matching worker | `claim`, `renew`, `tool`, `finish` |

Delegation replaces one principal on one hire. Supply a `person:`, `agent:`,
`machine:` or `key:` ID, or the empty string to revoke. The owner sees the full history. A delegate
sees only their own turns from their current assignment. Changing delegates
clears the delegate memory and all tool grants. A queued message can still
finish, but its old assignment cannot populate a new delegate's memory.
An agent sending on behalf of another hire gets fresh memory on every turn.
Instructions apply to every sender. Keep private facts out of instructions.
Migration 004 reserves pre-upgrade shared memory for the owner.

For an active or paused hire, call `hires.readSettings` with its ID. Send the
complete result (`id`, `revision`, `name`, `model`, `instructions`) with your edits
to `hires.update`. Creation limits apply; empty instructions clear the prompt.
Success returns the public hire profile and advances the settings revision
independently of memory. A stale revision, live lease or retired hire returns
`unavailable`. Re-read before reconciling changes. Edits affect subsequent
claims including queued messages and retries. Before changing models, let
work finish, pause, then match the worker configuration before resuming.

## Delegate a task and get the answer

1. Create two hires and run one worker for each. On the receiving hire,
   its owner calls `hires.delegate` with the sending hire's `agent:<uuid>`.
2. The sending hire's owner calls `hires.setTools` with its ID and an array
   of up to 16 exact grants. Each grant has fields `sender` (the owner or
   current person delegate), `method` and `target`. For `hires.send`, the
   target is the receiving hire's bare UUID. For `messages.send`, it is
   one full mailbox principal. Use `hires.tools` to inspect grants.
3. Call `hires.send` on the sending hire as that person. The model may
   request one granted operation at a time, up to four per turn. The worker
   waits for the exact child sequence and checks the sender before returning
   its reply to the model. Child requests from an agent cannot use tools.
4. Read `hires.activity` with `id` and `sequence` for status, reply and
   tool receipts. A mail receipt confirms storage only. Arguments, provider
   results and credentials are excluded from step records. A model may
   include tool results in memory or replies. Only grant destinations
   authorized for the information available to that sender.
5. To correct your own pending head turn before any tool dispatch, call
   `hires.steer` with `id`, `sequence` and `text` (up to four corrections
   of 2048 bytes each). This invalidates the lease and restarts the turn
   with the corrections. A provider request in flight can still incur cost.

Replacing grants (including clearing them with an empty array) invalidates
tool access for earlier submissions. An operation already reserved can still
run. A lost receipt remains uncertain. Once dispatch starts, an abandoned
turn fails on the next claim instead of replaying an external effect.

### Optional provider tools

The organization must separately grant the worker identity the exact
invoke permission. The owner must also include the method and literal
target in `hires.setTools`. Use the connected account ID from provider
status as the first component. The model cannot supply an arbitrary URL,
method, path, pagination cursor or thread.

| Method | Target |
| --- | --- |
| `slack.history` | `team/channel` |
| `linear.details` | `organization/issue-uuid` |
| `github.read_pr`, `github.read_issue`, `github.watch_pr` | `installation/owner/repo#number` |
| `slack.reply_to`, `linear.reply_to`, `github.reply_to` | Append `@event-id` to the corresponding target above |

Reads return one bounded result. Watching a PR performs one poll. Replies
require the stored event and a matching installation and destination.
Standalone mod users need to install the corresponding dependencies and
permit those nested calls. The bundled host restricts worker bearers to
the lease protocol even when a worker holds provider method permissions.

Pause invalidates any lease and blocks sends and claims. Resume preserves
the queue and issues no lease until the next claim. Fire permanently revokes
the delegate, invalidates work and displays pending turns as cancelled.
The owner retains history and memory. Finished counts completed and failed
turns. List returns up to 50 profiles after a UUID. History returns up to
eight turns after a sequence number. Both cursors are exclusive.

### Replacing a worker credential

Migration 003 binds each hosted worker to its exact credential separately
from machine agents. Replace pre-migration worker keys after upgrading.
Paused hires retain the binding so their workers can poll. Firing a hire
clears the binding in the same transaction.


In the single-server distribution, the owner calls `hires.workerKey` again
after expiry. The old bearer stays invalid. To replace a live bearer early,
find the agent credential whose `identity_id` matches `Hire.Agent` in
`auth.listCredentials` and pass its credential ID to `auth.revoke` first.
Issuing a second live bearer for the same hire is refused. Firing the hire
waits for pending issuance and revokes the worker before returning success.

## Worker protocol

1. Send a nonblank message of up to 8 KiB. The turn key is the hire ID
   plus its sequence. Creation accepts name and model labels up to 256 bytes
   each and optional instructions up to 16 KiB.
2. Call `hires.claim` with the hire ID. Only the oldest outstanding turn
   can run. The result includes the message, model, instructions, current
   memory, lease UUID and a two-minute expiry. Keep the lease private.
   For longer turns call `hires.renew` with the same ID and lease before
   expiry. It returns a new expiry up to two minutes ahead, capped at
   twelve minutes from claim. Only the active worker can extend a live lease.
   An empty queue, a busy hire and inaccessible work all return
   `unavailable`. Back off between polls.
3. Call `hires.finish` with the ID, lease, nonblank reply (up to 8 KiB)
   and full replacement memory (nonblank, up to 64 KiB). One transaction
   commits the reply and increments the memory revision. For a terminal
   failure send `failed: true` and omit both strings. This advances the queue
   with memory unchanged.
4. Abandoned leases expire. A new claim retries the same turn with a fresh
   lease. After three expired attempts, the next claim marks the turn
   failed without changing memory and returns `unavailable`. Poll again
   for the next turn. Pausing resets the attempt count.
   Stale and duplicate finishes cannot commit. Execution can repeat,
   so deduplicate external effects by hire ID and sequence. A lost finish
   response leaves the outcome uncertain. Check history as the owner before
   resubmitting a message.

[worker.RunOne](worker/worker.go) takes an authenticated invoker and a
runner callback. It keeps the lease private and renews halfway through
each lease. Runner errors and the ten-minute runner timeout trigger a
failed finish without partial output. The extra two minutes in the
server limit leave time for the final request. Parent cancellation or
renewal failure cancels the runner and leaves unfinished work for retry.
Runners must honor cancellation. Late output is ignored. Configure
transport timeouts on the invoker separately.

## Verification

From the repository root, run `go test -race -count=1 ./mods/hires/...`
for input validation and mock relay tests. See [the integration suite](../../e2e/mods/hires/README.md)
for relay, storage and mock worker coverage.

## Bundled worker

Run one `bin/cdrop-hire-worker` from the native archive per hire. As the
owner, call `hires.workerKey` with the active hire ID. Supply the returned
one-hour bearer as `HIRE_WORKER_KEY` through private process configuration.
Revoke the existing credential before replacing it. The process exits
on credential expiry or revocation, including when the owner fires the hire.
It never mints or renews credentials. For automatic rotation use the
[separate owner supervisor](../../cmd/cdrop-hire-supervisor/README.md)
with a private key file. Never provide the owner session to the worker.

Set these additional environment variables before starting the executable.

| Variable | Value |
| --- | --- |
| SERVER_URL | Organization relay origin |
| HIRE_ID | UUID of the hire assigned to this worker |
| HIRE_MODEL | Exact model label in hire settings |
| HIRE_MODEL_URL | Full Chat Completions endpoint supporting JSON object mode |
| HIRE_MODEL_KEY | Optional provider bearer, separate from the worker credential |

Use HTTPS or HTTP on a loopback IP. The worker sends instructions, sender
memory and the current message to the configured endpoint. Every authorized
sender can cause calls billed to that provider account. Only configure a
provider authorized for this data and spend. Shell access is unavailable. Tools require explicit grants.

The worker polls idle or paused hires once a second, drains queued turns
in order and backs off up to 30 seconds on transport errors, temporary
authentication outages and busy, timeout, canceled or internal relay errors.
An HTTP 401 or a permanent method rejection stops the worker. Read replies with `hires.history`.
A model mismatch, provider error, 90-second request timeout or invalid
JSON result marks the turn failed without writing memory. Pause and fire
fence commits but cannot undo an already dispatched provider call.
SIGINT or SIGTERM cancels work and leaves an unfinished lease to expire.
A retry can incur another provider charge.

With a disposable `CONTEXT_DROP_TEST_POSTGRES` set, run
`go test -race -count=1 ./cmd/cdrop-hire-worker ./e2e/server` to exercise
the bundled executable with a loopback provider and synthetic credentials.

## Background events

One active subscription per hire can follow verified webhook deliveries in
the native provider inbox. The worker polls on its existing idle claim loop.
There is no separate scheduler. A subscription can incur model costs for
each matching delivery. Check channel membership, consent to model processing
and spend limits before enabling one.

1. Connect the provider and check its account ID. The subscription owner
   needs permission to invoke the provider's feed method. Separately grant
   the worker principal the same exact method, such as `slack.feed`. A worker
   bearer can reach the feed only through its own idle claim. A direct feed
   permission for a human is installation-wide.
2. As the hire owner call `hires.subscribe` with the hire ID, provider,
   account-qualified target and exact case-sensitive kind. For example,
   `{"id":"<hire UUID>","provider":"slack","target":"T123/C123","kind":"message"}`.
   Use the provider's verified event fields. Linear supports `Comment` for
   `organization/issue-uuid`. GitHub supports events such as
   `pull_request.merged` and `check_run.completed` for
   `installation/owner/repo#number`. There are no wildcard filters.
3. Use `hires.subscription` with the hire ID to inspect the revision,
   installation generation and last claimed inbox cursor. Status is
   `pending` until polled, `ready` after successful polling and
   `unavailable` after a failed authorization or feed lookup. It describes
   the last poll, not the current worker process. A new subscription
   starts at the current tip. Replacing it discards the previous backlog.
   A disconnect or new OAuth installation invalidates its generation even
   for the same account. Routine token refresh preserves the generation.
   Every event claim requires the owner and worker to retain feed access.
   Feed grants may be direct or delegated by a registered person. A machine,
   key or agent as the sole delegator cannot authorize background delivery.
   The host checks owner and delegator membership, the worker credential,
   policy revision and installation generation under database row locks
   held through the lease commit. If an unrelated
   role edit changes the revision first, the next poll checks both grants again.
4. Read the result in owner history or activity. The trigger sender is
   `event:<subscription revision>:<cursor>`. Event turns get hire instructions,
   bounded event text, empty memory and zero tools. Long event text is shortened
   to fit the turn. Oversized metadata becomes an omission notice. No automatic reply is sent. The result never updates
   owner or delegate memory. Delivery and lease creation commit together.
   A lost or interrupted event lease fails on the next eligible claim,
   without another model attempt.
5. Call `hires.unsubscribe` with the hire ID to stop future delivery.
   Pausing, a worker outage or a missing feed permission suspends delivery
   and preserves the cursor. Restoring access can process accumulated events.
   Unsubscribe before withdrawing access to discard that backlog. Previously
   dispatched work and stored history remain. Fire removes the subscription.

## Machine tools

Only the hire owner's own messages can use these methods. For each action,
the organization must grant the worker the exact invoke permission and
the owner must authorize the same method and literal target in
`hires.setTools` with their own `person:<uuid>` sender. A delegate cannot use
the grant. The server checks active machine registration, credential and
ownership at dispatch. Agent IDs and machine IDs include their prefixes.

| Method | Target | Result |
| --- | --- | --- |
| `agents.hireStart` | `machine:<uuid>/codex` or another canonical harness kind | Queued agent ID |
| `agents.hireRead` | `machine:<uuid>/agent:<uuid>` | Agent state and latest output snapshot |
| `agents.hireStop` | `machine:<uuid>/agent:<uuid>` | Stop request or final state |

Start accepts a prompt only. The daemon uses the normal noninteractive
harness adapter, local environment, permissions and working directory.
An enabled harness can run code, access local data and incur charges. Grant
start only on a machine prepared for this purpose. A queued receipt does
not establish execution. To allow follow-up, inspect the issued agent ID in
activity and configure read or stop separately for a later turn. Output can
become model input. Removing a grant does not cancel an already queued launch.

## Tool errors

A temporary busy, unavailable or timeout response from a recognized provider
read, or a read larger than 64 KiB, can return a fixed `read_failed` observation
without raw diagnostics. The model can explain the limitation or make a
different permitted read within the same four-step budget. Permission errors,
cancellation, unknown errors and uncertain writes still end the turn.
