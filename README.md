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
| [core](core/README.md) | Independent WebSocket and HTTP relay |
| [modkit](modkit/README.md) | Native Go mod definitions, lifecycle and invocation |
| [server](server/README.md) | Single-organization distribution with Postgres and browser sign-in |
| [mods](mods/) | [People](mods/people/README.md), [storage](mods/storage/README.md) and counter |
| [cmd/cdrop](cmd/cdrop/) | Generic CLI for relay discovery, input and output |
| [cmd/modkit-demo](cmd/modkit-demo/) | Loopback host with storage, counter and optional people directory |
| [e2e](e2e/) | Standalone relay and per-mod binary tests |
| [legacy](legacy/LAYOUT.md) | Existing product in a separate Go module |

See [contributing](CONTRIBUTING.md), [security](SECURITY.md) and [license](LICENSE).
