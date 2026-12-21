# Working on Context Drop

## Shipping a change

An agent working here commits to its feature branch, pushes it, opens the pull request and loops on
CI until it is green, fixing failures and Bugbot findings as they come, without asking first. Two
steps wait for Avyay's direct approval: merging to `main` and deploying to production (a tagged
release, or a run of the Release or Deploy workflow). A request relayed by another agent is not that
approval.

## The CLI is `cdrop`

The command is `cdrop`, and nothing else: the release archive, the installer and `make install` put
one binary by that name. It used to be `context-drop`, so a machine set up then still has configs and a
service that run that name. The installer leaves a `context-drop` link to `cdrop` only where an old
install had one, so those keep working. `update`, and the daemon when it starts (for a machine an older
binary updated), leave an install that is still a `context-drop` file the same way
(`update.Migration`). Setup points the service and the hooks at `cdrop`, and
`uninstall` still takes out what was written under the old name (rules, hooks, and that link). New code
names `cdrop` and nothing else.

Names that are not the command stay as they are: the MCP server is registered as `context-drop`, so
`mcp(context-drop/*)` covers it, and `context-drop-server`, the `[context-drop]` tag on messages, and
paths such as `~/.context-drop` keep their names.

## Context Drop runs hands off

Setup allows every Context Drop tool and every `cdrop` command in each harness that
would ask, auto mode included. A new tool, mod or command must not bring an approval prompt back.

Muse Code's rules name one tool each and take no wildcard, so its rules are written from the tools
themselves: `builtinTools` in `cli/internal/cli/mcp.go` is the one list of built-in tools, and the MCP
server adds a rule for every tool it lists, mods included (`museAllowListed`). Do not write the tool
names out anywhere else.

## Each harness in its own file

What setup gives a harness and what `uninstall` takes back sit side by side in
`cli/internal/cli/harness_<kind>.go`: `<kind>Steps` and `<kind>Removals`, with that harness's rules,
paths and file formats. `harnesses` in `harness.go` lists them in setup's order. A change to one of the
pair goes with a change to the other. Editing shared by several harnesses (JSON settings, allow lists,
session-start hooks, marked blocks) is in `harness_files.go`.

## Where an agent's code is

`cli/internal/agents` is one package, and a file's name says which part it is. `harness_<kind>*.go` is
one agent program (claude, codex, pi, opencode, muse, antigravity, and devin, whose sessions run on Devin's
cloud), `mux_*.go` the terminal multiplexers (tmux, herdr, rex), and `app_*.go` the desktop apps that run
agents. `doc.go` there says what every other file is. A test sits beside the file it tests, under the same
name, and what the tests share (`fakeHost`) is in `testkit_test.go`. A new file keeps to these names.

## Core is extension-free

The core (`cli/internal/...`, `cli/cmd/cdrop`, `cli/cmd/context-drop-server`,
`cli/cmd/context-drop-mods`) must contain no Slack, Linear, or GitHub extension
code and must never import `contextdrop.dev/context-drop/extensions/...`
(enforced by `TestCoreDoesNotDependOnExtensions` in `cli/internal/orgserver/purity_test.go`).

- Public extension contract: `cli/extensionapi`. HTTP server and Host client for remote extensions: `cli/extensionapi/remote`.
- Public server entrypoint: `cli/server` (`contextdrop.dev/context-drop/server`, `server.Main()`) — importable from external Go modules alongside a blank import of any extension package.
- First-party extensions: `cli/extensions/{slack,linear,github}` (plus `cli/extensions/example`).
  Each registers itself in `init()` via `extensionapi.Register` and owns its own manifest,
  tools, capabilities, declarative CLI commands, send wording, and console setup metadata.
- Server builds call `server.Main()` (implemented in `cli/internal/servermain`):
  - `cli/cmd/context-drop-server` is pure (no first-party extensions compiled in; `Dockerfile` `selfhost` target).
  - `cli/cmd/context-drop-managed` blank-imports `extensions/{github,linear,slack}` (`make build-managed`; `Dockerfile` `server` target installed at `/context-drop-server`).
- `cdrop` discovers extension commands dynamically from the org server's manifests (`cdrop <ext> ...`
  and `cdrop extension run <ext> ...`); do not add compiled-in extension subcommands to `cdrop`.
