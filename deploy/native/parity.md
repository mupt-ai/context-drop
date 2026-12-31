# Native cutover parity gates

**Not a drop-in replacement.** Static source review only. Checks below are pending, for the coordinator with synthetic fixtures and fake providers. P0 blocks general cutover. P1 blocks enabling the affected workflow; record an owner and explicit exclusion if deferred. Use the [operator checklist](../../server/README.md) for sequencing and rollback.

## P0 — Installation, enrollment and hands-off use

The [legacy quickstart](../../legacy/README.md) assumes `cdrop setup`, `setup --local` and `share`. The [native CLI](../../cmd/cdrop/main.go) uses `login SERVER` and device approval. An unsigned harness launch runs the underlying program, not a local Context Drop organization. Native packaging in `Makefile` does not switch legacy release channels. [Machine registration](../../client/README.md) does not itself configure harness approvals, live delivery or remote starts.

- [ ] From clean and upgraded homes, verify the intended installer selects native `cdrop` and the published human and agent instructions match it. Provide a supported local-only path or explicitly retire it; never report a bare harness launch as enrollment.
- [ ] With closed signup, verify first owner, imported member and stranger denial. Complete browser and `--no-browser` approval, switch between two profiles, reconnect the daemon and verify machine identity. Check local logout separately from server revocation and socket closure.
- [ ] On Claude, Codex, Pi, OpenCode and Antigravity, verify repeat setup preserves unrelated settings and Context Drop tools and commands run without approval prompts, including auto mode. Confirm unshared sessions stay private and remote launch stays off by default.

## P0 — CLI and scripted callers

[Legacy commands](../../legacy/docs/cli.mdx) are not the native contract. [Relay discovery](../../cmd/cdrop/relay.go) resolves advertised aliases; [messages](../../mods/messages/mod.go) exposes `send`, `ask`, `inbox` and `reply`. This does not preserve `send --wait`, `list`, `read` or `start --in tmux`. Interactive output stays local; [live delivery](../../mods/harnesses/README.md) depends on the adapter. Legacy `/v1` clients and TypeScript mod deployments also need explicit replacements, not just a new server URL.

- [ ] Map each retained script to a supported command or SDK call. Exercise help, positional arguments, structured output, exit status and permission denial. Reject unsupported flags before sending or starting anything.
- [ ] With two identities verify discovery, private send, inbox and correlated reply. Distinguish queued, delivered and answered; demonstrate timeout and offline behavior. For retained session workflows verify authorized visibility, opt-in start, stop and reconnect without duplicate execution.

## P0 — Provider access and event continuity

[Migration exclusions](../../cmd/cdrop-migrate/README.md) include installations, permissions, hire tools, triggers and jobs. [GitHub, Slack and Linear](../../extensions/README.md) are optional, separate from login OAuth. Method grants can cover a whole installation. A verified inbox entry is not a routed message; the [dispatch example](../../examples/dispatch/main.go) processes one event and leaves cursor storage to its caller.

- [ ] For each retained provider verify disabled-by-default behavior, owner connection, expected account and separate read/write grants. Reject unauthorized writes and invalid signatures. Deliver a duplicate signed fixture once; verify explicit replies reach only the original GitHub issue, Slack thread or Linear thread.
- [ ] Reconcile delivery IDs at the freeze boundary. Prove one active consumer per route, durable cursor recovery, unrelated-target skipping and no duplicate forwarding after interruption. Check disconnect and same-account reconnect invalidate old access and subscriptions. Keep intake off for unverified routes.

## P0 — Trigger semantics and worker recovery

[Legacy GitHub rules](../../legacy/docs/hires.mdx) combine alternatives and conditions such as branch and involvement. [Native hires](../../mods/hires/README.md) allow one exact account/target/kind subscription per hire, starting at the inbox tip. Idle claims drive polling. Event turns have no tools, shared memory or automatic reply. Replacing a subscription drops backlog; interrupted event leases fail rather than retrying the model.

- [ ] Map every required rule and downstream action. Replay matching and near-miss fixtures (wrong branch, actor, target or account). Require one intended result and zero unintended wakes. Never broaden a filter to make it fit; keep unsupported rules disabled.
- [ ] Verify owner and worker feed grants, pause/resume, access loss and cursor recovery. Check event history, no unintended tool calls or replies, visible interrupted-lease failure and an assigned recovery path. Account separately for events received before subscription creation.

## P1 — Extended integrations

- [ ] Map [Slack linking and agent bots](../../legacy/docs/slack.mdx) and [Linear workflows](../../legacy/docs/linear.mdx) to supported identities, targets and actions. Verify attribution, thread scope and denied destinations before enabling each bridge.
- [ ] For [GitHub watches](../../extensions/README.md), demonstrate persistent polling, restart-safe notification deduplication and follow-up ownership. Snapshot comparison alone does not schedule work. Explicitly replace or exclude review-thread cursors, branch deletion and squash merge; do not treat a passing check as merge approval.
