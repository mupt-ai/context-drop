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
