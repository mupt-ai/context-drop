# All-org preservation inventory

Only on an approved isolated legacy restore, with a read-only role and psql configured for that restore (never production):

```sh
psql -X -v ON_ERROR_STOP=1 -f cmd/cdrop-migrate/inventory-all.sql
```

One read-only statement reports counts for every `orgs` row, including empty orgs. `org_number` is the position in bytewise ID order on this snapshot, not a stable identifier. Compare row count with the approved org list. Sum count columns for fleet totals; people are counted per org. Keep results and diagnostics private. A timeout or malformed JSON can abort the query; do not treat failure as zero.

For each org, reconcile memberships without users and stop if no people resolve. Group, hire and message totals split into review candidates and exclusions using `export.sql` filters. Both eligible groups and hires need explicit owners. Missing models and oversized prompts can overlap within eligible hires. Journal rows are not restored as memory, even with reviewed archival. Machines need separate handling. Attachment counts are payload elements on matched web messages, split by message eligibility, not validated files or bytes.

Counts are not import approval or a complete archive audit. Orphan orgs, unattached web rows, non-DM storage and other unsupported domains are outside this report. Follow [offline review and preflight](README.md) before cutover; retain the source until gaps are reconciled.

## Synthetic check

On a disposable local test cluster only (socket directory, port 5432, local passwordless postgres role):

```sh
bash cmd/cdrop-migrate/inventory-all-check.sh /absolute/test/socket/directory
```

The check uses temporary tables and compares the actual query output with expected counts for overlapping membership, mixed rosters, missing users, excluded hires, journal rows, attachment mismatch, cross-org recipients and an empty org. Success produces no diff.
