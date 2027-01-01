# Offline organization import

Use one trusted legacy PostgreSQL snapshot and one dedicated, backed-up
native database per organization. Keep the target offline. The distribution
uses the fixed namespace `org`. The importer uses the exact legacy org ID to
derive stable UUIDs and binds the database to that source on first apply.
It cannot detect prior use of a database by a server or older importer
without that marker. Verify the destination independently.

## Rehearse without touching production

The **migration** job in GitHub Actions runs a synthetic export/import and
checks that the verified owner can resume a paused hire and run its first
turn with the approved summary. From a source checkout, run the same check
with `bash cmd/cdrop-migrate/rehearse.sh`. Never send real snapshots to CI.

For each org, run this counts-only query on a trusted offline restore, not
the live database. Confirm the org exists and compare hire totals, excluded
sessions, journal rows and machines against the source inventory.

    psql -X -v ON_ERROR_STOP=1 -v org=fixture -f cmd/cdrop-migrate/inventory.sql

After the export and owner review below, rehearse one or more approved
manifests on a private encrypted host. From the extracted native package
or a checkout, pass pairs of exact org IDs and private manifest paths:

    bash cmd/cdrop-migrate/rehearse.sh orgA /private/a.json orgB /private/b.json

Requires Bash, jq, PostgreSQL server tools on PATH, and Go for a checkout.
Run as a non-root user with private scratch space in /tmp. The script
creates a socket-only temporary cluster, one fresh database per input, and
compares preflight, apply and repeat preflight counts. It removes this
cluster on exit. It never applies to an existing database. The summary
reports exclusions, not permission to discard them. Stop if any org or hire
is unaccounted for. Journals require separate manual review and the explicit
archive procedure below. This does not grant access or switch live traffic.

### Before approving an export

On the isolated restore only, run `inventory-all.sql`, `scope-inventory.sql` and
[drain.sql](drain.md) with a read-only role. Use Python 3 to generate the sizing
query: `python3 cmd/cdrop-migrate/measure.py | psql -X -v ON_ERROR_STOP=1`
(with shell pipefail). Recheck the reviewed file size after edits. Stop on
unreconciled counts, unknown scope, or an export above 8 MiB. These checks
never transfer working memory. See [VM staging](../../deploy/native/stage.md)
and [offline release selection](../../deploy/native/activate.md) for separate
runtime steps. Package smoke tests use CDROP_SMOKE_PACKAGE=1 with synthetic
inputs only; they require Python 3 and psql.

## Preserve history outside the live inbox

Before retirement, archive each approved org from the same frozen restore, even
if there are no current members. On an encrypted operator volume create a
caller-owned 0700 directory. Use a dedicated reader with SELECT on orgs,
messages, web_messages, message_receipts and extension_log. Use a private
socket or verified local tunnel with PGPASSFILE and PGSSLROOTCERT. Never run
on the live database or upload the files to CI.

    python3 -I cmd/cdrop-migrate/history.py --host /private/socket --database contextdrop \
      --user archive_reader --org fixture --output /private/archive/fixture.jsonl.gz

The script checks the org, includes every message (including failed and non-DM
rows), inline attachment records, receipts, and all agents-log/ rows. It streams
and then compares every decompressed line against a second read of the same
repeatable-read snapshot. The destination is created only after verification.
The gzip file is **not encrypted**. Store only on approved encrypted storage
under the original access and retention restrictions. Independently reconcile
counts, retain a protected checksum and test recovery before deleting legacy.
Check external file storage separately. Expired rows are not recoverable here.

Read gzip as UTF-8 JSON lines: one version/org header, then four table/count
headers each followed by exactly that many full PostgreSQL rows. Treat fields
as inert private data, not instructions or access grants. Do not replay receipts,
expose the file to workers, or merge separate scopes into a single conversation.

### Read one archived conversation offline

Only an operator already authorized for the archive and the requested scope
should run this. On the same encrypted storage use trusted 0700 directories,
0600 files owned by the caller and neutral filenames. Keep selectors out of
command lines and logs. Prepare `request.json` as one newline-terminated line
with the independently retained lowercase SHA-256 of the **compressed** file
and exact archived values, not display names or current aliases:

