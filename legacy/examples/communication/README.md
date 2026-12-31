# Two consumers of the bundled mods

Run from the repository root with Go, Deno 2 and Python 3 installed. Each test builds the binaries, starts a temporary org, signs up two machines and uses fake harness answers. The triage test also registers a test tracker through the extension SDK. No real accounts or agent subscriptions are used.

```sh
go test ./legacy/e2e -count=1 -v -run '^TestBundledApps$/^CLIReview$'
go test ./legacy/e2e -count=1 -v -run '^TestBundledApps$/^HTTPTriage$'
go test ./legacy/e2e -count=1 -v -run '^TestBundledApps$'
```

The last command also checks the return address and denied direct and indirect sends. Check for PASS on the subtests. The stack suite skips when Deno is missing.

## Review

`review.py` reads the packaged schemas from `cdrop mods base`, asks two sessions about a change, and prints the report after delivering it. With a joined machine and `cdrop` on PATH, substitute your own reviewer and recipient IDs.

```sh
python3 legacy/examples/communication/review.py desktop/cc-22222222 desktop/cc-33333333 desktop/cc-22222222 "PR 42"
```

## Triage

`triage.py` reads the joined machine's membership from `$CONTEXT_DROP_HOME/org.json` and uses the HTTP catalog and call endpoint. It asks for a finding, then calls `route-issue`. That mod asks the agent for a queue and files the issue through the tracker extension. The app prints the queue, ticket ID and finding.

The test sets up the tracker automatically. To run manually, use an org with a connected `tracker` extension whose `file` method accepts `issue`, `finding` and `queue` and returns `queue` and `id`. The following commands deploy the mod and create a ticket.

```sh
cdrop mods deploy legacy/examples/communication/route-issue.ts
CONTEXT_DROP_HOME="$HOME/.context-drop" python3 legacy/examples/communication/triage.py desktop/cc-22222222 "PR 42"
```
