# Legacy product packages

The current CLI and org server still use these packages. New native Go mods
belong in [mods](../mods/) and use [modkit](../modkit/README.md).

| Package | Existing responsibility |
| --- | --- |
| `agentapi` and `hireapi` | Agent and hire wire contracts |
| `mods` | Base communication catalog, dispatch, deployed mod client and tokens |
| `bundled` | Client commands, local delivery and MCP adapters |
| `e2e` | Product stack scenarios, fake endpoints and replay fixtures |
| [`examples/communication`](examples/communication/README.md) | Review and triage apps for the product stack |
| `modsserver` | Deno runtime, HTTP service, persistence and TypeScript examples |

The CLI and org server adapters remain in their respective Go packages.
Moving the source preserves the existing wire protocol, stored data, command
names and executables. The standalone Go host runs separately until its
replacement mods are ready.
