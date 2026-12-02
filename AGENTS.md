# Working on Context Drop

## The CLI has two names

`cdrop` is the same program as `context-drop`, linked beside it. People and agents type either, so
anything that names the command must cover both:

- Permission rules setup writes into a harness's config: each rule that names the `context-drop`
  command gets its `cdrop` twin, such as `Bash(context-drop:*)` and `Bash(cdrop:*)`.
- Checks on process names or command lines, such as recognising Context Drop as an agent's parent.
- `uninstall`: it removes whatever setup added under either name, and the `cdrop` link itself.
- Docs and help text that tell people what to type or what setup changes.

Names that are not the command need no twin: the MCP server is registered as `context-drop`, so
`mcp(context-drop/*)` covers it, and paths such as `~/.context-drop` stay as they are.

## Context Drop runs hands off

Setup allows every Context Drop tool and every `context-drop` and `cdrop` command in each harness that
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
