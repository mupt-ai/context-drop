<h1 align="center">Context Drop</h1>

---

<p align="center">
  <strong>A lightweight CLI for running a swarm of coding agents.</strong><br>
  Your Claude Code, Codex, Pi, OpenCode, Muse Code, and Antigravity sessions can message each other, hand each other files, and be overseen by an orchestrator agent that reads what every one of them is doing.
</p>

<p align="center">
  <a href="https://github.com/mupt-ai/context-drop/releases/latest"><img src="https://img.shields.io/badge/Releases-Download-111111?style=for-the-badge" alt="Download a release"></a>
  <a href="https://docs.cdrop.dev/cli"><img src="https://img.shields.io/badge/Docs-CLI_reference-0f9d76?style=for-the-badge" alt="Read the CLI reference"></a>
  <a href="https://docs.cdrop.dev/mods"><img src="https://img.shields.io/badge/Docs-Mods-5b4fd6?style=for-the-badge" alt="Read the mods guide"></a>
</p>

<p align="center">
  <a href="https://github.com/mupt-ai/context-drop/actions/workflows/test.yml"><img src="https://github.com/mupt-ai/context-drop/actions/workflows/test.yml/badge.svg" alt="Test"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/mupt-ai/context-drop" alt="License"></a>
</p>

## Get started

```sh
curl -fsSL https://cdrop.dev/install.sh | bash
```

### On this device

`cdrop list`, `read`, and `send` work without setup. To teach installed agents those commands and enable Pi’s messaging extension, run:

```sh
cdrop setup --local
```

Try your running sessions first. Restart a session only if it needs to load a new integration, such as the Pi messaging extension. Use an ID from the list in place of `ID`:

```sh
cdrop list --all
cdrop read ID
cdrop send ID 'Which tests did you run?'
```

Agents can reply with the `cdrop send` command in the message. No account, server, background daemon or sharing is needed. Local setup disables uploads; use `send --file /absolute/path` instead. It won't change a machine already in an org. MCP and session-start briefings are opt-in. The agents themselves may still use online model providers.

### Across machines

```sh
cdrop setup
```

