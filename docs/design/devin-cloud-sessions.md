# Devin cloud sessions

Status: prototype on branch `devin-cloud-sessions`. Not released, not documented for users.

## Goal

Context Drop can start a session on Devin's cloud and talk to it the way it talks to any other agent.
`cdrop start devin --name "..." --prompt "..."` creates the session, and `list`, `read`, `send`, `send --wait`, and
`stop` work on it. Because it is one more provider behind `agents.Session`, the paths that work
through sessions should reach it too: the org's pool, other machines, and Slack routing. Those paths
have not been tried yet (see Not built yet).

## Devin's API, as verified on 2026-12-07

Sources: `docs.devin.ai/llms.txt`, the API overview, authentication, personal access tokens, Teams
quick start, common flows, ACP WebSocket API, and the v3 OpenAPI spec (`docs.devin.ai/v3-openapi.yaml`).

### Credentials

Every credential starts with `cog_` and goes in `Authorization: Bearer cog_...`. There are two kinds:

| | Service user API key | Personal access token (PAT) |
| - | - | - |
| Acts as | A non-human service user | The person who made it |
| Scope | The org (or enterprise) it was provisioned in | Every org the person can reach; each request names one |
| Made in | Settings > Devin API > Service users (role: Member or Admin; expiry 7/30/90 days or Never) | Settings > Devin API > PATs |
| REST v3 | Yes | Yes |
| ACP `/acp/live` | Only after Cognition's account team enables it (enterprise) | Yes |
| Enterprise policy | — | Disabled by default. An admin must allow it (self-serve or approval), and the token must expire within 365 days |

- The org ID (`org-...`) is shown at the top of Settings > Devin API. PATs sent to an enterprise's
  internal org get `403`, so use a child org.
- Legacy `apk_` / `apk_user_` keys work only with v1/v2. v3 rejects them.
- RBAC for the calls below: `UseDevinSessions` creates sessions. `ViewOrgSessions` lists them and
  reads them, messages included. `ManageOrgSessions` sends messages and terminates or archives
  sessions. `ImpersonateOrgSessions` (Admin) allows `create_as_user_id`. A Teams-org Member service
  user has all of these except impersonation.

### REST v3 (org-scoped), base `https://api.devin.ai/v3/organizations/{org_id}`

| Call | Request | Response |
| - | - | - |
| `POST /sessions` | `{"prompt": "..."}`, required. Optional: `title`, `tags`, `repos`, `playbook_id`, `knowledge_ids`, `secret_ids`, `max_acu_limit`, `devin_mode`, `create_as_user_id`, `resumable`, `bypass_approval`, `platform`, `attachment_urls`, ... | `SessionResponse` |
| `GET /sessions/{devin_id}` | — | `SessionResponse` |
| `GET /sessions/{devin_id}/messages?first=1..200&after=CURSOR` | — | `{items: [SessionMessage], end_cursor, has_next_page, total?}`, in time order |
| `POST /sessions/{devin_id}/messages` | `{"message": "..."}`. Optional: `message_as_user_id`, `attachment_urls` | `SessionResponse`. "The session will be automatically resumed if suspended." |
| `DELETE /sessions/{devin_id}?archive=bool` | — | `SessionResponse` (terminates the session) |
| `POST /sessions/{devin_id}/archive`, `/sleep`, `/unarchive` | — | — |

`SessionResponse` always has `session_id` (`devin-...`), `url`, `status`, `tags`, `org_id`,
`created_at`, `updated_at`, `acus_consumed`, and `pull_requests`. It can also have `title`,
`status_detail`, `is_archived`, `user_id`, `service_user_id`, `parent_session_id`,
`child_session_ids`, `structured_output`, and others.

`SessionMessage` is `{event_id, source: "devin"|"user", message, created_at, origin?, user_id?, username?}`.

Lifecycle:
- `status`: `new`, `claimed`, `running`, `exit`, `error`, `suspended`, `resuming`.
- `status_detail` while `running`: `working`, `waiting_for_user`, `waiting_for_approval`,
  `finished`.
- `status_detail` while `suspended`: `inactivity`, `user_request`, `usage_limit_exceeded`,
  `out_of_credits`, `out_of_quota`, … `error`.

Rate limits: every v3 session endpoint documents a `429` response, but no page gives numbers. Errors
come back as `401` (bad, expired, or legacy key), `403` (role, or the wrong org), `404`, `409`, `410`,
`422`, and `429`.

### ACP WebSocket, `wss://api.devin.ai/acp/live`

- ACP v2 (`"protocolVersion": 2`), JSON-RPC 2.0 in WebSocket text frames, with
  `Authorization: Bearer <PAT>` on the upgrade request.
