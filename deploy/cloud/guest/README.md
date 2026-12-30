# Pi guest

Build a dedicated Debian 13 Incus image with incus-agent, systemd, no swap and the matching Linux cdrop at `/usr/local/bin/cdrop`. Run `NODE_ARCHIVE=/absolute/path/to/verified-node24-linux.tar.xz ./install` as root. The service stays disabled until bootstrap. Mount one private volume at `/workspace` per agent. Snapshot only that volume, never RAM or the VM. Discard the root disk on sleep.

## Local grants without a broker

Mount an operator-controlled JSON array on every server replica outside the guest, readable only by the server account (0400 or 0600, maximum 1 MiB). Set `CDROP_CLOUD_GRANTS_FILE` to its absolute path and leave both broker variables unset. The server reads the file on every bootstrap. Replace it atomically to rotate grants. Use one entry per exact scope. These example values are synthetic.

```json
[
  {
    "org": "acme",
    "user": "u_example",
    "member_since": "2026-12-01T00:00:00Z",
    "repo": "octo/one",
    "expires": "2027-01-01T00:00:00Z",
    "repository_app": 42,
    "credentials": {
      "opencode": {"opencode": {"type": "api", "key": "synthetic"}},
      "extensions": {"example.ts": "export default function example() {}"}
    }
  }
]
```

1. Verify the intended org and user. Copy `org`, `user_id` and the exact `added_at` string from the authorized `org_members` row into `org`, `user` and `member_since`. A later membership needs a new grant. Use the exact requested repository spelling or an explicit empty string for a session without a repository. Set an RFC3339 expiration.
2. Supply one dedicated provider credential and optional trusted extensions. For Codex replace the opencode entry with `"codex":{"tokens":{"access_token":"<JWT>","refresh_token":"<refresh>","account_id":"<account>"}}` or `"codex":{"OPENAI_API_KEY":"<key>"}`. The file authorizes distribution to the guest. Provider-side limits still apply. The server has no authority to export saved hire subscriptions or sign in on the user's behalf. Keep the file current as tokens rotate.
3. Omit `repository_app` for unauthenticated public clones or sessions without a repo. For authenticated access use the managed server with its bundled GitHub extension and a connected GitHub App. Set `repository_app` to the **installation ID** linked to this org. The installation must cover this repository and allow contents and pull requests write plus issues, checks, statuses and actions read. This delegates write access to the guest. Enforce branch and merge restrictions on the repository. Personal access tokens and remote extensions cannot satisfy this grant.
4. An expired, missing or duplicate entry blocks issuance. Removing a grant prevents subsequent boots. It does not stop a running guest or revoke already issued credentials. Stop the guest and revoke affected credentials for immediate removal. Installation tokens are minted on bootstrap only. A long-running session may need a fresh wake after token expiry.

## Optional external issuer

Set `CDROP_CLOUD_CREDENTIALS_URL` and `CDROP_CLOUD_CREDENTIALS_TOKEN` on the server. The external HTTPS broker receives a bearer-authenticated POST with `org`, `user` and `repo` (empty or owner/repository). It must authorize each request and return only the requested user's grant. No broker is bundled. Response fields are

- `codex` with Codex auth.json tokens or OPENAI_API_KEY, or `opencode` with selected auth.json API entries or OpenAI OAuth, or `pi` with selected native Pi auth.json entries. Supply one provider unless selecting a model explicitly.
- Optional `github` with a short-lived installation token restricted to that repo for issues, branches, PRs and CI reads.
- Optional `extensions` mapping standalone .ts or .js filenames to trusted user source.

## Guest lifecycle

The VM manager executes `/usr/local/bin/cdrop-guest` as root with one JSON object on stdin. It includes the grant as `credentials`, plus `server` (HTTPS), `org`, `machine`, `token`, `repo`, `session_id` (UUID), optional `model` and `resume`. Keep stdin out of logs. First launch uses daemon start in /workspace/repo with tmux and `pi --no-approve --session-id UUID`. On wake the guest reconnects the same ID using /workspace/.sessions. Pi commits history after a model response. A crash before that can lose the in-flight turn.

The pi account's home, model auth, machine membership and gh config live under /run/cdrop on tmpfs. The daemon accepts ordinary org messages and limits starts to the owner. Pi, its extensions and tools all run as this account and can read its credentials. Code or tool output can copy them into files or transcripts. Treat the whole agent as a trusted principal. Use dedicated revocable grants, never a person's full credential store. Refreshes made inside Pi disappear on shutdown. Each wake needs valid credentials from the configured source.

Run `python3 -B -m unittest` here with gh installed and `go test ./server/cloudvm` at the repository root.
