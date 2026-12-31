# Private attachments

Register both schemas on the same Postgres backend. Supply the same stable
organization namespace to the host and storage. Add any other schemas to
this same storage installation.

```go
host := modkit.NewHost(relay, orgID)
db := storage.Postgres(databaseURL, orgID,
    storage.Schema{Mod: "groups", Migrations: groups.Migrations(), Statements: groups.Statements()},
    storage.Schema{Mod: "files", Migrations: files.Migrations(), Statements: files.Statements()},
)
if err := host.Install(db, groups.Mod(), files.Mod()); err != nil {
    return err
}
defer host.Close()
```

Authorize files and groups to invoke storage.query and files to invoke
groups.expand and groups.access. Restrict intermediaries to trusted mods
that may see the data. Other mods import `mods/files/api`, require files
1.0.0 and declare the specific method permissions they use.

| Method | JSON input example | Output |
| --- | --- | --- |
| files.upload | `{"name":"note.txt","to":"agent:b","data":"SGk="}` | File |
| files.get | `{"id":"<uuid>"}` | File |
| files.download | `{"id":"<uuid>"}` | Object with file and base64 data |
| files.delete | `{"id":"<uuid>"}` | Deleted File |

File metadata contains id, name, owner, to, size in bytes, lowercase hex
sha256 and created_at. Upload 1–524288 bytes using padded standard base64
without line breaks. This leaves room for JSON and group membership under
the default 1 MiB relay and storage limits. Each upload creates one immutable
Postgres row. There is no aggregate storage quota. Names are trimmed to
1–255 bytes. Controls, path separators, dot and double dot are rejected.
Treat names as display labels and choose a safe local destination yourself.

Use a [typed identity or group address](../groups/README.md). Only the
uploader can delete and the uploader retains read access even after leaving
a group. Direct recipients can read by ID. Group uploads require membership
and capture the group roster. Group readers must belong to that roster and
pass a fresh membership check for each get or download. Later additions
cannot read old attachments. Rejoining restores access for original members.
Deletion of the group ends recipient access. Revocation cannot recall
downloads or cancel a read that already passed its membership check.

Upload first, then send the returned UUID in a private message body to the
same address. The recipient uses files.download with that UUID. Forwarding
the ID grants no access. Unavailable and unauthorized IDs return not_found.
Upload and message delivery are separate operations with independent group
checks. If delivery fails the file remains available to its audience until
the uploader deletes it. No file contents or rosters are broadcast.

## Verification

With CONTEXT_DROP_TEST_POSTGRES pointing at a disposable Postgres server
whose test role can create databases, run from the repository root

```sh
go test -race -count=1 -v ./mods/groups/... ./mods/files/... ./e2e/mods/groups/... ./e2e/mods/files/...
```

The integration cases use synthetic identities, in-process relay requests
and isolated databases. They skip when the test URL is unset.
