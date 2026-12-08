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

## Transport: REST v3 first, ACP later

The prototype uses REST polling. ACP is the better wire in principle, but:

1. **Credentials.** The credential an org would give Context Drop for shared automation is a
   service-user key, and ACP refuses those unless Cognition enables it. ACP needs a person's PAT,
   which enterprises disable by default and force to expire. REST takes either.
2. **Shape.** A provider in `cli/internal/agents` answers `Discover`, `Transcript`, and `Send`, one
   call at a time, from whichever process asks: the CLI, the daemon, or the pool. REST maps onto that
   directly: `GET /sessions/{id}`, `GET …/messages`, and `POST …/messages`. ACP needs one long-lived
   socket per org, held by the daemon, with re-attach and server-request handling. That is a
   daemon-side subsystem, not a provider.
3. **Stability.** ACP is documented as unstable. REST v3 is the supported API.

ACP is the upgrade path once a PAT is available: the daemon holds a socket, turns
`AgentMessageChunk` and `StateUpdate` into transcript entries and status, and the provider reads from
the daemon instead of polling. `github.com/coder/websocket` is already in `go.mod`. Nothing in the
provider's interface has to change.

## What the prototype adds

- `cli/internal/devin`: a small v3 client (`Create`, `Get`, `Messages` with every page, `Send`, and
  `Terminate`) and the credential loader. Errors carry the status and a short body, never the key.
- `cli/internal/agents/devin.go`: the `devin` provider (ID prefix `dv-`, Delivery `devin api message`).
  - **Discover** lists the sessions this machine started, from `~/.context-drop/devin-sessions.json`,
    with a `GET` each for status. It does not list every session in the Devin org: only the ones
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

Against real Devin, from `cli/`:

```sh
go build -o /tmp/cdrop ./cmd/cdrop
/tmp/cdrop devin login --org org-...          # asks for the cog_ key without echoing it
/tmp/cdrop devin status
/tmp/cdrop start devin --name hello --prompt "Reply with hello world. Do not open a PR." --wait
/tmp/cdrop list --local                        # dv-... devin, WHERE "devin cloud"
/tmp/cdrop send hello --wait "Now say goodbye."
/tmp/cdrop stop hello                          # terminates the session on Devin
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

## Gated and unverified

- **Not run against real Devin.** No credential was available, and Slack is not connected for this
  org, so Avyay could not be asked through `cdrop send @avyay`. The client is tested against an
  `httptest` server built from the OpenAPI shapes.
- **Timestamp units.** `created_at` and `updated_at` are integers, and the spec gives no unit. The
  code takes values above 10^12 as milliseconds and the rest as seconds.
- **Message echo.** `WaitForReply` finds the sent message in the transcript by its opening text. That
  assumes Devin lists our `POST …/messages` text verbatim as a `source: user` message. The initial
  prompt is assumed to be listed the same way.
- **Rate limits** are undocumented. Discover makes one `GET` per recorded session each time it runs,
  and the daemon runs it often. A real deployment wants caching or the ACP stream.
- **ACP** needs a PAT, and for enterprise accounts a PAT policy. Service-user ACP needs Cognition's
  account team.
- **Org-wide reach.** Sessions are shared through the machine that started them, like any other
  agent. A Devin session belongs in the org server, so it survives that machine going to sleep, but
  that needs the org's key held sealed on the server (as `persistent` does with `host.Seal`). That is
  the next step if the prototype holds up.
- **Cost.** Every session uses ACUs. `max_acu_limit` is not set yet.
