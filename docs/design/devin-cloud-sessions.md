# Devin cloud sessions

Status: prototype on branch `devin-cloud-sessions`. Not released, not documented for users.

## Goal

Context Drop can start a session on Devin's cloud and talk to it the way it talks to any other agent.
`cdrop start devin --prompt "..."` creates the session, and `list`, `read`, `send`, `send --wait`, and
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
- `cli/internal/agents/devin.go`: the `devin` provider (ID prefix `dv-`, Delivery `devin api message`).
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
mapping, and a key that never shows up in an error.

Against real Devin, from `cli/`, with the Devin CLI signed in (`devin auth login`), or with an API key:

```sh
go build -o /tmp/cdrop ./cmd/cdrop
/tmp/cdrop devin login --org org-...          # only for the REST transport; asks for the cog_ key without echo
/tmp/cdrop devin status
/tmp/cdrop start devin --name hello --prompt "Reply with hello world. Do not open a PR." --wait
/tmp/cdrop list --local                        # dv-... devin, WHERE "devin cloud"
/tmp/cdrop send hello --wait "Now say goodbye."
/tmp/cdrop stop hello                          # REST: terminates the session; CLI: cancels its turn
```

## Not built yet

- **Replies with no one waiting.** A Devin reply reaches the sender only if the sender waits for it
  (`send --wait`) or reads the session. Nothing pushes Devin's later messages to the agent or person
  who wrote to it. That needs a daemon loop that follows each session's messages and forwards new
  `source: devin` ones to the last sender. The ACP stream is the natural feed for it. Another way is
  to give Devin the org's Context Drop MCP server, so that Devin calls `send` itself.
- **Slack bots for Devin sessions.** A persistent agent's bot routes to sessions by ID, so it should
  reach a `dv-` session once that session is shared. This has not been tried.
- **Agents starting Devin sessions.** The `start` MCP tool refuses `harness: devin`: it accepts only
  the local harnesses (`harnessNames`). That is left as it is for now, so agents do not spend ACUs
  unasked. A persistent agent's `start_agent` reaches a machine's `agents.Launch` through the pool,
  which takes `devin`, but nothing offers it and it has not been tried. A machine's start rules
  (folders, `--allow-start`) say nothing about Devin either.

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
- The org's pool, other machines, and Slack bots reaching a `dv-` session.

## Gated

- **ACP needs a PAT-level login**: the CLI's own. Service-user keys over ACP need Cognition's account
  team. REST takes either kind of key.
- **Only `stop` over REST ends a session.**
- **Org-wide reach.** Sessions are shared through the machine that started them, like any other agent. A
  Devin session belongs in the org server, so it survives that machine going to sleep, but that needs a key
  (REST) held sealed on the server, as `persistent` does with `host.Seal`.
- **Cost.** Every session uses ACUs. `max_acu_limit` is not set yet.
