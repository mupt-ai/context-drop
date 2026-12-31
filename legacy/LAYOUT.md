# Legacy product packages

The current CLI and org server still use these packages. New native Go mods
belong in [mods](../mods/) and use [modkit](../modkit/README.md).

| Package | Existing responsibility |
| --- | --- |
| `cmd`, `client` and `shared` | Product entrypoints, machine daemon, harness adapters and shared helpers |
| `services`, `extensions` and `web` | Org server, worker, integrations and console |
| `deploy`, `docs` and `skills` | Infrastructure, documentation site and agent instructions |
| `agentapi` and `hireapi` | Agent and hire wire contracts |
| `mods` | Base communication catalog, dispatch, deployed mod client and tokens |
| `bundled` | Client commands, local delivery and MCP adapters |
| `e2e` | Product stack scenarios, fake endpoints and replay fixtures |
| [`examples/communication`](examples/communication/README.md) | Review and triage apps for the product stack |
| `modsserver` | Deno runtime, HTTP service, persistence and TypeScript examples |

This module uses the Go import prefix `contextdrop.dev/context-drop/legacy`.
Custom Go builds must update their imports, including extension SDK imports.
The product wire protocol, stored data, command names and executable names
are unchanged by the move.