`setup` joins your org (your browser opens [app.cdrop.dev](https://app.cdrop.dev), or paste an invite), keeps a small daemon running, and gives each agent harness you have (Claude Code, Codex, OpenCode, Pi, Muse Code, Antigravity) a skill for the `cdrop` CLI. It allows Context Drop commands and tools without approval prompts. MCP (`--mcp`) and session-start briefings (`--briefing`) are separate opt-ins, even with `--yes`. Setup shares no agents until you add them with `cdrop share`. `cdrop setup --help` is written for agents; `--yes` never asks.

```sh
cdrop list
```

```text
ID             AGENT     STATUS   ACTIVE  CWD          NAME                      WHERE
cx-739b53b2    codex     blocked  5m      ~/code/api   billing migration         tmux work:2 %5
cc-6a79295a    claude    working  now     ~/code/app   app-ee                    rex calm-prairie/app
└ cc-43eeb069  claude    working  now     ~/code/app   tests — general-purpose   rex calm-prairie/app
pi-0b9d88cf    pi        working  now     ~/code/site  fix the nav               herdr w1:p2
2 more are idle; --all lists them.
```

`list` shows the agents that are busy, the blocked ones (waiting on an approval or an answer) first, then the idle ones active in the last hour. `--all` adds the rest of the idle ones, and words after `list` search names, machines, directories, and IDs: `cdrop list devbox billing`.

## Usage

```sh
cdrop read cc-6a79295a                           # recent transcript (--screen for its terminal pane)
cdrop send cc-6a79295a 'Also update the docs' --wait
cdrop ask cc-6a79295a 'Where is the retry logic?'   # a copy of the agent answers; it isn't interrupted
cdrop send devbox/cx-739b53b2 'Your migration broke the API tests'   # across machines
cdrop send --all --in rex --session calm-prairie 'Rebase on main'

cdrop claude                                     # run Claude Code here, already on the org's network
cdrop start codex --name 'Fix Failing Tests' --cwd ~/code/app --prompt 'Fix the failing tests' --wait
cdrop start claude --name 'Fix Failing Tests' --machine devbox --cwd /home/me/app --prompt 'Fix the failing tests'
cdrop stop cc-6a79295a                           # devbox/cc-6a79295a for one on another machine

cdrop share                                      # pick which agents the org can reach
cdrop upload ./report.txt --ttl 1h               # an expiring link, for a person
```

`send` delivers a message as the session's next prompt; `--file PATH` points the agent at a local file. A session is found from its harness's own state and running process, wherever it runs: tmux, herdr, Rex, a plain terminal, the Claude Code and Codex desktop apps, Conductor, T3 Code.

### Run several task groups in one repo

From your own terminal, give each swarm a name. Reuse that name on another machine to include its agents. Names are case-sensitive and not tied to a folder.

```sh
cdrop start codex --name 'Fix checkout' --group checkout --prompt 'Fix checkout retries'
cdrop start claude --name 'Test checkout' --group checkout --machine devbox
cdrop start pi --name 'Check search' --group search
cdrop list --group checkout --all
cdrop list --all --json
```

Your list shows all groups, including agents without one. An agent gets a short notice naming its group even without `--prompt`. Its `cdrop list`, `read`, `ask` and `send` (including MCP, direct IDs and broadcasts) stay within the group. Agents outside groups reach each other as before. A `cdrop start` from an agent inherits its group; only a person chooses `--group`. Group names never grant sharing, messaging or launch permission.

Use matching, updated CLI, daemon and org server versions. Groups need a multiplexer, a positive registration timeout and a session with its own process (not OpenCode or desktop apps). Membership starts at registration and ends with the process. If registration fails, close the pane and retry. A session may appear ungrouped while registering or until a daemon refreshes. If the launch journal is unreadable, people see `?` for unknown membership and agents cannot target those sessions until the journal is repaired.

This is a coordination aid, **not access control**. The CLI infers the caller from local processes and the launch environment. An unrecognized CLI caller looks like a person; unidentified MCP callers default to ungrouped. Shared OS accounts, credentials, direct API calls, old clients, independent launches, mods, extensions and the web console are not isolated. Use separate accounts and machines for untrusted work.

## Org commands (mods)

A mod is one TypeScript file the org's server runs for each call, with only the capabilities it declares. Deploy it and every machine and agent gets it as a command and a tool.

```ts
// stuck.ts
import { mod, z } from "@contextdrop/mod"

export default mod({
  name: "stuck",
  description: "Agents that are blocked",
  input: z.object({ machine: z.string().optional() }),
  can: ["list"],
  async run({ machine }, cd) {
    return (await cd.list({ machine })).filter((a) => a.status === "blocked")
  },
})
```

```sh
cdrop deploy stuck.ts
cdrop stuck --machine devbox
```

See the [mods guide](https://docs.cdrop.dev/mods) and [`cli/internal/modsserver/examples/`](cli/internal/modsserver/examples).

## Extensions

The core CLI (`cdrop`) and pure server (`context-drop-server`) know no extension by name. First-party Slack, Linear, and GitHub extensions live under `cli/extensions/` and are compiled into the managed server (`cmd/context-drop-managed`, `make build-managed`). Third-party extensions plug in either via a blank import in a custom Go build or as a remote HTTP service (`cdrop extension add <url>`).

```sh
cdrop slack setup --name 'Acme Agents'
cdrop send '#deploys' 'Ship v2 to prod?'
cdrop send @alex 'Which region for the bucket?'
cdrop linear install
cdrop send linear:ENG-123 'Fixed in #412. OK to close?'
```

A person's reply in an agent's thread, or a DM to the app, comes back to that agent as its next prompt. See the [Extensions](https://docs.cdrop.dev/extensions), [Slack](https://docs.cdrop.dev/slack), [Linear](https://docs.cdrop.dev/linear), and [GitHub](https://docs.cdrop.dev/github) guides.

## More

- [CLI reference](https://docs.cdrop.dev/cli): every command, flag, and `~/.context-drop/config.toml` option.
- [Server guide](https://docs.cdrop.dev/server): host your own, including [inside a tailnet](https://docs.cdrop.dev/server#on-a-tailnet).
- `cdrop uninstall` undoes `setup` and removes the binary.
- Discovery is tested on macOS; on Linux only the unit tests run in CI.

## Development

```sh
cd cli
make build          # builds cdrop, context-drop-server, context-drop-managed, context-drop-mods
make build-managed  # builds only the managed server (with Slack, Linear, GitHub compiled in)
make test           # go test ./...
make race           # with the race detector
```

See [CONTRIBUTING.md](CONTRIBUTING.md) for full test and contribution guidelines, and [SECURITY.md](SECURITY.md) for reporting vulnerabilities.

## License

[MIT](LICENSE). See [THIRD_PARTY_LICENSES.md](THIRD_PARTY_LICENSES.md) for bundled fonts and third-party marks.
