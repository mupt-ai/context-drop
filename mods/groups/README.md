# Private organization groups

Install `groups.Mod()` alongside storage 1.1.0 and register
`storage.Schema{Mod: "groups", Migrations: groups.Migrations(), Statements: groups.Statements()}`
on the organization's Postgres backend. Allow groups to call `storage.query`.
Use one stable namespace per organization. See [files](../files/README.md)
for a combined installation.

The host authenticates the original caller. Use stable, never reassigned
`person:`, `agent:`, `machine:` or `key:` IDs. Suffixes are 1–128 ASCII
letters, digits, underscores, dots or hyphens and must begin with a letter,
digit or underscore. Membership uses exact IDs and allows offline identities.
There is no directory lookup or nested membership.

| Method | Input example | Result |
| --- | --- | --- |
| groups.create | `{"name":"Review","members":["agent:b"]}` | Group with caller as owner and member |
| groups.list | `{}` or `{"after":"<uuid>"}` | Up to 16 caller groups in ascending UUID order |
| groups.get | `{"id":"<uuid>"}` | Member-visible group |
| groups.add | `{"id":"<uuid>","member":"agent:c"}` | Updated group |
| groups.remove | `{"id":"<uuid>","member":"agent:c"}` | Updated group |
| groups.delete | `{"id":"<uuid>"}` | Deleted group |
| groups.access | `{"id":"<uuid>"}` | Caller membership boolean |
| groups.expand | `{"id":"<uuid>"}` | Sorted unique IDs including caller |

A group has id, name, owner and members. Use lowercase UUIDs. Names are
trimmed, 1–128 bytes and free of controls. Creation accepts up to 256 entries.
The deduplicated roster including the owner must fit 256 members. Only the
owner can edit or delete. Adding an existing member or removing an absent
non-owner is idempotent. The owner stays until deletion. Missing groups and
inaccessible groups return the same not_found error or false for access.

## Messaging

Import `mods/groups/api` as `groupapi`. In the distribution, connect the
messages resolver and authorize the nested calls through to storage.

```go
d := messages.New(messages.Config{Resolve: groupapi.Resolve})
d.Requires[groupapi.Name] = "1.0.0"
d.Permissions = append(d.Permissions, groupapi.ExpandMethod)
```

Send to `group:<uuid>`. Resolution checks the sender's membership and returns
the complete roster. Messages accepts at most 16 recipients including the
sender. Larger groups fail as a unit. Membership changes do not recall
previously delivered copies.
