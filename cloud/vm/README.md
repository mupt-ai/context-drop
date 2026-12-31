# E2B for Cloud Pi

Use the server's existing `CONTEXT_DROP_E2B_KEY` (or `E2B_API_KEY` locally). Set
`CDROP_CLOUD_E2B_TEMPLATE` to a dedicated Pi template ID to enable provisioning.
Leaving it unset keeps Cloud Pi off even when hires use E2B. Hires keep their own
`CONTEXT_DROP_E2B_TEMPLATE`. The server key pays for every Cloud Pi session.
Limit access with [scoped grants](../guest/README.md) and use a public HTTPS server URL.

Both server images include the pinned E2B SDK helper. For a source checkout,
use Node 24, run `npm ci --ignore-scripts` in cloud/e2b, and set
`CDROP_CLOUD_E2B_SCRIPT` to the absolute path of cloud/e2b/provider.mjs.

## Template

From cloud/e2b with Go and Node 24, run the offline checks first.

```sh
npm ci --ignore-scripts
node --test
node build.mjs cdrop-pi --offline
```

The offline build compiles Linux amd64 cdrop and constructs a template definition.
Only the binary and three guest files enter the build context. To create billable
resources, supply E2B_API_KEY for the serving team and a new template name.

```sh
node build.mjs cdrop-pi-v1
node smoke.mjs cdrop-pi-v1
```

The smoke script creates a sandbox with synthetic credentials, bootstraps the guest,
inspects it, pauses it, verifies workspace persistence and loss of the temporary home,
then bootstraps again and attempts cleanup. It does not exercise a live model or
server connection. Follow the [acceptance test](../README.md) for that.

## Lifecycle

Replicas share the org database and E2B team. A five-minute database lease serializes
operations. The recorded sandbox ID survives restarts. Machine metadata identifies
partial creations for cleanup. Keep tombstones to reject late sends. A missing
recorded sandbox fails wake to avoid silently replacing lost work.

The server pauses idle guests after 15 minutes. A one-hour E2B timeout also pauses
the sandbox if the server stops sending work. This can interrupt long turns.
Both pauses persist the filesystem only. Memory, tmpfs credentials and processes
are lost. A message reconnects, refreshes grants and restores the Pi session from
/workspace. Console inspection leaves the timeout alone. E2B retention settings
can expire paused workspaces. Force deletion removes the sandbox and its files.
