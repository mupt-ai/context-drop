# Private messages

Install `messages.Mod()` for direct addressing or `messages.New(messages.Config{Resolve: resolve, Notify: notify})`.
Add `storage.Schema{Mod: "messages", Migrations: messages.Migrations(), Statements: messages.Statements()}`
to the same storage.Postgres instance as people. Use the server's stable org
namespace. Allow nested storage.query from messages. Other mods import
`mods/messages/api` and declare the matching method permissions.

| Method | JSON input | Output |
| --- | --- | --- |
| messages.send | {"to":"agent:a","body":"Hello"} | Message[] |
| messages.ask | {"to":"person:p","body":"Ready?","max_replies":2} | Message[] |
| messages.reply | {"id":"parent UUID","body":"Yes"} | Message |
| messages.list | {"after":"last UUID","limit":10} | Message[] |
| messages.group_batch | {"id":"outgoing copy UUID"} | [{"id":"saved copy UUID","to":"person:bob"}] |
| messages.inbox | {} | Message[] |
| messages.read | {"id":"UUID"} | Message |
| messages.download | {"id":"message UUID","index":0} | {"name":"hello.txt","data":"aGk="} |

Send and reply accept optional inline `"attachments":[{"name":"hello.txt","data":"aGk="}]`.
Use 1–4 nonempty files, standard padded base64, 512 KiB total decoded, and
plain filenames up to 255 bytes (no paths or controls). With files, an omitted
or whitespace-only body is stored as the first filename; otherwise nonblank
text is required.
Message results include only ordered `attachments` metadata (name and size in
bytes). Download one file by zero-based index, without changing receipts.
Only the sender and recipient of that specific copy can download, including
for group sends. No public URLs, worker prompt content or file grants are
created by attaching files; treat downloaded names and bytes as untrusted.

A direct send or reply may include `"client_id":"0123456789abcdef0123456789abcdef"`
(32 lowercase hexadecimal digits). Retrying with the same organization,
sender, direct recipient, and ID returns the original message without creating
another copy or wakeup. A reply's recipient is the parent sender. An exact
retry works even after the ask budget runs out and uses no additional slot.
Changing the stored body, ordered attachment names or bytes, or parent within
that scope returns `conflict`, as does switching between a direct send and a
reply. A blank body with files and explicit text equal to the first filename
are equivalent for retry.
Omitted or empty IDs do not deduplicate.

Each Message has id, kind (send, ask or reply), from, invoker, to, body,
created_at, max_replies, reply_bounded, reply_count and depth. Replies include
parent_id. Use max_replies as a budget only when reply_bounded is true.
Optional delivered_at and read_at are first receipts. List shows both sides
without changing receipts. Inbox takes the same optional pagination as list
(oldest first, 10 default, 16 maximum), returns unread incoming messages and
records delivery when served. Retry from the beginning after disconnect.
Only a recipient can mark read, which also records delivery.

The relay caller owns the mailbox. person:, machine:, agent: and key: IDs
are separate even with the same suffix. Direct addresses require no lookup.
Resolve expands other names into up to 16 typed IDs in the caller's org.
Each unique recipient gets a private copy atomically. Ordinary sends to a
`group:` address omit the sender from delivery, but the sender can see all
sent copies in list. A group containing only the sender returns
`invalid_input`. Asks still include the sender if in the group, and direct
sends to one's own ID are unchanged.

In `messages.list`, an outgoing copy from a new ordinary group send has
`"has_group_batch":true`. Pass that copy's UUID to `messages.group_batch` to
get every saved copy from the same send, including the selected copy, in
send order. Each result gives the exact copy ID and its typed recipient.
No group or batch ID is exposed, and the read does not consult current group
membership, record delivery, or report notification. Only the original
sender in the same organization can reopen a batch. An unknown, inaccessible
or unbatched UUID returns `not_found`. Older rows are not backfilled. Direct
sends, asks and replies do not create batches; recipients never receive the
marker for incoming copies.

Only the addressed recipient can reply,
always to the original sender. Ordinary sends and their replies
can receive multiple follow-ups. An ask accepts one reply per copy by
default (or 1–16 explicitly); each reply in an ask thread accepts at most
one follow-up. All chains still stop at depth 16. Submitted bodies are limited
to 8192 bytes without NUL. Asks always require nonblank text.

Notify is a best-effort post-commit wakeup for a trusted host adapter.
Route it only to the specified recipient. Inbox remains available offline.

## Host integration

The host supplies authenticated IDs matching
`^(person|machine|agent|key):[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`.
Use the signed-in person's own session for human inbox calls. An agent
cannot select a person's mailbox. The caller becomes `from` and the
immediate calling mod (or the direct caller) becomes `invoker`. Authorize
every intermediary for the private results it can see.

For group addresses, wire the distribution's groups API client like this
(with `groups` naming the groups/api import).

```go
d := messages.New(messages.Config{
    Resolve: func(ctx modkit.Context, address string) ([]string, error) {
        id, ok := strings.CutPrefix(address, "group:")
        if !ok {
            return nil, &modkit.Error{Code: "invalid_input", Message: "unknown address"}
        }
        return groups.Expand(ctx, id)
    },
})
d.Requires[groups.Name] = "1.0.0"
d.Permissions = append(d.Permissions, groups.ExpandMethod)
```

Allow that nested call in host policy. Expansion uses the caller's membership
at send time and returns the full roster. Empty, invalid or oversized
expansions fail as a unit before any delivery filtering. Direct IDs bypass
Resolve and may be offline or unknown. Use stable IDs that are never reassigned.

`Config.Notify func(context.Context, messages.Notification) error` receives
only Namespace, To and ID for each committed copy. Implement it as a quick
private wakeup. Errors do not roll back mail or create receipts. No public
event carries message data. Delivery means the server selected the message
for inbox or read. Only explicit read acknowledges it. A repeated read
returns the original timestamps. Poll unread from the start after each sweep
since concurrent writes may commit out of sequence. A cursor outside the
caller's view yields an empty page. For new replies, a missing, inaccessible
or exhausted reply target returns `not_found`. At depth 16, max_replies is zero.

## Verification

Run `go test ./mods/messages/...` for input validation. For the relay and
PostgreSQL suite, set `CONTEXT_DROP_TEST_POSTGRES` to a disposable test
server URL with permission to create databases, then run
`go test -race -count=1 -v ./mods/messages/... ./e2e/mods/messages`. The
PostgreSQL tests skip without the variable. They create and drop isolated
databases and use synthetic identities. The delivery suite also uses an
injected group resolver and a failing notification adapter.

The distribution wires group expansion through the groups API. The CLI
reads aliases and positional fields directly from the discovered schema.

    cdrop send agent:ID "Ready"
    cdrop messages.ask group:UUID "Review this change"
    cdrop inbox
    cdrop reply MESSAGE_UUID "Looks good"

Ask returns the stored requests. Read replies from the inbox. Subscribers
to messages.available get the new message ID on the addressed identity's
sockets only. Use the durable inbox to recover after disconnecting.
