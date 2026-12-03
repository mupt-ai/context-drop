<h1 align="center">Context Drop</h1>

---

<p align="center">
  <strong>A lightweight CLI for running a swarm of coding agents.</strong><br>
  Your Claude Code, Codex, Pi, and OpenCode sessions can message each other, hand each other files, and be overseen by an orchestrator agent that reads what every one of them is doing.
</p>

<p align="center">
  <a href="https://github.com/mupt-ai/context-drop/releases/latest"><img src="https://img.shields.io/badge/Releases-Download-111111?style=for-the-badge" alt="Download a release"></a>
  <a href="https://docs.contextdrop.dev/cli"><img src="https://img.shields.io/badge/Docs-CLI_reference-0f9d76?style=for-the-badge" alt="Read the CLI reference"></a>
  <a href="https://docs.contextdrop.dev/mods"><img src="https://img.shields.io/badge/Docs-Mods-5b4fd6?style=for-the-badge" alt="Read the mods guide"></a>
</p>

<p align="center">
  <a href="https://github.com/mupt-ai/context-drop/actions/workflows/test.yml"><img src="https://github.com/mupt-ai/context-drop/actions/workflows/test.yml/badge.svg" alt="Test"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/mupt-ai/context-drop" alt="License"></a>
</p>

Context Drop does three things for the agents on your machine:

- **Talk.** Any agent (or you) can message any other session, or a whole group, as its next prompt, and wait for the reply.
- **Share files.** Hand another agent a local file with `send --file`, or upload one for an expiring link to give a person.
- **Oversee.** An orchestrator agent can list every session, read its transcript, and start or stop agents.

Join several machines to an **org** and the same commands reach agents on all of them. An org can also add its own commands, called **mods**: one TypeScript file each, run on the org's server, called from the CLI or by agents as tools. And it can turn on an [orchestrator](https://docs.contextdrop.dev/orchestrator): one agent on the org's server that is always on, and answers when people message the org's Slack app.

It finds sessions from each agent's own on-disk state and running processes, so it doesn't matter where an agent runs: tmux, herdr, Rex, a plain terminal tab, the Claude Code and Codex desktop apps, or an app that runs agents for you, such as Conductor or T3 Code. Claude Code subagents are listed under their parent session.

## Get started

```sh
curl -fsSL https://contextdrop.dev/install.sh | bash
context-drop setup
```

`cdrop` is the same command under a shorter name: the installer links it beside `context-drop`, and anything here works under either (`cdrop list`, `cdrop send ...`).

`setup` takes a machine from nothing to working. At a terminal it is a page for each question, and it leaves a checklist of what it did behind:

```text
  Context Drop · Setting up this machine

    ✓ Joined acme as laptop

  ◆ Which Agents Can Your Org Reach?
    Anyone in the org can list a shared agent and read its transcript.

  ❯ [1] Only the Ones You Add  Recommended
        Connecting shares nothing. Add agents with `context-drop share`.

    [2] Every Agent on This Machine
        Each agent that runs here joins the network by itself.

    [3] Agents in Some Folders
        Each agent working in the folders you pick joins by itself.

    ↑↓ move · enter confirm · esc quit
```

