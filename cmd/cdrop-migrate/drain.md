# Legacy drain check

Use a read-only role on an approved isolated PostgreSQL restore of the frozen snapshot, never the native target. From the repository root, substituting the local restore name:

```sh
psql -X -q -v ON_ERROR_STOP=1 -v VERBOSITY=terse -d legacy_restore -f cmd/cdrop-migrate/drain.sql
```

Require success and one global counts row. Keep diagnostics private. Stop on errors, invalid states/hires or unexpected coverage (`agent_state_rows`, `hires_checked`; compare all hires with inventory, not just import candidates).

- Require zero `unfinished_jobs`, `hires_with_turn` and `hires_unsettled`. Legacy `hires/state.go` and `runner.go` keep claimed work in `agents.*.pending` until completion. `turn` and sender-payment `unsettled` are overlapping markers, not extra jobs. Archived parked history is not the queue. Native import does not resume jobs.
- Reconcile every nonzero relay, start, receipt, sending or unanswered ask count before switching. These are retained records, not a live task total. They can overlap or outlast timeouts; the query deliberately does not age them out against the restore clock. Never clear rows to pass. After further legacy activity, check a fresh frozen snapshot.
- Zero counts cannot establish that machine agents, delegated work, in-memory calls or provider retries have stopped. Independently confirm task completion with operators, freeze all intake, verify workers stopped and reconcile provider delivery IDs separately per the [cutover checklist](../../server/README.md#operator-cutover-checklist).
