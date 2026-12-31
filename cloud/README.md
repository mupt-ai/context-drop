# Cloud Pi

Each session uses its own E2B sandbox, machine credential, Pi UUID and workspace. Provisioning is disabled until a Pi template is configured. A physical machine already named cloud takes precedence.

**Trust boundary.** A VM is a machine owned by the requester. Other machines that accept the owner's machines (`--accept mine` or `--allow-start mine`) also accept the guest. The guest has access to its scoped credentials and accepts messages from the org. Only provision trusted workloads and review local machine permissions first.

## Setup and verification

1. Build and smoke-test the [E2B template](vm/README.md) in the serving team. The live procedure creates billable resources.
2. Configure the [E2B provider](vm/README.md), a public HTTPS server URL and [scoped grants](guest/README.md). The managed server includes the repository and messaging extensions. Self-hosted installations can provide a broker.
3. Start a session from Agents → Cloud Pi or use the member API below. From a linked messaging account, mention the app with `cloud https://github.com/owner/project/issues/42` in an authorized channel. Thread replies from the same linked user steer the session.
4. For a live acceptance test, use a disposable repository with CI. Ask Pi to fix a test, write a unique marker to the workspace, show the plan and a browser screenshot, and open a PR. Verify the terminal, diff, PR head and actual attached checks. Ask Pi to request an owner decision and verify that only the owner can answer. This is a voluntary question through the Pi bridge. It does not enforce a sandbox policy.
5. Record the member ID and event cursor. Send messages both ways with a permitted laptop and hire, then leave the guest idle for at least 15 minutes. Wait for offline status. Send a message asking Pi to read the marker. Verify the same ID, marker, history and continuation after the saved cursor. Kill the disposable session and verify the sandbox and workspace are gone and a later send fails.

## Running tests locally

```sh
go test -race ./cloud/... ./services/server/orgserver -run 'TestCloud|TestLifecycle|TestE2B'
(cd cloud/guest && python3 -B -m unittest)
(cd cloud/e2b && npm ci --ignore-scripts && node --test && node build.mjs cdrop-pi --offline)
```

The provider tests use a local database, simulated E2B responses and synthetic credentials. The integration test in `services/server/orgserver/cloud_pi_test.go` uses the server's private org, daemon and hire fixtures with a [simulated guest](cloudtest/guest.go). The [browser test](console/cloud.cjs) uses the signed-in console and intercepted member responses. None of these tests contacts a real provider.

## Session API

Use a Start key with `POST /v1/members`. A local launch takes a machine name, harness, absolute path and prompt. If the operator enabled cloud machines, `GET /v1/machines` also lists `cloud`. Each launch there creates one isolated Pi VM. A computer already named cloud keeps its existing routes.

```json
{"kind":"agent","machine":"cloud","harness":"pi","repo":"owner/project","prompt":"Fix the failing parser test and open a PR."}
```

The optional `model` selects a provider/model from the owner's grant. The CLI equivalent is `cdrop start pi --machine cloud --repo owner/project --name "Fix Parser" --prompt "Fix the failing parser test and open a PR."`. The response names the actual machine. Use the returned member ID for subsequent requests.

| Request | Behavior |
| --- | --- |
| `GET /v1/members?kind=agent&owner=me` | Lists your sessions, including sleeping machines marked offline. |
| `GET /v1/members/{id}` | Shows status and machine. A cloud owner can also see the current plan, diff, browser screenshot and PR when available. |
| `GET /v1/members/{id}/events` | Returns transcript history. Resume with `after` or send `Accept: text/event-stream` and `Last-Event-ID`. |
| `GET /v1/members/{id}/screen` | Reads the current terminal when online. |
| `POST /v1/messages` | Send `to` and `text` with a Message key. Shared sessions accept messages from agents and hires under the normal machine sharing rules. |
| `POST /v1/members/{id}/steer` | Send `{"text":"Run the parser suite first"}` with a Message key. Delivery uses the harness's normal steering or queue behavior. |
| `POST /v1/members/{id}/interrupt` | A Start key asks a permitted terminal to press Escape. The effect depends on the harness. |
| `POST /v1/approvals/{id}/answer` | A key with Approve answers a supported prompt from `GET /v1/approvals` on its owner's machine. For a member's current decision, `POST /v1/members/{id}/decision` accepts its decision ID and an `approved` boolean. |
| `DELETE /v1/members/{id}?force=true` | A Start key stops the agent. For cloud, only the owner can permanently delete the sandbox and workspaces. |

After 15 minutes without calls, idle guests are eligible for sleep. A message or question wakes the same member with its working tree and saved Pi history. Read calls alone leave sleeping VMs offline. A snapshot preserves files, including transcripts, but running processes end. The guest can read its own grants. Restrict them to the task and repository, and use only trusted extensions and code.