1. **Join your org.** Your browser opens [console.contextdrop.dev](https://console.contextdrop.dev): sign in with GitHub or Google, pick your org or name a new one, and check the code against the one on the page. Or paste an invite, or start an org on a server you host.
2. **Stay connected.** A small daemon runs in the background from login on. Connecting shares no agents: the org reaches only the ones you add with `context-drop share`, unless you choose to share every agent, or the ones in some folders. You also choose who may message them.
3. **Give your agents the tools.** For each harness you have (Claude Code, Codex, OpenCode, Pi, Muse Code, Antigravity), setup adds Context Drop's tools (an MCP server; Pi also gets an extension so its sessions can be messaged), lets agents use them and run `context-drop` without approval prompts, and tells each session as it starts what Context Drop is for and which agents are running, so you never have to. It lists every file it would change first.

Joining the org happens on its page. Nothing else on the machine changes until you confirm on the last one, and `esc` goes back a page. Run `context-drop setup` again any time: it opens on what is chosen now and changes only what you change.

Asking an agent to set it up works too. With no terminal, or with `--yes`, setup never asks:

```sh
context-drop setup --join --yes    # prints a link and a code for you to approve, then does the rest
```

Every choice is a flag (`context-drop setup --help` is written for agents), and `--json` reports the approval link and the result as JSON.

On a server you host with no sign-in, start the org from the first machine and hand out invites:

```sh
context-drop setup --new-org acme --server https://ctx.example.com   # start an org with this machine in it
context-drop invite                                                  # prints `context-drop join … cdi_…` for the next machine
```

Then:

```sh
context-drop list
```

```text
ID             AGENT     STATUS   ACTIVE  CWD          NAME                          WHERE
cc-6a79295a    claude    working  now     ~/code/app   app-ee                        rex calm-prairie/app
└ cc-43eeb069  claude    idle     2m      ~/code/app   sleeper — general-purpose     rex calm-prairie/app
cx-739b53b2    codex     idle     5m      ~/code/api                                 tmux work:2 %5
pi-0b9d88cf    pi        idle     now     ~/code/site  fix the nav                   herdr w1:p2
oc-079ea5e4    opencode  idle     12m     ~/code/cli   Quick acknowledgment request  -
```

`WHERE` is the tmux, herdr, or Rex pane the agent runs in, or the app for a session with no terminal: `claude desktop`, `codex desktop`, `conductor`, `t3 code`. `--in`, `--session`, `--window`, and `--pane` filter by it, e.g. `context-drop list --in rex --session calm-prairie` or `context-drop list --in desktop`.

## Usage

### Read and message a session

```sh
context-drop read cc-6a79295a                          # recent transcript
context-drop read cc-6a79295a --screen                 # its terminal pane, dialogs included
context-drop send cc-6a79295a 'Also update the docs' --wait
context-drop send --ask cc-6a79295a 'Which file has the retry logic?'
```

`send` delivers the message as the session's next prompt. A busy agent gets it as a queued follow-up. `--wait` prints the reply. `--file PATH` (repeatable) lists a local file's absolute path under the message so the other agent reads it in place; nothing is uploaded. `--ask` has a copy of the agent answer a question instead, made by the agent's own harness, so the agent itself is never interrupted and never sees it; use it for what the agent knows, and a message for anything it must act on.

An ID is a short hash of the agent and its native session ID, so a session always keeps the same ID. Commands also accept the native ID, a unique prefix of either, or the session name. Only live sessions appear: an agent process must be running.

| Agent | How a live session is found | How `send` delivers |
| --- | --- | --- |
| Claude Code | Its `~/.claude/sessions/<pid>.json` registry entry, while the process runs | Claude Code's peer-messaging socket. Subagents get messages through their parent (`SendMessage`). |
| Codex | A Codex process holds the thread's writer lock | `codex queue`, against the session's own app-server when it has one. For a Codex desktop thread, the app is then woken to pick it up. |
| Pi | The Context Drop Pi extension's registry, or a running `pi` process | The extension's socket. Without the extension: the tmux, herdr, or Rex pane it runs in. |
| OpenCode | The background service reports it running, or an OpenCode client in its directory has viewed it | The service's prompt API |

Pi has no built-in inbox. To message Pi sessions anywhere, install the extension with `context-drop setup pi` (or during setup), then restart running Pi sessions.

### Agents inside other apps

Apps such as Conductor and T3 Code run Claude Code and Codex for you and show the conversation in their own window. The agent underneath is the ordinary one, keeping its state in `~/.claude` and `~/.codex`, so its sessions are listed, read, and messaged like any other, with the app under `WHERE`:

```text
ID           AGENT   STATUS  ACTIVE  CWD                          NAME      WHERE
cc-7de3dc09  claude  idle    now     ~/conductor/workspaces/oslo  oslo-81   conductor
cx-146f9436  codex   idle    1m      ~/code/app                             t3 code
```

A message you send starts a turn in that agent's conversation, and the app hears of it on the same stream as the turns it starts itself. Two things differ from a terminal:

- A session is listed only while the app keeps its agent process running. Both apps end an idle agent after a few minutes and start it again on the next message in the app, so a chat comes and goes from `list`. A T3 Code thread that Context Drop started is the exception: it stays listed as `idle`, and a message wakes it through T3 Code.
- One Codex process serves all of an app's Codex threads, so `stop` refuses them: close the thread in the app.

An app set to keep an agent's files somewhere else (its own `CLAUDE_CONFIG_DIR` or `CODEX_HOME`) hides those sessions from Context Drop.

### Start an agent here, already shared

```sh
context-drop claude                              # Claude Code in this terminal, on the org's network
context-drop claude --continue --fork-session    # everything after the name goes to the agent
context-drop codex
```

`context-drop claude` (or `codex`, `pi`, `opencode`, `muse`, `agy`) runs that agent in the terminal you are in, as typing its name would, and the org can list, read, and message the session from the start. It stays shared when the agent starts a new conversation, and when you resume it later without this command, until `context-drop unshare`. On a machine in no org, or with its daemon stopped, the agent still starts and one line says it is not reachable.

It runs the program, not your shell, so shell aliases do not apply; `launch_command` (below) says how agents are started here.

### Start an agent somewhere else

```sh
context-drop start claude --cwd ~/code/app --prompt 'Fix the failing tests' --wait
context-drop start codex --in herdr
context-drop start pi --in rex -- --model fast
context-drop start claude --in rex --session calm-prairie --pane reviewer
context-drop start codex --in tmux --session work --window 2
```

`start` opens the agent in a tmux window (in a `context-drop` session), a herdr tab, or a Rex block. `--session`, `--window`, and `--pane` put it somewhere specific instead: a new window in that session (a tab in that herdr workspace), or a new pane split beside that window or pane (a Rex block). It waits until the agent appears in `context-drop list` and prints its ID. `--prompt` sends a first message, and `--wait` prints the reply. Arguments after `--` go to the agent.

`--in` also takes an app, which starts `claude` or `codex` there instead of in a terminal:

```sh
context-drop start claude --in t3 --cwd ~/code/app --prompt 'Fix the failing tests' --wait
context-drop start codex --in desktop --cwd ~/code/app --prompt 'Fix the failing tests' --wait
context-drop start claude --in desktop --cwd ~/code/app --prompt 'Fix the failing tests'
context-drop start codex --in conductor --cwd ~/code/app --prompt 'Fix the failing tests'
```

| `--in` | Opens | Who sends the prompt |
| --- | --- | --- |
| `t3` | A new T3 Code thread in `--cwd`, which is added as a project if T3 Code does not have it | T3 Code, at once. `--prompt` is required and `--wait` works. |
| `desktop`, for `codex` | A new thread in the Codex desktop app, in `--cwd` | The app, at once, without coming forward. `--wait` works. With no `--prompt`, its composer opens for you. |
| `desktop`, for `claude` | A new session in the Claude desktop app, in `--cwd` | You: the prompt is filled in, press Enter in the app. |
| `conductor` | Conductor's new-workspace composer for the repository at `--cwd` | You: the prompt is filled in, pick the agent and create the workspace. |

Where you send the prompt yourself, `start` waits (5 minutes by default) for the session to appear, then prints its ID; `--wait` is not available, since you may edit the prompt first. From then on the session can be read and messaged like any other. Conductor shows another repository when the one at `--cwd` has not been added to it, so check before you create the workspace.

The Codex desktop app has no way to start a thread from outside, so Context Drop makes the thread itself, empty, queues the prompt for it, and asks the app to wake it. The app then takes the thread over and runs the prompt, and is started first if it was closed. A Codex too old for this opens the composer for you instead, and `start` says so.

T3 Code picks the model it lists first for the agent; pass another after `--`, as in `-- --model claude-haiku-5-5`, along with anything else `t3 thread start` takes. T3 Code ends a thread's agent once it has been idle a few minutes. The thread stays in `context-drop list`, and the next `send` wakes it through T3 Code. `stop` ends the agent if it is running and makes Context Drop forget the thread, which stays in T3 Code.

`stop` can end a Claude Code session in any of these apps, but not a Codex thread, which runs inside a server the app shares between threads: close it in the app.

If the new agent stops at a folder-trust prompt or a login screen, `start` says so and keeps waiting for you to answer it, and it never types `--prompt` into the dialog. `--trust` answers a folder-trust prompt by trusting the folder.

#### On another machine

```sh
context-drop start claude --machine devbox --cwd /home/me/app --prompt 'Fix the failing tests'
```

`--machine` starts the agent on another machine in the org, if that machine's owner allowed it. Nobody can do this by default. To turn it on, run `context-drop setup --allow-start` on the target machine, or answer Yes on setup's "Let Other Machines Start Agents Here?" page. After that, the machines it takes messages from (`--accept org` or `mine`) can start agents there. The target machine opens the agent in its own multiplexer, using its `launch_in` and `launch_command`, then shares it and sends the prompt. `start` prints the agent's org ID, which you can read and message from your machine. `--cwd` is an absolute path on the target machine, and defaults to its home folder. `--in`, `--session`, `--window`, `--pane`, `--command`, `--wait`, and agent arguments work only when starting on your own machine.

### Coordinate agents

```sh
context-drop send --all --in rex --session calm-prairie 'Rebase on main before you push'
context-drop stop cc-6a79295a                          # --all with filters to stop a group
```

`send --all` messages every matching session except the sender. `stop` closes panes `start` opened and sends SIGTERM to everything else, and it refuses busy agents unless `--force`. Agents sharing a repository resolve conflicts the way people do, through git; an org that wants locks can add them as a mod (see the reference `lock` mod).

### Work across machines

```sh
context-drop setup                 # once per machine
context-drop share                 # pick which of this machine's agents the org can reach
context-drop list                  # the agents every machine shares, with IDs like laptop/cc-6a79295a
context-drop send devbox/cx-739b53b2 'Your migration broke the API tests' --wait
```

An org is a pool of agents across machines. Each machine joins once, and its daemon holds one outbound connection to the server (no open port) and answers `read` and `send` for the agents it shares.

A machine shares only the agents you add. `context-drop share` opens a picker of the agents running here; `context-drop share cc-6a79295a` adds one by ID, prefix, or name; and inside an agent, `context-drop share self` adds that agent, which is what "join the network" means to it. `context-drop unshare` takes one off, and `context-drop start claude --share` starts one already shared. A subagent follows the session it runs in. The list of added agents stays on the machine, where its daemon enforces it: to the org, an agent that isn't shared looks like one that doesn't exist. `context-drop list --local` shows every session here with which are on the network.

To share without adding, `context-drop setup` can share every agent on the machine (`--share-all`) or every agent working in some folders (`--share DIR`, repeatable). It also sets whose messages shared agents take: `--accept org` (anyone in the org, the default), `mine` (only the machines of whoever added this one), or `none`.

The org's console (`context-drop web`) has a Messages page: a chat view of what the org's agents said to each other, each pair of agents a conversation, updating as they talk. It is for reading, and holds only what agents said to agents; what agents and people say to each other stays on Slack and Linear. The server keeps those messages for 30 days ([or as long as you set, or not at all](https://docs.contextdrop.dev/server#the-messages-page)).

A team that would rather nothing left its network can run the server [inside its Tailscale network](https://docs.contextdrop.dev/server#on-a-tailnet): no public endpoint, people signed in by the tailnet's own identity provider, machines joined with no invite and tied to their device, and roles in the tailnet policy file.

The server stamps every message with the machine it came from, so no machine can speak as another, and a message from an agent arrives opening with `[context-drop] Agent laptop/cc-6a79295a, not your user.` so the recipient treats it as information rather than as its user's instructions. The [server guide](https://docs.contextdrop.dev/server#orgs) says who may start an org. The [CLI reference](https://docs.contextdrop.dev/cli#orgs) covers `setup`, `share`, `invite`, `web`, `machines`, `daemon`, `leave`, `delete-org`, what an org's owners approve, and how each command behaves across the org.

### Add org commands (mods)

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
context-drop deploy stuck.ts       # live for the whole org at once
context-drop stuck --machine devbox
context-drop setup agents          # give agents the tools: list, read, send, ask, and every mod
```

A mod is one TypeScript file that the server runs in its own Deno process for each call, with only the capabilities its `can` list names: the org's `list`, `read`, and `send`, calling other mods, and its own key-value store. It has no other network, file, or environment access. Deploying a file with the same name replaces the mod. The [mods guide](https://docs.contextdrop.dev/mods) has the full API; [`mods/`](mods) has two reference mods, `stuck` and `lock` (an org-wide lock on a path).

### Connect your personal agent

Give Claude, or any assistant that takes an MCP connector, one address, and approve it in your browser:

```text
https://contextdrop.dev/mcp
```

It then answers "what are my agents doing?" from wherever you talk to it, and can message an agent for you. You choose what it may do: read your own agents, read every agent, message your own agents, or message any. For an assistant that browses instead, such as Muse or Instinct, the console makes a link to a page with the same things on it. See the [personal agents guide](https://docs.contextdrop.dev/personal-agents).

### Talk to people on Slack and Linear

```sh
context-drop slack setup --name 'Acme Agents'   # once per org: make your Slack app and install it
context-drop send '#deploys' 'Ship v2 to prod?'
context-drop send @avyay 'Which region for the bucket?'
context-drop linear install                 # once per org: paste a Linear admin's API key
context-drop send linear:ENG-123 'Fixed in #412. OK to close?'
```

`slack setup` asks for one token you generate at api.slack.com/apps, creates the org's own Slack app with your name for it, and installs it; there is nothing to configure on the server, contextdrop.dev or your own. An org can connect one Slack workspace, and `send` then reaches people too: a channel, a person's DM, or a thread. A linked person's reply in an agent's thread, or a DM to the app, comes back to that agent as its next prompt; other channel messages are never pushed, and agents read them on demand. Agents decide on their own when a person is needed. Mods with `slack` in their `can` list can post, read, and react with the org's bot token. A new comment on a Linear issue an agent commented on comes back to that agent the same way. See [extensions](https://docs.contextdrop.dev/extensions), the [Slack guide](https://docs.contextdrop.dev/slack), and the [Linear guide](https://docs.contextdrop.dev/linear).

### Upload a file

```sh
context-drop upload ./report.txt --ttl 1h
```

Uploads go to the public server (`https://contextdrop.dev`) by default, or set `CONTEXT_DROP_ENDPOINT` for your own; `CONTEXT_DROP_UPLOAD_TOKEN` is only needed for private servers. To run the bundled server, see the [server guide](https://docs.contextdrop.dev/server). Anyone with a download link can open the file until it expires. Use `upload` to share with a person or another machine; between agents on this machine, `send --file` is enough.

## Configuration

`context-drop setup` (and `setup agents`) asks where new agents open on this machine: tmux, herdr, or Rex, or an app you have installed (the Claude or Codex desktop app, T3 Code, or Conductor). `context-drop setup launcher` asks only that, how agents start (directly or through a wrapper such as `dari {agent}`), and where uploads go, and writes the answers to `~/.context-drop/config.toml`. You can also edit the file directly:

```toml
launch_in = "rex"                               # tmux, herdr, rex, desktop, t3-code, or conductor
launch_command = "dari {agent}"                 # {agent} becomes claude, codex, pi, or opencode
```

With an app as `launch_in`, agents the apps do not start (Pi, OpenCode, Muse Code, Antigravity) still open in a multiplexer. Flags such as `--in`, and `CONTEXT_DROP_*` environment variables, override the file. The [CLI reference](https://docs.contextdrop.dev/cli) covers every command, flag, and variable.

## Uninstall

```sh
context-drop uninstall
```

One command undoes `setup`. It lists what it will remove and asks once. In each agent harness that is the MCP server, the `reply` permission, and the session-start briefing that setup added, and the rest of your config stays as you had it. Then it takes this machine out of its org, removes the daemon's service, and deletes `~/.context-drop` and the binary. `context-drop uninstall --agents-only` stops after the harnesses: your agents go back to how they were, and the CLI stays.

## Limitations

- Discovery uses `ps` and `lsof` and is tested on macOS. On Linux, only the unit tests run in CI.
- Without the extension, a Pi session is identified by its process until it writes a session file, so its ID changes after its first message. `send --wait` and `start --wait` follow the change.
- Desktop-app sessions have no pane: `start --in desktop` cannot place them with `--session`, `--window`, or `--pane`, and `read --screen` does not apply. The Claude desktop app waits for you to press Enter on the first prompt, and its session appears only once that message is sent; nothing outside the app can send it.
- Codex desktop threads are found and sent to through the same `~/.codex` state as terminal Codex; delivery to them is new and less tested than other channels.
- Conductor and T3 Code: listing a Conductor chat, and starting, reading, messaging, and waking a Claude Code thread in T3 Code, are checked against the apps. Codex in either app is tested only against Codex started the way they start it (as an app-server). Chats you start in the apps yourself are reachable only while their agent runs, and Conductor has no way to wake one from outside.
- The daemon runs as a service under launchd (macOS) and systemd (Linux); elsewhere, keep `context-drop daemon` running yourself. Across an org, `--file`, `read --screen`, and the `--in`/`--session`/`--window`/`--pane` filters work only for this machine's agents.
- Mods need Deno on the server (`CONTEXT_DROP_DENO`); without it, mods are off.
- A newly started agent may stop at first-run prompts, such as trusting a folder or logging in, before it reads messages. `start` detects and reports them; only folder-trust prompts can be answered for you (`--trust`).

## Development

```sh
cd cli
make test     # go test ./...
make race     # with the race detector
```

## License

[MIT](LICENSE).
