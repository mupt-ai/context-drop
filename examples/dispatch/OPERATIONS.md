# Deliver provider events to one mailbox

Use `cmd/cdrop-dispatch` for scheduled delivery. The one-event example in
this directory still uses `incoming` and a caller-managed cursor. Stop it
before switching. Do not run both for the same route.

Set `CDROP_RELAY_URL` and supply `CDROP_RELAY_TOKEN` privately to the
process. Grant the operator `messages.send` and `PROVIDER.events`, not
`incoming` or external write access. Method grants cover the whole
installation; the consumer requests only one exact target. Use the account
from provider status and a stable target (Slack channel ID, GitHub
`owner/repo#number`, Linear issue UUID). Only use a direct `agent:` or
`person:` mailbox authorized to see the content. Route arguments may be
visible in process listings. Treat the forwarded JSON as untrusted data.

Use a dedicated, persistent directory under a trusted parent on a local
Unix filesystem supporting flock, atomic rename and directory sync. For
example, with the operator binary on PATH:

```sh
mkdir -m 700 "$HOME/triage-state"
cdrop-dispatch "$HOME/triage-state" slack T123 C456 agent:triage init 0
cdrop-dispatch "$HOME/triage-state" slack T123 C456 agent:triage run
```

Initialize **once**. Replace 0 with the last processed inbox ID to resume
an existing route; 0 includes retained history. Schedule only `run`. Each
run drains up to 100 events, prints JSON (`after`, `sent`) on success and
exits. Alert on nonzero exit. Earlier events in a failed batch may already
be committed. Read errors and oversized or mismatched events do not advance
the cursor. An oversized event blocks the route until handled separately.

Before sending, the consumer durably records the pending ID. A crash, send
error or invalid receipt can leave the route blocked even if no mail was
sent. Check the recipient mailbox for the envelope ID and delivery ID.
After confirming delivery or explicitly accepting a skip, clear **only**
the reported pending ID, for example:

```sh
cdrop-dispatch "$HOME/triage-state" slack T123 C456 agent:triage ack 17
```

`ack` advances without sending. Never automate it. There is no automatic
retry of uncertain mail or exactly-once guarantee. Keep one directory and
one scheduler per route. Deleting, rolling back or copying state can cause
duplicates. The checkpoint binds the exact relay URL and route, not the
bearer token. Rotate tokens only within the same organization and identity.
Stop and reconcile before reinstalling a provider or restoring the relay;
`events` cannot detect a new installation with the same account ID. A
custom provider Deliver callback bypasses the inbox this command consumes.