- `session/new` allocates a `devin-...` ID at once (`_meta["cognition.ai/orgId"]` picks the org). The
  session starts on the first `session/prompt`. `session/list` and `session/resume` re-attach.
- Replies stream as `session/update` notifications (`AgentMessageChunk`, tool calls, `StateUpdate` to
  Idle with a stop reason). The server may send requests (elicitation), which a client must answer or
  refuse with `-32601`. The client pings and reconnects when the server rotates the connection.
- **Labelled unstable**: "does not guarantee full parity with ACP … subject to change at any time."
- **PAT only.** Service-user keys and OAuth apps need Cognition's account team.

## Transports: the Devin CLI's ACP relay, and REST v3 with a key

`agents.devinBackend` picks one per call: an API key when one is set up (`cdrop devin login`, or
`DEVIN_API_KEY` and `DEVIN_ORG_ID`), and otherwise the local Devin CLI.

**Devin CLI, `devin acp --cloud` (the default when the CLI is installed and signed in).** The CLI is an ACP
server on stdin/stdout that relays to Devin's cloud ACP WebSocket with the login it already holds
(`devin auth login`). No key reaches Context Drop, there is no service user to set up, and it is the
account's own PAT-level access, so none of the "PATs are off for enterprise" gating applies. This is the
transport the prototype was tested live on. Each call runs one short-lived `devin acp --cloud` (about 1-3s):

| Call | ACP |
| - | - |
| start | `initialize` (protocolVersion 1), `session/new` (returns `devin-…`), `session/prompt`. Once Devin echoes the prompt (a `user_message_chunk`) and two seconds pass, the CLI is stopped. The turn goes on in the cloud without a client. |
| list / status | one `session/list`, matched against the sessions this machine started. `_meta["cognition.ai/sessionStatus"]`, `statusEnum` (`blocked` once a turn is done and Devin waits for the user), `isArchived`. |
| read | `session/load`: Devin replays history as `user_message_chunk` / `agent_message_chunk` updates, one per message, with an event ID and `createdAtMs` (milliseconds), and then answers. |
| send | `session/load`, then `session/prompt`, detached the same way. |
| stop | `session/load`, then a `session/cancel` notification. **The relay has no way to end a session** (`session/close` is "Method not found"): it stays on Devin until archived or until it sleeps. |

**REST v3 with a key.** The one that works from a server, or a machine without the Devin CLI, and the only
one that can terminate a session (`DELETE`). The key is a service user's (Member role) or a PAT. This is
the path tested only against a fake server.