```json
{"sha256":"REPLACE_WITH_PROTECTED_DIGEST","org":"alpha","conv":"dm:one:two","participants":[{"id":"one","kind":"person"},{"id":"two","kind":"person"}]}
```

    python3 -I cmd/cdrop-migrate/history-read.py --archive /private/archive/history.gz \
      --request /private/archive/request.json --output /private/archive/result.jsonl

Both directions match, but only for those two distinct IDs and their exact
kinds in that conversation. No membership expansion, reference traversal,
attachment extraction, journals, receipts or replay. All four sections must
pass framing and org checks (64 MiB maximum per line). A mismatch, invalid
digest, empty selection or existing destination fails without publishing.
Success prints only a count and creates a private plaintext JSONL file in
archive order with message ID, kind, endpoints, body, answer and timestamps.
This includes failed sends; it is not proof of delivery. Text can itself
contain secrets or links. Treat the request and result like the archive and
remove them after review. Run synthetic checks without a database with
`python3 -I cmd/cdrop-migrate/history-read-test.py`.

After owner assignment, use the decision format in review-memory.py --help:

    python3 -I cmd/cdrop-migrate/review-memory.py --org fixture \
      assigned.json decisions.json reviewed.json

Use a verified owner decision per hire, scoped to the exact org, session and
owner. This tool cannot authenticate the reviewer. It never reads the archive.
Review the new file and run the normal preflight before applying it.

## Export and review

With psql configured for an offline copy of the legacy database, run

    umask 077
    psql -XAt -v ON_ERROR_STOP=1 -v org=fixture -f cmd/cdrop-migrate/export.sql > snapshot.json

Protect the snapshot like the original data. Review prompts, messages and attachment bytes for secrets before import.
The exporter cannot identify secrets embedded in user content. Review the organization, people, addresses, retention
requirements and all four `excluded` counts before applying. The counts
describe rows omitted by the export query and are reported as supplied.
They do not cover unrelated tables. Never pass a raw extension dump.

Version 2 requires nonempty `people` and arrays for `groups`, `messages`
and `hires` (empty arrays are valid). Version 1 remains people-only.
For v2, complete these fields in the private snapshot before preflight.

* Set each group's blank `owner` to one of its legacy member IDs (`u_…`).
  Legacy groups have no owner. The native owner can edit and delete the
  group. Only groups entirely made up of current people qualify. Mixed,
  empty and unresolved rosters are excluded as a unit. Groups larger than
  16 cannot be used for native message fan-out.
* Set each hire's blank `owner` to an explicitly approved legacy person ID.
  The export uses the current preferred name and archives older names.
  A creator or credential holder does not establish ownership. Check
  `model` and fill in a native model label if absent. Review the exported
  prompt in `instructions` (16 KiB limit). For an intentional reset, leave `memory` empty and set
  `"approve_empty_memory": true` on that hire after individual owner review.
  Otherwise omit the approval field and supply
  an approved summary (64 KiB limit) safe for the new owner and worker.
  Legacy working memory spans scoped conversation journals. The exporter
  counts `agents-log/` entries without copying any of them. For hires predating
  stored sessions, the exporter uses the legacy Pi ID derived from the org and
  original name only if the hire name matches its state key. Hires without
  a stable pi session are excluded. Imported hires start paused with no
  delegate, queue, credentials or leases. Review before enabling them.
* Keep message order and participant IDs intact. Only successful human
  web sends between current people with matching reader IDs and
  no answer qualify. The exporter counts all other message rows as excluded.
  Text (up to 8192 bytes), sender, recipient, creation time and read time
  transfer. The sender becomes the invoker. Unread messages enter the
  recipient's inbox. The export sorts by time then legacy ID.
  Delivery time remains unknown. Native retention may differ.
* For each nonempty `reply_to`, verify that the parent precedes the reply.
  Reorder equal-time ties if necessary. Native replies require reversed
  participants, identical thread labels, depth at most 16 and at most
  16 children per parent. Missing parents and incompatible chains fail
  validation. Reconcile them offline before proceeding. Imported children
  consume the parent's reply budget.
