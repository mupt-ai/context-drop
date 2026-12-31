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
