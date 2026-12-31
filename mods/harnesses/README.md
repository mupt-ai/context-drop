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

## Live inbox

Set `CDROP_LIVE_MESSAGES=1` locally when launching a signed-in `cdrop pi`
or `cdrop claude`, or on the daemon alongside `CDROP_ALLOW_START=1` for
managed processes. Restart an existing daemon to change its environment.
This permits incoming messages to start Pi turns, which may incur model costs.
Pi polls once per second while idle and accepts on a matching user message
start. Disabled extensions stay disabled. Claude includes one message as
additional context per UserPromptSubmit, accepting on a successful hook
output write. Neither receipt proves the model acted on the message.
One-shot processes exit normally and may end before checking for mail.
No terminal keys, trust settings or tool permissions change.

Other adapters (including Codex, OpenCode and Antigravity) need a consumer.
Connect to the private launch's CDROP_INBOX_SOCKET Unix stream for one
newline-delimited JSON object with id and text. EOF without an offer means
empty or unavailable. After accepting, write `{"accepted":"<id>"}` within
five seconds and close. A missing or mismatched acknowledgement leaves
mail unread. A lost acknowledgement can cause redelivery. The bridge uses
only the child agent credential. Interactive output stays local.

Run `CDROP_TEST_LIVE_DELIVERY=1 go test -count=1 -v ./e2e/server` with
CONTEXT_DROP_TEST_POSTGRES, tmux, node, Pi and Claude installed to test a
private terminal and managed launch against local synthetic model endpoints.
