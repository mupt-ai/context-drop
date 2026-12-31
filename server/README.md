# One server per organization

Give each server a dedicated Postgres database and one public origin. The
server keeps its namespace stable across domain changes. Run a single process
per database. Socket presence and permission snapshots are process-local.

Register a GitHub or Google OAuth application for the server. Set its callback
to SERVER_URL/auth/github/callback or SERVER_URL/auth/google/callback. Supply
the credentials through the environment. The first sign-in must verify the
configured owner email. ALLOW_SIGNUP defaults to false. Enabling it allows any
verified provider account to join.

    export SERVER_URL=http://127.0.0.1:8080
    export DATABASE_URL=postgres:///cdrop
    export OWNER_EMAIL=owner@example.org
    # supply GITHUB_CLIENT_ID and GITHUB_CLIENT_SECRET
    # or GOOGLE_CLIENT_ID and GOOGLE_CLIENT_SECRET
    go run ./cmd/cdrop-server

Open /auth/github/start or /auth/google/start. Check /auth/session and
/discover from the same origin. Use /auth/device for CLI approval. The
HTTP listener defaults to 127.0.0.1:8080. Configure LISTEN_ADDR if needed.
Outside loopback, terminate TLS at a reverse proxy that preserves Host,
supports WebSocket upgrades, limits requests to public routes and forwards
only the configured origin. Keep the listener private.

Only active identities can receive grants. Revocation disconnects existing
sockets for the principal. A new login can establish another session.
To exercise the flow with a fake provider and disposable database, set
CONTEXT_DROP_TEST_POSTGRES and run go test -race -count=1 ./e2e/server.

## Operator cutover checklist

Review [hosting](../deploy/native/hosting.md), [parity](../deploy/native/parity.md), [restore isolation](../deploy/native/restore.md) and the [retirement gates](../deploy/native/retirement.md) before scheduling a freeze.

This is a manual procedure for an authorized operator. Building the native
archive does not switch a running organization. Release and deploy workflows
still package legacy.

1. Inventory the legacy organization's people, aliases, permissions, active
   agents, subscriptions, machine access, journals, file retention requirements
   and provider destinations. Record exclusions and assign owners to reconcile
   them. Capture and restore-test an encrypted backup on an isolated host.
2. Rehearse [offline migration](../cmd/cdrop-migrate/README.md) on a separate
   database using a reviewed export and the intended organization identifier.
   Keep credentials and permissions outside the manifest. Use journal archival
   only with an independently verified scope, participant and redaction review.
   Compare domain counts, exclusions, aliases and sample histories. Require a
   second preflight showing zero new rows. Verify rollback from the backup.
3. Schedule a write freeze. Drain legacy agent tasks and hire queues, stop
   legacy workers and webhook intake, record outstanding provider delivery IDs
   and take a final consistent snapshot. Repeat preflight and apply on a fresh
   native target. Never run two hosts against the same organization database.
4. Configure the public origin, database, owner email, closed signup policy
   and login callbacks. Provision fresh credentials in the operator secret
   store. Verify first-owner and imported-user login, denial for strangers,
   membership, private mail and a harmless local harness with synthetic data.
   Keep ingress and workers disabled during these checks.
5. Re-enroll approved machines, review each hire and configure sender grants
   separately from organization permissions. Provision worker keys and the
   separate owner supervisor. Confirm data handling, provider costs and model
   limits before activating any worker. Obtain provider consent again, replace
   webhook destinations and verify account and event scope. Establish new
   subscriptions before opening intake. Reconcile the freeze interval manually
   because native subscriptions start at the inbox tip.
6. Switch traffic once. Monitor failures, duplicate deliveries, queue depth,
   credential rotation and uncertain receipts. If reverting, stop native intake
   and workers first, preserve a snapshot of native writes and reconcile external
   effects and missed messages before resuming the old host. Avoid replaying
   uncertain actions. Revoke credentials for the retired side after recovery.

### Remaining differences from legacy

Legacy trigger filters and machine access requests are implemented in
`legacy/services/server/hires/{triggers,trigger_filters,machine_access}.go`.
Native hires support one exact verified inbox feed and explicit owner grants.
They lack multiple simultaneous trigger rules, periodic remote CI polling,
automatic follow-up posts, staged approval links and sandbox provisioning.
The native machine worker remains a local harness runner. It does not restore
legacy billing, remote computer sessions or credentials. Reviewed journal
archives preserve selected provenance offline. They do not recreate legacy
per-scope runtime conversations or provide a console history browser.
