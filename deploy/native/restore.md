# Isolated Cloud SQL restore for native cutover

Manual runbook for an authorized database operator and independent reviewer.
The restore is an offline source for inventory and export, **never** a serving
instance or a native import target. No traffic change is authorized here.

## 1. Approve the recovery point

- In a restricted change record, identify the source project, region, Cloud SQL
  instance, legacy core database, exact organization ID, data owner, operator,
  reviewer, recovery deadline and scratch-data deletion deadline. A PostgreSQL
  instance backup includes other organizations, roles and the separate mods
  database. Require approval to handle the entire copy before restoring.
  Cloud SQL does not back up the external file bucket; record the corresponding
  protected object versions and retention plan separately.
- For rehearsal select a completed encrypted backup and a matching inventory.
  For final cutover first follow the [write freeze checklist](../../server/README.md#operator-cutover-checklist):
  block writes and webhook intake, drain jobs, stop workers, record pending
  deliveries and confirm writers are idle. Record the UTC freeze boundary,
  then take an on-demand backup and wait for success. Keep the freeze in place.
  Record backup ID, source, UTC times and expiry. Verify key availability and
  retention through rollback. If writes resume, invalidate the final snapshot.

Before taking the final backup, obtain a separately approved counts inventory of the frozen source and retain it privately with the recovery-point record. Compare each restored org against that inventory using inventory-all.sql. Stop on any unresolved membership, missing org or unexplained discrepancy. Reconcile native imported people with approved resolved memberships, not just the exported manifest.

## 2. Restore into quarantine

1. In an approved isolated project and region, provision a **new, empty,
   disposable** Cloud SQL PostgreSQL instance with a unique name, matching
   major version, compatible flags and sufficient storage. Use approved
   encryption, private IP only and an isolated network. Permit only the
   restricted operator host; exclude production routes, public access,
   application identities, replicas, scheduled jobs and outbound integrations.
   Ensure restored jobs or subscriptions cannot run before loading data.
   If isolation or cross-project restore is unsupported, stop for DBA review.
2. In Cloud SQL **Backups**, locate the recorded source and successful backup
   by ID and time. Choose **Restore** and explicitly select the empty target
   project and instance. Restore overwrites the destination. Before confirming,
   have the reviewer read back both fully qualified instance names, backup ID
   and destination isolation settings against the record. Cancel if the source
   is selected, the target is in use or any identifier is ambiguous.
3. Wait for the restore operation to succeed and the target to become runnable.
   Record operation ID and elapsed time. Recheck target networking, access,
   encryption and disabled automation. Treat restored accounts as sensitive;
   never reuse production credentials. Have the DBA provision temporary
   read-only access on the copy to just the required core tables. Do not
   connect a server, worker, mod or provider to the copy.

## 3. Verify before exporting

On an encrypted private host, use a clean client environment and a dedicated
Cloud SQL Auth Proxy bound to loopback on an unused port, using private IP and
only the reviewed **target** connection name. Verify the proxy binding and
instance against the restore record; database names alone cannot distinguish
copies. Use protected authentication, not passwords in arguments or URLs.
The following template assumes that verified listener on port 55432 and
non-secret placeholders set privately by the operator:

```sh
umask 077
PGOPTIONS='-c default_transaction_read_only=on' \
  psql -X -w -h 127.0.0.1 -p 55432 -U "${RESTORE_READER:?}" \
  -d "${RESTORED_CORE_DB:?}" -v ON_ERROR_STOP=1 -v org="${APPROVED_ORG_ID:?}" \
  -f cmd/cdrop-migrate/inventory.sql
```

Require `org_exists` and reconcile memberships, hire totals and exclusions,
missing models, oversized prompts, journal rows, machines and messages with
same-point records. Stop on errors, unexplained differences or missing evidence.
Keep counts private. Do not query production to fill gaps.

Only after sign-off, use [offline export and review](../../cmd/cdrop-migrate/README.md)
with the same explicit restore connection and exact org ID. Write only the
per-org manifest to encrypted private scratch outside the checkout. Review
owners, recipients, attachments, prompts, secrets and all exclusions; omit raw
journals and credentials. Never put data, identifiers, connection details or
raw errors in shared logs, tickets, chat, Git or CI. Transfer only reviewed
material through an approved encrypted channel.

## 4. Rollback gates and disposal

- **Before apply:** restore-test the encrypted pre-import native backup on a
  separate offline database. Verify baseline schema and counts. Use a fresh,
  dedicated native database per org. Require reviewed preflight, matching apply
  counts and repeat preflight with zero inserts before cutover review.
- **Failure before native writes are accepted:** keep native offline. Discard
  the failed target or recover the tested native baseline; reapplying does not
  remove extra rows. To abandon cutover, confirm native intake and workers are
  stopped, then have the owner authorize resuming the untouched legacy service
  and reconciling queued deliveries. Never promote the scratch restore.
- **After native activity:** freeze both sides, preserve encrypted snapshots
  and delivery records, reconcile new writes and external effects, and obtain
  owner approval for a single authoritative host before reopening. Never
  blindly revert routing or replay deliveries.
- **On success or abort:** stop the proxy, revoke temporary access and have
  the reviewer verify the disposable target ID before deletion. Remove scratch
  instances, copies, exports and temporary backups per retention policy; track
  retained copies and expiry under any hold. Preserve the source and rollback
  backups until reconciliation and owner release. Record approvals, discrepancies,
  recovery time and verified cleanup in the restricted record.
