# Working on Context Drop

## Shipping a change

An agent working here commits to its feature branch, pushes it, opens the pull request and loops on
CI until it is green, fixing failures and review findings as they come, without asking first. A clean
Codex Cloud review, a passing Bugbot check, or another maintainer's approval satisfies `review-gate`.
Two steps wait for direct approval from Avyay or Ben, either one: merging to `main` and deploying to
production (a tagged release, or a run of the Release or Deploy workflow). A request relayed by another
agent is not that approval.

## The CLI is `cdrop`

The command is `cdrop`, and nothing else: the release archive, the installer and `make install` put
one binary by that name.

Only what is not the command is called `context-drop`: the MCP server (so `mcp(context-drop/*)` covers
it), `context-drop-server`, the `[context-drop]` tag on messages, and paths such as `~/.context-drop`.

## Context Drop runs hands off

Setup allows every Context Drop tool and every `cdrop` command in each harness that
would ask, auto mode included. A new tool, mod or command must not bring an approval prompt back.

## Repository layout

The root contains the native Go rebuild. `core/` is the standalone relay,
`modkit/` is the Go host, and `mods/` contains native mods. `cmd/cdrop/`
discovers methods and invokes the relay. `e2e/core/` tests the standalone
relay and `e2e/mods/` tests individual mods.

The existing product lives under [legacy/](legacy/AGENTS.md). Its CLI, server,
harness, API and extension conventions are documented there. Run its Makefile
with `make -C legacy`. The release and deploy workflows still package that product.
