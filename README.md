# Context Drop

This is the Go rebuild of `cdrop`. The standalone relay routes calls and
events. A host installs native Go mods, and the CLI discovers their methods
and schemas at runtime.

For the released CLI, agent harnesses, org server, console and self-hosting
instructions, see [the existing product](legacy/README.md).

## Try the rebuild

```sh
make build
bin/cdrop --help
make e2e
```

The [counter walkthrough](modkit/README.md#try-it-with-two-real-mods) runs a
local host and calls it with `bin/cdrop counter increment`. It works in memory
or with Postgres. The [people walkthrough](mods/people/README.md) adds a persistent
organization directory to the Postgres host.

## Where to start

| Directory | Responsibility |
| --- | --- |
| [core](core/README.md) | Independent relay and generic CLI (`make standalone` → `bin/standalone/`) |
| [modkit](modkit/README.md) | Native Go mod definitions, lifecycle and invocation |
| [server](server/README.md) | Single-organization distribution with Postgres and browser sign-in |
| [mods](mods/) | [People](mods/people/README.md), [storage](mods/storage/README.md) and counter |
| [client/cli](client/cli/) | Product CLI: profiles, harnesses and agent commands on top of the generic CLI |
| [cmd/modkit-demo](cmd/modkit-demo/) | Loopback host with storage, counter and optional people directory |
| [e2e](e2e/) | Standalone relay and per-mod binary tests |
| [legacy](legacy/LAYOUT.md) | Existing product in a separate Go module |

See [contributing](CONTRIBUTING.md), [security](SECURITY.md) and [license](LICENSE).

## Run one organization

See [server setup](server/README.md) for Postgres, the public origin,
owner and OAuth configuration. Then run the following commands in two
terminals, using the configured origin for login.

```sh
make build
bin/cdrop-server
```

```sh
bin/cdrop login http://127.0.0.1:8080
bin/cdrop mods
bin/cdrop codex --help
```

The browser console lives at /console/. Each organization has its own
database, login configuration and mod host. Only native Go modules are
supported. The interactive CLI preserves native harness arguments.
See [machine login](client/README.md), [messaging](mods/messages/README.md),
[hires](mods/hires/README.md), [optional extensions](extensions/README.md)
and [the Go SDK](sdk/README.md). The [two example apps](examples/README.md)
exercise real mailboxes with synthetic consumers. The [dispatch consumer](extensions/README.md#route-an-event-and-reply)
routes verified provider events to a chosen mailbox. For opt-in terminal delivery
and receipt limits see [harnesses](mods/harnesses/README.md).

Build a local archive with `make package-native`. The archive includes the
CLI, organization server with embedded console, standalone relay, [hire worker](mods/hires/README.md),
[credential supervisor](cmd/cdrop-hire-supervisor/README.md) and
[offline organization importer](cmd/cdrop-migrate/README.md). Release and deployment
automation continue to use the legacy product.

See the [operator cutover checklist](server/README.md#operator-cutover-checklist)
for reconciliation, rollback and remaining legacy differences. Native hire
[subscriptions](mods/hires/README.md#background-events) and
[machine tools](mods/hires/README.md#machine-tools) require explicit setup.
