# Managed agents

Install one schema per organization in the existing storage.Postgres call.
Include machines 1.0.0, agents and harnesses in the host. Import machines/api
as machineAPI. The distribution owns the auth callbacks and the host pointer.

```go
schema := storage.Schema{Mod: "agents", Migrations: agents.Migrations(), Statements: agents.Statements()}
managed := agents.Mod(agents.Config{
    MachineOwner: func(ctx modkit.Context, id string) (string, error) {
        m, err := machineAPI.Get(ctx, id)
        if err != nil { return "", err }
        if m.RevokedAt != nil { return "", errors.New("revoked") }
        return m.OwnerID, nil
    },
    Issue: func(ctx context.Context, person, agent string, ttl time.Duration) (string, string, error) {
        issued, err := auth.IssueAgent(ctx, host, person, agent, ttl)
        return issued.Token, issued.Credential.ID, err
    },
    Revoke: func(ctx context.Context, id string) error {
        return auth.Revoke(ctx, host, id)
    },
})
```

Allow agents to invoke storage.query and machines.get, including the nested
machines storage call. Keep storage private. Allow auth service calls used by
the callbacks. Authenticate every request, disconnect revoked sessions and
scope issued credentials to the single agent principal. Revoke must be
idempotent. MachineOwner receives and returns raw IDs. Return a typed
unavailable error for transient lookup failures. Other ordinary errors deny
access. Agent API identities include their person:, machine: or agent: prefix.

Use mods/agents/api with a modkit.Invoker. Declare the method constants used
by dependent mods in Permissions and require agents 1.0.0.

| Call | Access and effect |
| --- | --- |
| Start(ctx, StartInput{MachineID: id, Launch: launch}) | Owner session queues work on an active machine |
| Register(ctx, launch) | Active machine registers a locally managed process and receives Work directly |
| Poll(ctx) | Active machine claims one queued launch in creation order. An empty result has nil Work |
| Report(ctx, ReportInput{ID: id, State: state, Output: tail}) | Assigned machine replaces the snapshot and receives the current state |
| Stop(ctx, id) | Person owner or agent itself cancels pending work or requests termination |
| Read(ctx, id) | Owner, assigned machine or the agent reads the latest snapshot |
| Get(ctx, id), List(ctx, ListInput{MachineID: machine, After: cursor}) | Organization members discover metadata. Both filters are optional. Continue after the last ID in each 100-row page |

A claim locks one queued row and moves it to starting. Registration starts
there directly. Binding a 24-hour credential marks it running and clears
the stored launch. Only the claiming machine receives the token. Running
means the machine received a grant, so use Read for process output. A failed
launch reports failed. Stop revokes immediately and leaves running work in
stopping until the machine reports stopped or failed. Repeat Stop or the
same terminal Report after a revocation failure. A racing stop prevents
binding and triggers cleanup of the newly issued credential.

Claims are single delivery. Run one supervising worker per machine.
Its PollWorker calls include all child IDs (an empty inventory on reconnect).
Missing managed claims become failed, or stopped if a stop was requested.
Revocation retries on subsequent polls. This also covers a lost poll response.
Plain Poll omits the inventory and cannot reconcile claims. Local registrations
and claims already running before migration 002 are outside reconciliation.
Recovery requires the machine to reconnect with polling enabled. After a
daemon crash inspect surviving local processes before launching replacements.
There is no automatic relaunch or credential renewal.
Treat prompts, arguments and output as sensitive. Never log Work.

## Checks

Run `go test ./mods/agents/... ./mods/harnesses/...` from the repository root.
With CONTEXT_DROP_TEST_POSTGRES set to a disposable Postgres admin URL, run
`go test -count=1 -v ./e2e/mods/agents`. The integration test skips without
that variable. It provisions an isolated database, calls the relay handler
in memory and uses synthetic auth and machine ownership plus a fake child.
