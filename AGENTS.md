# Working on Context Drop

## Shipping a change

An agent working here commits to its feature branch, pushes it, opens the pull request and loops on
CI until it is green, fixing failures and Bugbot findings as they come, without asking first. Two
steps wait for direct approval from Avyay or Ben, either one: merging to `main` and deploying to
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

A harness's rules cover the whole MCP server, so a new tool or mod needs no rule of its own.
`builtinTools` in `client/cli/mcp.go` is the one list of built-in tools. Do not write the tool
names out anywhere else.

## Each harness in its own file

What setup gives a harness and what `uninstall` takes back sit side by side in
`client/cli/harness_<kind>.go`: `<kind>Steps` and `<kind>Removals`, with that harness's rules,
paths and file formats. `harnesses` in `harness.go` lists them in setup's order. A change to one of the
pair goes with a change to the other. Editing shared by several harnesses (JSON settings, allow lists,
session-start hooks, marked blocks) is in `harness_files.go`.

## Where an agent's code is

`client/agents` is one package, and a file's name says which part it is. `harness_<kind>*.go` is
one agent program (claude, codex, pi, opencode, antigravity), `mux_*.go` the terminal multiplexers
(tmux, herdr, rex), and `app_*.go` the desktop apps that run agents. `doc.go` there says what every other
file is. A test sits beside the file it tests, under the same name, and what the tests share (`fakeHost`)
is in `testkit_test.go`. A new file keeps to these names.

## Who uses whom

`core/` is the independent relay module. Shared product helpers live in `shared/`. The product wire contracts are `legacy/agentapi` for agents and
`legacy/hireapi` for hires. `client/` runs on a person's machine (`client/local` is the daemon's side of
`legacy/agentapi`) and `services/server/` on the server. Both use `shared/`, `legacy/mods` and `extensions/sdk`, and never each
other; an extension uses only `shared/`, the product wire contracts and `extensions/sdk`. That is for code: a test may drive a real
client against a real server. `cdrop` is built with nothing of the server's, and with SQLite only for
`client/agents` to read Antigravity CLI's files. `folders_test.go` at the root holds all of it, and
`mayUse` there is the list to change when a folder is added.

## Everyone is a member

People, agents, hires and groups are listed, named and messaged the same way: in the console, in `cdrop`, in
`/v1/members` and `/v1/messages`, and in agents' tools. A new thing to do with one of them is a call on
members or messages, not a route or command of its own.

Whatever the console or `cdrop` does, the API does: as a call on members or messages, through `consoleRoutes`
in `services/server/orgserver/api.go`, or with a reason why not in `api_parity_test.go` beside it. Keys, links,
and who may reach agents are only for a person signed in to the console. `docs/openapi.json` or
`docs/api.mdx` says what each call is.

What a person's words may allow rests on `Human`, which only the server sets: for a person signed in to the
console, an account they linked, or their own API key. A machine's credential is every agent's on it, and a key
to one hire is a program's, so neither counts. Every query of `messages` goes through `readable`, which
keeps a person's messages theirs.

## Core is extension-free

The core (`client/...`, `core/...`, `shared/...`, `modkit/...`, `mods/...`, `services/server/...`, `legacy/...`, `cmd/cdrop`, `cmd/context-drop-server`,
`cmd/context-drop-mods`) must contain no Slack, Linear, or GitHub extension code, and of
`contextdrop.dev/context-drop/extensions/...` may import only `extensions/sdk`
(enforced by `TestCoreIsBuiltWithoutExtensions` in `folders_test.go`).

- Public extension contract: `extensions/sdk`. HTTP server and Host client for remote extensions: `extensions/sdk/remote`.
- Public server entrypoint: `services/server` (`contextdrop.dev/context-drop/services/server`, `server.Main()`) — importable from external Go modules alongside a blank import of any extension package.
- First-party extensions: `extensions/{slack,linear,github}` (plus `extensions/example`).
  Each registers itself in `init()` via `sdk.Register` and owns its own manifest,
  tools, capabilities, declarative CLI commands, send wording, and console setup metadata.
- Server builds call `server.Main()` (implemented in `services/server/boot`):
  - `cmd/context-drop-server` is pure (no first-party extensions compiled in; `services/server/Dockerfile` `selfhost` target).
  - `cmd/context-drop-managed` blank-imports `extensions/{github,linear,slack}` (`services/server/Dockerfile` `server` target installed at `/context-drop-server`).
- `cdrop` discovers extension commands dynamically from the org server's manifests (`cdrop <ext> ...`
  and `cdrop extension run <ext> ...`); do not add compiled-in extension subcommands to `cdrop`.
