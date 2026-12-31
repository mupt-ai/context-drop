# Native server container

Run **one `cdrop-server` process per dedicated PostgreSQL database**. Presence and permission snapshots are process-local. Disable autoscaling and overlapping revisions, including during rollback. This image does not run legacy services, import data, or launch workers or a supervisor.

## Image inputs

Use a Linux BuildKit builder with the repository root as context. Keep `Dockerfile.dockerignore` beside the Dockerfile: it allowlists the local `core` module, native sources and embedded assets. Never supply credentials as build arguments or copy runtime configuration into the context.

```sh
docker build -f deploy/native/container/Dockerfile -t cdrop-server:native .
```

For releases, override `GO_IMAGE` with an approved digest-pinned Go 1.27.4 Linux builder containing CA certificates. Module download needs access to approved dependencies; compilation runs offline. Record the resulting image digest for promotion and rollback.

## Runtime contract

Inject configuration at process start, using the runtime secret store for credentials. Do not log environment values.

| Variable | Requirement |
| --- | --- |
| `SERVER_URL` | Public HTTPS origin only, e.g. `https://drop.example.org`, without a path. |
| `LISTEN_ADDR` | Image default `0.0.0.0:8080` (private HTTP). Set explicitly if the platform assigns another port; `PORT` alone is ignored. |
| `DATABASE_URL` | Dedicated PostgreSQL connection URI. Use verified TLS (`sslmode=verify-full`), mount any private CA read-only and specify `sslrootcert`. Allow startup schema migrations. |
| `OWNER_EMAIL` | Verified email for first owner login. |
| `ALLOW_SIGNUP` | Leave unset or `false` for closed signup. |
| `GITHUB_CLIENT_ID` + `GITHUB_CLIENT_SECRET` or `GOOGLE_CLIENT_ID` + `GOOGLE_CLIENT_SECRET` | Supply at least one complete pair. Register `SERVER_URL/auth/github/callback` or `SERVER_URL/auth/google/callback` respectively, substituting the actual origin. |

Login providers are separate from [optional extensions](../../../extensions/README.md). Leave `EXT_*` unset unless configured. Mount any GitHub App private key read-only at `EXT_GITHUB_PRIVATE_KEY_FILE`, readable by UID 65532.

## Operation

- Keep UID/GID 65532, a read-only root filesystem, no added privileges and all capabilities dropped. The image contains no shell or probe utilities. Allow DNS, database access and HTTPS to configured providers.
- Restrict the listener to trusted ingress. Terminate TLS there, accept only the configured host, preserve `Host` and `Origin`, and support long-lived WebSocket upgrades on `/ws`.
- Probe externally: `GET /` without following redirects should return `302` to `/console/`. This checks HTTP liveness only. Before routing users, verify database connectivity and an authorized login, `/auth/session`, `/discover` and WebSocket connection through the public origin. There is no dedicated readiness endpoint.
- Remove traffic and drain sockets before SIGTERM. Allow at least 15 seconds for the server's 10-second HTTP shutdown window and cleanup. Wait for exit before starting a replacement.
- Before upgrades, restore-test a database snapshot. Roll back only to a schema-compatible image or restore a compatible snapshot after reconciling writes. Follow the [operator cutover checklist](../../../server/README.md#operator-cutover-checklist) for migration, worker isolation and rollback sequencing.
