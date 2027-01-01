# Native machine worker

Install harnesses.Mod() for harnesses.list. The catalog describes supported
commands. The daemon resolves installed binaries locally. Start one worker
after machine registration, alongside the daemon's separate heartbeat loop.

```go
worker := harnesses.Worker{
    Client: func(ctx context.Context) modkit.Invoker {
        return machineClient(ctx)
    },
    Runner: harnesses.Runner{
        RelayURL: relayURL,
        Env: childEnv,
        Binaries: localPaths,
    },
    OnError: reportError,
}
return worker.Run(ctx)
```

Bind machineClient to the supplied context and machine credential. Give
calls bounded deadlines and preserve relay errors as *modkit.Error. A denied
poll ends Run. A denied or missing report terminates the affected child.
Other failures retry on the next tick. Interval defaults to one second.
Each tick reports all children and polls once. Cancellation terminates
children and allows five seconds for final reports. Unix termination targets
the process group. Other platforms kill only the direct child.

Supply a curated []string environment including HOME and PATH as appropriate.
Runner removes CDROP_ variables and injects CDROP_AGENT_ID, CDROP_RELAY_URL
and CDROP_RELAY_TOKEN for the agent. Keep daemon credentials out of childEnv.
Binaries is an optional map from canonical kind to local executable path.
Default command lookup uses the daemon PATH. Treat launches as trusted work
under the daemon OS account. Flags and working directory are owner-controlled.

| Kind | With Launch.Prompt |
| --- | --- |
| claude | claude -p ARGS -- PROMPT |
| codex | codex exec ARGS -- PROMPT |
| pi | pi -p ARGS -- PROMPT |
| opencode | opencode run ARGS -- PROMPT |
| antigravity (alias agy) | agy ARGS -p PROMPT |

Each Args element is one argument, including empty strings. No shell parses
the launch. Leave Prompt empty for a complete native argument list including
any subcommands or delimiters. The worker runs headlessly with closed stdin.
It reports the latest 32 KiB of combined stdout and stderr, removing invalid
UTF-8, NUL and literal agent tokens. Avoid printing sensitive data.

For locally initiated processes, call agents/api.Register with the machine
client and use Runner.Command on the returned Work. The caller owns process
supervision and Report calls in this mode. Honor stopping and send a final
stopped or failed report. The polling worker owns only work it claims.

Run `go test -count=1 -v ./mods/harnesses` to exercise argument forwarding,
environment isolation, output capture, exit and stop using the test binary
as each harness. No provider CLI or account is required.

## Interactive transcript

For **one fresh signed-in Pi launch**, run `CDROP_CAPTURE_TRANSCRIPT=1 cdrop pi`
without arguments. By default no transcript is sent. The opt-in sends all
user and assistant text from that launch (including delivered user messages)
to the relay on status reports after settled turns and a clean quit. This is
separate from permission to send it to the isolated ask provider. Treat text
as sensitive and unredacted. Never put secrets in a captured conversation.

The extension uses an inherited anonymous pipe, not the terminal, host
journals or a saved session. It excludes thinking, tool calls/results and
system prompts. Capture requires Pi with `agent_settled`, `session_start`
and `session_shutdown` reasons, an interactive UI and a launcher preserving
fd 3. Other harnesses, native arguments and daemon jobs have no such capture.
A session change, reload, tree navigation, aborted run, unsupported content,
literal agent token or overflow (128 KiB including role labels) disables
capture rather than sending a partial transcript. During a run or after an
unclean exit reports omit the transcript. The relay sees the last successful
report, so changes are not instantaneous and disconnection may leave a prior
copy. Start a fresh launch to restart capture.

## Live inbox

Set `CDROP_LIVE_MESSAGES=1` locally when launching a signed-in harness
or on the daemon alongside `CDROP_ALLOW_START=1` for
managed processes. Restart an existing daemon to change its environment.
Incoming messages may start model turns and incur costs.
Pi management commands (install, remove, uninstall, update, list, config,
auth and mcp) run with their original arguments and no inbox adapter.

Pi polls once per second while idle and accepts on a matching user message
start. Disabled extensions stay disabled. Claude includes one message as
additional context per UserPromptSubmit, accepting on a successful hook
output write. Neither receipt proves the model acted on the message.
One-shot processes exit normally and may end before checking for mail.
No terminal keys, trust settings or tool permissions change.

Codex uses `codex queue` after the first saved turn. A plain `cdrop codex`
uses `--no-daemon` under this opt-in. With native arguments, pass
`--no-daemon` yourself for an interactive session. Only a single writer
lock owned by the exact child PID (via lsof) qualifies. Shared daemon
threads, remote sessions and ambiguous locks are left alone. Queueing
does not steer an active turn. A one-shot exec may exit with mail queued.

OpenCode uses a random new session ID on a plain launch, `--standalone`,
or a fresh `run`. Existing session selectors, forks and server overrides
are left alone. The prompt API must return a message ID for that session.
Standalone requests enqueue without resuming from another process.
For both CLIs the helper receives message text in its arguments, which may
be visible in local process listings. Uncertain submissions stop the automatic
consumer for that launch and leave the relay message unread.

Antigravity needs an external consumer. Legacy terminal typing lacks a
receipt and can conflict with approvals. To implement a consumer, use
the following protocol.
Connect to the private launch's CDROP_INBOX_SOCKET Unix stream for one
newline-delimited JSON object with id and text. EOF without an offer means
empty or unavailable. After accepting, write `{"accepted":"<id>"}` within
five seconds and close. A missing or mismatched acknowledgement leaves
mail unread. A lost acknowledgement can cause redelivery. The bridge uses
only the child agent credential. Interactive output stays local.

Run `CDROP_TEST_LIVE_DELIVERY=1 go test -count=1 -v ./mods/harnesses ./e2e/server`
with CONTEXT_DROP_TEST_POSTGRES, tmux, node, lsof, sqlite3, Pi, Claude,
Codex and OpenCode installed. The tests use isolated homes and loopback
model fixtures. Queue checks read only the disposable CLI databases.