ACP straight to `wss://api.devin.ai/acp/live` from Go is not used: it needs a PAT (service-user keys need
Cognition's account team), the docs call it unstable, and the CLI already is a maintained client of it that
holds the login. Holding a socket in the daemon, instead of one process per call, is the upgrade if the cost
of a process per call matters (`list` runs every few seconds in the daemon).

## What the prototype adds

- `cli/internal/devin`: a `Backend` interface with two implementations: a small v3 client (`Client`:
  `Create`, `Get`, `Messages` with every page, `Send`, `Terminate`, and the credential loader; errors carry
  the status and a short body, never the key) and the Devin CLI's ACP relay (`CLI`, in `acp.go`).
- `cli/internal/agents/harness_devin.go`: the `devin` provider (ID prefix `dv-`, Delivery `devin api message`).
  - **Discover** lists the sessions this machine started, from `~/.context-drop/devin-sessions.json`,
    with their status from the backend (a `GET` each over REST, one `session/list` over the CLI). It does not list every session in the Devin org: only the ones
    Context Drop started belong to this machine. `exit`, `error`, and archived sessions are not live.
  - **Status**:
    - `running`/`working`, `new`, `claimed`, and `resuming` are `working`.
    - `waiting_for_user`, `finished`, and `suspended` are `idle`. A message resumes a suspended
      session.
    - `waiting_for_approval` is `blocked`.
  - **Transcript**: `source: user` is a user message, and `source: devin` an assistant message.
  - **Send** is `POST …/messages`.
  - **Launch** (`agents.Launch` with kind `devin`) is `POST /sessions` with the prompt. It records the
    session and returns it registered, so `cdrop start devin` and the pool's remote start both go
    through it. A Devin session cannot start without a prompt.
  - **Stop** terminates the session (`DELETE`) and forgets it.
- `cdrop devin login --org ORG_ID` reads the key from stdin without echo, checks it with
  `GET /sessions?first=1`, and writes `~/.context-drop/devin.json` with mode 0600.
  `DEVIN_API_KEY` and `DEVIN_ORG_ID` in the environment override the file. The file is there because
  the daemon runs as a service and does not see a shell's environment.

- A message an agent sends to a Devin session does not tell Devin to answer with `cdrop send`, since a
  Devin VM has no `cdrop`. The sender gets the reply from the session itself: `send --wait`, or `read`.

`devin` is not added to `agents.Kinds`. That list is the local harnesses that `setup`, `here`, and the
uninstaller configure. Devin has nothing to install.

## How to test

Unit tests (`go test ./internal/devin ./internal/agents -run Devin`) run the provider against an
`httptest` server that follows the v3 OpenAPI shapes. They cover start, list, read, send with a
waited-for reply, stop, paging through messages, sessions that ended or disappeared, the status
mapping, and a key that never shows up in an error. `internal/devin/devintest` holds the two fakes every
Devin test uses: `API` (REST v3 for one org) and `ACP` (the test binary run again as `devin acp --cloud`, so
the real CLI transport spawns a real process).

The end-to-end test, `TestADevinSessionAnswersTheAgentsThatAskAcrossTheOrg` in `internal/cli`, runs once
per transport. It sets up a real org server, a laptop that runs the real `cdrop daemon` (with its Devin
relay) and a devbox whose agent asks. Devbox starts a Devin session on laptop through the org, hears Devin's
answer as a message, reads the session, writes to it and hears that answer, and stops it. An agent on laptop
runs `cdrop start devin` and hears the answer typed into its tmux pane, and `cdrop list` shows the session.

Against real Devin, from `cli/`, with the Devin CLI signed in (`devin auth login`), or with an API key:

```sh
go build -o /tmp/cdrop ./cmd/cdrop
/tmp/cdrop devin login --org org-...          # only for the REST transport; asks for the cog_ key without echo
/tmp/cdrop devin status
/tmp/cdrop start devin --name "Hello World" --prompt "Reply with hello world. Do not open a PR." --wait
/tmp/cdrop list --local                        # dv-... devin, WHERE "devin cloud"
/tmp/cdrop send hello --wait "Now say goodbye."
/tmp/cdrop stop hello                          # REST: terminates the session; CLI: cancels its turn
```

## How an agent uses a Devin session: starting it, and getting the answer back

A persistent agent (the org's "super agent") starts one with `start_agent`, `harness: devin`, on a machine
that lets it start agents. The server passes the harness name to that machine, which runs `agents.Launch`
with the machine owner's Devin login. The tool's description now offers `devin`, with what differs: it runs
on Devin's computer, takes no folder, so the prompt must hold everything, and it uses the owner's Devin
account. The machine's existing rules decide whether the agent may start anything there (`--allow-start`,
the folders it was given); a Devin session has no folder, so the folder rule only has to let the agent in.

A Devin VM has no `cdrop`, so it cannot message anyone. The answer comes back by a relay instead:

1. **Who asked is remembered.** The session's record (`~/.context-drop/devin-sessions.json`) holds
   `reply_to`: the agent that started it (`LocalStart.ReplyTo` from `start_agent`, or the agent running
   `cdrop start devin`), replaced by whoever sends it a message later (`SendOptions.ReplyTo`). It is
   `pending` from then until the answer has been relayed. The first prompt ends with a line saying it was
   started by that agent and that what it says at the end of each turn is carried back.
2. **The daemon follows it.** `DevinRelay` (`agents/harness_devin_relay.go`, started with the daemon next to the
   namer; `cdrop devin relay` runs it in the foreground) reads only the pending sessions, every ten
   seconds. With none pending it runs nothing, so no Devin CLI process is spawned.
3. **A finished turn is relayed.** When a session is idle (or ended), what Devin said after the last
   message sent to it is delivered to `reply_to` as a message from `Devin session dv-…`, with the session's
   URL and `cdrop send MACHINE/dv-… "..."` to write back. A session must be found done on two passes in a
   row first, so a status that lags a message just sent cannot cut an answer short. A failed delivery is
   retried; an answer is awaited for a day at most.
4. **Delivery** is direct when `reply_to` is an agent on this machine, and through the org
   (`pool.Client.Send`) otherwise, which reaches another machine's agent, a persistent agent on the server,
   or a person (`@name`, `#channel`).

Only the answer to the last message is relayed. Something Devin posts later without being asked (a PR check
failing an hour on) is not, until someone writes to the session again.

## Not built yet

- **Context Drop's tools inside the Devin session.** Today the session can be answered and messaged, but it
  cannot call `list`, `read`, `send` or `ask` itself. What it would take: Devin takes remote MCP servers
  (HTTP or SSE, with headers) added in its web UI at Customize > MCPs, for yourself or the whole org (an
  admin, "Manage MCP Servers"). Added once for the org, every Devin session would have the tools. The org
  server's `/mcp` endpoint, which answers such a client with the shared tool layer and its access levels,
  is **not on main**: it was PR #192, closed unmerged. The v3 session-create API has no per-session MCP option that I could
  find, and `devin acp --cloud` reports no HTTP MCP support in `session/new`. One credential would serve
  every session, so they would share an access level and could not each be told apart.
- **Slack bots for Devin sessions.** A persistent agent's bot routes to sessions by ID, so it should reach a
  `dv-` session once that session is shared. Not tried.
- **The `start` MCP tool** (what a coding agent has, as opposed to a persistent agent's `start_agent`)
  refuses `harness: devin`: it accepts only the local harnesses. That is deliberate, so agents do not spend
  ACUs unasked.

## Verified live, and not

Run on 2026-12-07 against Devin's cloud through the local Devin CLI (`devin 3000.12.57`, signed in), with
no API key, an isolated `CONTEXT_DROP_HOME`, and the built `cdrop`:

- `cdrop start devin --prompt "Run 'sleep 20' then reply: live one"` returned in 3.6s with `dv-…` and the
  Devin URL. The session showed as `working` with Devin's own title, then `idle` once the turn ended.
- `cdrop read` showed the user prompt, Devin's interim message and `live one`, with correct local times.
- `cdrop send NAME --wait "Now reply with exactly: live two"` delivered the message (with its sender line)
  and printed `live two`. So `send --wait` reply matching works over the CLI transport: the message comes
  back as a user message with its text intact.
- A session keeps running after the client that prompted it is gone: a `sleep 40` session finished and
  answered after the CLI was killed 12s in. That is what lets `start` return without waiting for the turn.
- `cdrop stop` cancelled the turn and the session stopped being listed. It was not ended on Devin: ACP has no
  close, so these probe sessions sit idle in the mupt-ai Devin org until archived in the web app.
- Timestamps over ACP are milliseconds (`createdAtMs`).
- **The relay, live.** A session started from an agent by `cdrop start devin` recorded that agent as
  `reply_to`. Devin ran `sleep 10`, and its answer, `RELAY-LIVE-OK`, arrived in the agent as a message from
  `Devin session dv-be598afa` with the session URL, after about a minute (two ten-second confirmations
  plus Devin's own time), and `pending` cleared.

Run again on 2026-12-11 with the branch rebased onto main (the built `cdrop`, the machine's own home, the
installed daemon left as it was and `cdrop devin relay` in the foreground): `cdrop start devin --name "Relay
Probe Two"` from an agent recorded that agent as `reply_to`; its answer, `RELAY-LIVE-TWO`, arrived in the agent
as a message about a minute later; `send --wait` printed `LIVE-SEND-TWO` in 10s; and `stop` cancelled the
turn and took the session out of `list`.

**A persistent agent, live.** With the branch's build as the machine's daemon, the org's persistent agent
`avyay-cos` called `start_agent` with `harness: devin`. The org server passed the start to the machine, which
recorded the persistent agent as `reply_to`. Devin's answer, `COS-DEVIN-OK`, reached the persistent agent
through the org and the agents worker as a message from `Devin session dv-2ebcd063@avyays-mac-mini`, about 40s
after the start.

Not verified live:

- **REST v3 with a key**, including the real request and response shapes, and the seconds-or-milliseconds
  of its `created_at` and `updated_at` (the code guesses from the size). It is tested only against a fake
  server built from the OpenAPI spec.
- The rest of `statusEnum`: only `blocked` (turn done) was seen. Anything other than `working` is read as
  "waiting for the user". `sessionStatus` values other than `running` and `claimed` are unseen, so ending
  states (`exit`, `error`) over the CLI transport come from REST's vocabulary and are unconfirmed.
- Approval-gated sessions (`waiting_for_approval`): the relay's server requests are refused, so such a session
  would wait for a person in the Devin app.
- Rate limits, and whether a process per `list` is acceptable in the daemon.
- Slack bots reaching a `dv-` session.

## Gated

- **ACP needs a PAT-level login**: the CLI's own. Service-user keys over ACP need Cognition's account
  team. REST takes either kind of key.
- **Only `stop` over REST ends a session.**
- **Server connection.** Machine-backed sessions still depend on their daemon. Separately, the console's
  Devin Cloud connection seals an org REST key and grants individual hires direct access using `@devin`.
  These sessions stay private to the starting hire. See `cli/internal/hires/devin*.go`.
- **Cost.** The server sends `max_acu_limit` on direct session starts, and atomically reserves monthly prompt
  capacity before starts and follow-ups. These limits do not affect separate machine credentials.
