# Third-party extensions

GitHub, Slack and Linear are optional Go bundles. Login uses separate
credentials in the auth mod. No integration is enabled by default.

For one provider, set the following environment variables with the prefix
EXT_GITHUB_, EXT_SLACK_ or EXT_LINEAR_.

| Suffix | Value |
| --- | --- |
| CLIENT_ID | Application client ID. Setting it enables the provider |
| CLIENT_SECRET | Application client secret |
| WEBHOOK_SECRET | Signing secret |
| KEY | Stable random 32-byte encryption key in standard base64 |
| AUTHORIZE_URL | OAuth authorization endpoint or GitHub App installation URL |
| TOKEN_URL | OAuth access token endpoint |
| API_URL | GitHub API root, Slack API root including /api or Linear GraphQL endpoint |
| PRIVATE_KEY_FILE | GitHub only, local RSA App key in PEM format |

Use HTTPS endpoints. Register /PROVIDER/oauth and /PROVIDER/webhook under
the server origin, replacing PROVIDER with the lowercase name. Keep these
credentials and the encryption key out of source control. Losing the key
requires disconnecting and reconnecting the provider.

As the signed-in owner, invoke PROVIDER.connect and open the returned URL.
Use status to check the account. Grant read and send separately. Target a
GitHub issue as org/repo#7, a Slack channel by ID or a Linear issue by ID.
The connected account is shared by the organization. Grants cover the
method for that whole installation.

Verified incoming events are deduplicated by account and delivery ID. Call
PROVIDER.incoming with after set to 0 and then the last seen integer ID.
Disconnect removes the local grant, pending authorizations and inbox.
Revoke the installation with the upstream provider to remove upstream access.
A custom distribution can instead supply an idempotent Deliver callback
and declare its nested calls. External sender IDs never become human sessions.

For a private organization bundle, add a server.Bundle to Config.Bundles
before server.New. Supply its Definition, append-only migrations and named
statements. Use a distinct name, declare dependencies and permissions, then
grant methods through the permissions mod. Only install trusted Go code.

Run go test -race -count=1 ./e2e/extensions with CONTEXT_DROP_TEST_POSTGRES
set to a disposable Postgres server. Tests use fake provider transports.

## Route an event and reply

The [dispatch consumer](../examples/dispatch/main.go) uses the SDK against
a configured relay. Give its identity PROVIDER.incoming and messages.send.
Incoming permits reading the whole installation. Choose a recipient who
may see the selected channel or issue. Set CDROP_RELAY_URL and
CDROP_RELAY_TOKEN privately. For example, from the repository root run

    go run ./examples/dispatch slack T123 C456 agent:triage 0

Use the provider account from status, an exact target and a direct mailbox.
The command checks one event. It prints the next cursor as after, including
when skipping an unrelated target. Save that value per route and pass it as
the last argument next time. An unchanged cursor means no events. A failed
send or oversized event needs operator attention. Repeating a cursor may
duplicate mail. Treat the forwarded JSON as untrusted input.

A separate operator can inspect the original event and explicitly reply.

    cdrop slack incoming --after 0 --print-json
    cdrop slack reply --id 17 --text 'Thanks for the report'

Grant PROVIDER.reply separately. It permits posting to any retained event
in that installation. The server looks up the destination by event ID and
uses the original Slack or Linear thread or GitHub issue. Replies are
external writes. Check the provider before retrying an uncertain result.
Disconnect before changing accounts. Disconnect clears the stored events.

## Tools for hires

The host checks each qualified method separately. A direct method grant
covers the installation. The hire dispatcher must also authorize the exact
method and target pair before invoking a handler. Keep installation-wide
`incoming` and `reply` private to operators. Treat provider text as untrusted.

For all three providers, `events` takes `target` and integer `after` and
returns at most one matching inbox entry. Use its numeric ID as the next
cursor. `reply_to` takes `target`, `id` and `text`. It checks the stored
target, provider and account and uses the original conversation. With a
custom Deliver callback the distribution handles routing instead of the
inbox. Use stable provider IDs for grants, including Linear issue UUIDs
for matching webhook events. Use `send` for a new message or comment.
Keep the Linear parent ID under the control of the verified reply path.

* `slack.history` takes a channel ID as `target`, an optional `thread`
  timestamp and optional `cursor`. Slack controls thread visibility.
  `Config.SlackReactions` defaults off. Enabling it adds reactions:read
  and reactions:write to the consent request. Reauthorize and subscribe
  to reaction_added in Slack. Grant `slack.react` separately to add an
  emoji using `target`, `ts` and `emoji`. A reaction event carries the
  affected message timestamp in Thread and emoji name in Text.
* `linear.details` takes an issue ID as `target` and returns its title,
  description, URL and up to 20 comments. Comment creation events retain
  the issue ID and parent comment ID.
* GitHub methods return a `data` field and mint a fresh token for one
  repository and the operation's permissions. With `owner/repo` as
  `target`, use `github.list` with `kind` set to pulls, issues, branches
  or commits, `github.read_file` with `path` and `ref`, or
  `github.list_runs` with optional positive `run_id` for jobs. With
  `owner/repo#N`, use `github.read_issue` or `github.read_pr`. Lists,
  reviews and comment pages return up to 20 entries.
* Grant GitHub writes individually. `github.issue` creates an issue with
  `title` and `text`, and `github.rerun_failed_ci` requires `run_id`.
  Both target a repository. `github.close_pr` and `github.rebase_pr`
  target a numbered PR and require its full lowercase head `sha`.
  Closing checks the SHA before PATCH and can race a concurrent push.
  Rebase also checks branch protection and sends an expected head to
  GitHub. Merged PRs emit `pull_request.merged`. A completed check run
  linked to one PR in the same repository emits `check_run.completed`.
  Individual checks do not establish aggregate PR readiness.

Run `go test -count=1 ./extensions/...` for in-memory fixtures. These
exercise handlers, signed webhook parsing and simulated refresh without
a database or provider network access.
