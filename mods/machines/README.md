# Machines

Install `machines.Mod()` alongside Postgres storage with
`storage.Schema{Mod:"machines", Migrations:machines.Migrations(), Statements:machines.Statements()}`.
Allow nested `storage.query`. The host namespace is the organization.

Import `contextdrop.dev/context-drop/mods/machines/api` as machines in consumers.
Require machines 1.0.0 and declare the corresponding method constants in Permissions.
Each method returns a Machine except List, which returns []Machine. IDs in records
and arguments are raw IDs. The relay supplies the prefixed original caller.

| Method | Typed call | Caller |
| --- | --- | --- |
| machines.register | Register(ctx, RegisterInput{Name: name}) | person creates a new machine, machine registers itself with a trusted owner lookup |
| machines.heartbeat | Heartbeat(ctx) with wire input `{}` | machine updates only itself |
| machines.get | Get(ctx, id) | owner or active machine itself |
| machines.list | List(ctx, ListInput{After: id, Limit: &limit}) | person sees own machines including revoked, UUID order, default 50, maximum 100 |
| machines.rename | Rename(ctx, RenameInput{ID: id, Name: name}) | owner of active machine |
| machines.revoke | Revoke(ctx, id) | owner, retryable |

For device login install `machines.ModWithConfig(machines.Config{OwnerForMachine: lookup, OnRevoke: revoke})`.
The server supplies lookup(context.Context, machineID string) (personID string, err error)
from the verified device binding. Without lookup machine registration is denied.
Repeated device registration preserves the owner's name and cannot revive a
revoked machine. Send a heartbeat immediately after registration and every
30 seconds. Online means an unrevoked heartbeat within 90 seconds.

The optional revoke(context.Context, api.Machine) error runs after the durable
revocation, including on retries. Use an idempotent handler to invalidate credentials
and disconnect sessions. A failed hook returns unavailable and leaves the machine
revoked. The mod itself never issues or invalidates credentials.

## Daemon contract

Use the device's authenticated relay connection as `machine:<uuid>`. Register
with `{"name":"laptop"}` on startup or reconnect. The UUID comes from the
connection and the owner comes from the host lookup. A person calling register
creates a fresh UUID on each call and would need separate credential provisioning.
Names are trimmed, nonempty, at most 256 bytes and free of control characters
after trimming. They are display labels and may repeat.

```go
// conn implements modkit.Invoker and is authenticated as the device.
m, err := machines.Register(conn, machines.RegisterInput{Name: hostname})
if err != nil {
    return err
}
// Repeat this call every machines.HeartbeatInterval while connected.
m, err = machines.Heartbeat(conn)
```

A fresh record is offline. Replies contain `id` (lowercase UUID), `owner_id`
(raw person ID), `name`, `created_at` and `online`. Optional `last_seen_at` and
`revoked_at` are absent until set. Timestamps are RFC 3339. Presence uses the
database clock and expires at exactly 90 seconds. Refresh with get or list.
A reconnect preserves the previous heartbeat until the next one.

Get and revoke take `{"id":"<uuid>"}`. Rename also takes `name`. List accepts
`{}` or `{"after":"<uuid>","limit":10}` and returns an array strictly after the
cursor. Invalid fields or values return `invalid_input`. Unsupported callers
and failed owner lookups return `denied`. Missing records, another person's
records and revoked records on active-only operations return `not_found`.
Stop heartbeats on denial or missing registration. Revocation is permanent
for that UUID, even if credential cleanup needs a retry.

## Other mods

For an ownership callback such as agents' MachineOwner, use
`machines.ActiveOwner(ctx, rawMachineID)` from the API package. It uses
`machines.get` with the original caller and rejects revoked records even for
the owner. An offline, unrevoked machine can still receive queued work.
Allow the full nested call path through machines to storage.