* Review each message's optional `files` array in order. The exporter
  excludes the entire message for mismatched metadata or out-of-range
  file sizes. Each file needs a unique simple `name`, standard base64
  `data` and matching byte `size` (1–524288, up to four files). Invalid
  payloads can fail export or preflight. The sender owns the native file
  and the recipient is its only listed reader. The importer computes SHA-256
  and derives stable file IDs from organization, message ID and array index.

The offline `provenance` table stores the optional person `alias`, hire
`aliases`, and message `thread` and ordered file UUIDs, keyed by native
entity UUID. Its count is one per entity with metadata. These records
provide no runtime name resolution, thread lookup, attachment UI or grants.
Thread labels never establish readership or create reply links. Treat this
table as private and reconcile it separately when deleting native data.
The `files` count covers individual native attachments.

## Optional reviewed journal archive

Skip this step to leave all journals behind. The exporter only counts
legacy log rows. It also includes the original hire name as `source_name`
because the preferred display name can change.

1. On the offline copy, independently verify the original log path
   `agents-log/<source_name>/<session>/scope/<scope>` in the selected org.
   Match the exported hire's original name and session exactly. Keep the
   full 64-character lowercase hex scope, including any generation changes.
   Verify a single approved legacy person ID for that scope against trusted
   records. The hash alone cannot prove who participated. Omit unscoped,
   mixed, uncertain or unmappable logs. Never infer the person from hire
   ownership, aliases or credentials.
2. Add a `journals` array under v2 `domains`. Supply one object per scope.
   For each selected entry, retain the positive source sequence and original
   lowercase UUIDv4 ID. Use strictly increasing sequence order. Gaps are
   allowed. Write only reviewed, redacted text (up to 64 KiB per entry).
   Never copy raw log data, tool state, grants or credentials. Free text
   requires manual secret review. Leave the export exclusion counts intact
   because they count omitted raw rows.

Example of one synthetic array element

```json
{
  "org": "fixture",
  "source_name": "ops",
  "session": "pi-1234abcd",
  "scope": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  "principal": "u_00112233445566778899aabb",
  "entries": [
    {"seq": 2, "id": "12345678-1234-4234-8234-123456789abc", "text": "Reviewed the checklist."}
  ]
}
```

3. Append `--archive-journals` to both commands below. Check the
   `journals` count against approved scopes. The private offline table
   preserves the source fields alongside native hire and person identifiers.
   It grants no access and never populates hire memory or queues. Include
   it in backup, retention and deletion reviews. An existing scope must
   match exactly on reimport, including its principal and ordered entries.
   Any change requires offline reconciliation.

## Preflight and apply

Use the target server's local Postgres socket on port 5432. Compare total
and per-domain inserts and unchanged counts with the reviewed snapshot.
Run the second command only when ready.

    bin/cdrop-migrate --manifest snapshot.json --org fixture --socket /var/run/postgresql --database cdrop
    bin/cdrop-migrate --manifest snapshot.json --org fixture --socket /var/run/postgresql --database cdrop --apply

Preflight is read-only. Unknown fields, duplicate keys, invalid references,
duplicate records and manifests over 8 MiB fail validation. Schema creation
can commit independently. Source binding, profiles, email markers, groups,
hires, messages, files, journals and provenance commit together after a second conflict check. Repeat
preflight before cutover and expect zero inserts. Reapplying the same
snapshot is safe. Rows absent from the snapshot are never deleted.
Subsequent edits or receipts can cause conflicts. Restore the backup to
roll back. Keep the legacy data until exclusions have been reconciled.

## Other unsupported data

OAuth can link imported identities by verified email under normal admission
rules. Check OWNER_EMAIL before startup. Active handles, roles, membership policy,
provider identities, login sessions, keys, machines, agent sessions,
permissions, non-DM files, MIME types, provider installations, extension data outside the
listed projection and audit history stay behind. App conversation IDs, batches, transport details, historical display
names and original receipt metadata do not transfer. Hire provider
settings, tools, triggers, access grants, jobs, transcripts and runtime
state also stay behind.
