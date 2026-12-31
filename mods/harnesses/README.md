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
