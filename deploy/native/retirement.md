# Retiring the legacy product

**Blocked in this checkout.** Root Go builds use `core/`, not the separate
`legacy/go.mod`, but release, deployment, installation and CI still depend on
`legacy/`. This is a source audit, not evidence of a live cutover.

## Stop conditions

Do not redirect the existing installer until the native CLI supports its offline `cdrop version` check or a replacement installer independently verifies the installed artifact without invoking a relay.

Do not start removal until the operator records the cutover and rollback
expiry times, confirms the window has closed for every affected organization
and signs off on the [cutover checklist](../../server/README.md). Keep the
last known-good revision, artifacts, infrastructure configuration and
restore-tested backups available through that decision. Expiry alone is not
permission to delete data. Stop if any of the following is unresolved:

- Native recovery has not been demonstrated independently of legacy, or old
  clients, callbacks, queues, workers or provider subscriptions still need it.
- [Migration](../../cmd/cdrop-migrate/README.md) counts, aliases, permissions,
  journal exclusions, freeze-interval deliveries or uncertain external effects
  remain unreconciled. Do not replay uncertain actions.
- Owners have not approved replacements or explicit exclusions for multiple
  trigger rules, CI polling, follow-ups, staged approvals, sandbox provisioning,
  remote sessions, billing and scoped conversation history. Verify fresh
  credentials, machine enrollment, sender grants and provider consent.
- Ownership of shared infrastructure, backups, retention obligations or
  required checks is unknown. These cannot be established from source alone.

## Removal order after sign-off

1. **Prevent redeployment first.** Hold releases and drain pending runs.
   In `.github/workflows/release.yml` disconnect the `deploy` caller before
   retiring or replacing `deploy.yml`. The latter builds `server`, `mods` and
   `agents-worker` from the legacy context and applies `legacy/deploy/terraform`.
   Do not point it at the root unchanged. Keep the infrastructure source until
   step 5. Require separate approval for production changes.
2. **Replace distribution before removing the old server.** Switch release
   coverage, cache inputs and cross-builds to root `./cmd/cdrop`. Move or
   replace `/install.sh` (`legacy/install.go` embeds `legacy/client/install.sh`)
   and verify supported platforms, version selection, checksums and upgrades.
   Preserve the single top-level `cdrop` CLI asset contract or migrate consumers
   first. `make package-native` produces a different multi-binary `bin/` layout;
   the migration CI artifact is not a published CLI release. Confirm a native
   deployment path and replacement public docs before retiring their old hosts.
3. **Move checks while both trees exist.** In `.github/workflows/test.yml`
   drop both `legacy/go.sum` cache entries, legacy coverage, tmux e2e, label
   lint, stack e2e, the `cd legacy` PostgreSQL block and `agents-worker` job.
   Keep native coverage, modkit, PostgreSQL and migration rehearsal, including
   the `test` aggregate over `cli`, `postgres`, `migration`. Replace or retire
   `docs.yml` path filters, cache and validation for `legacy/docs`. Coordinate
   required-check names before dropping jobs; update `.github/PULL_REQUEST_TEMPLATE.md`.
4. **Close legacy access.** Confirm zero old traffic and drained deliveries;
   remove obsolete routes, callbacks and subscriptions. Confirm workers and
   services are stopped, then revoke legacy-only runtime grants and credentials.
   Preserve access needed for authorized backup recovery and infrastructure
   management. Never resume dual writers.
5. **Hand off infrastructure before deleting its definition.** Have the owner
   account for each resource managed by `legacy/deploy/terraform`. Transfer
   management of retained services, SQL, storage, registry, IAM and project
   services first. Require a reviewed plan with no unintended deletion or
   replacement. Retire only approved legacy-only resources. Keep retained data
   under its own disposition schedule; neither source removal nor window expiry
   authorizes a blanket destroy.
6. **Remove source last.** Update `README.md`, `CONTRIBUTING.md`, `AGENTS.md`,
   `modkit/README.md` and `server/README.md` to remove stale links, commands and
   shipping claims. Preserve historical feature gaps without live source links.
   Delete `legacy/` as a unit once no consumer needs it. Keep `cmd/cdrop-migrate/`,
   `e2e/migration/testdata/legacy.sql`, imported-ID migrations and native archive
   inputs: they describe the source format, not a dependency on the old module.
7. **Verify before resuming releases.** Recheck workflows, module references,
   packaging and links for live legacy paths. Have the coordinator run native
   checks serially, including migration rehearsal and archive/installer checks
   with the old tree absent. Record results, retained asset owners and deletion
   dates. Keep releases held if any gate fails.
