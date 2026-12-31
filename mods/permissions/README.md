# Permissions

Create one Policy per server namespace. Supply an Active callback for
the local identity directory and an Allow callback for installed service
routes and default operations. Both run during authorization, including
nested calls. Keep them local and nonblocking.

Install Policy.Mod with the permissions storage schema. Set core.Config.Authorize
to Policy.Authorize. Call Reload after installation and BootstrapOwner with
the authenticated founding person's full ID. After an ambiguous write the policy
denies user requests while it reloads under a separate five-second service
deadline. If that fails, user requests stay denied until recovery succeeds.
The server calls Recover after authentication to retry a failed reload.
One request retries at a time. New requests can recover the policy after
a longer outage without requiring a restart or replaying the mutation.

The owner defines immutable roles containing exact action and method pairs.
A direct grant can be delegable. Its holder may delegate a subset once.
Deleting the parent removes all dependents. Data ownership remains the
responsibility of each destination mod.

One process owns writes and serves an in-memory snapshot. Run the Postgres
tests with CONTEXT_DROP_TEST_POSTGRES set and go test -race ./e2e/mods/permissions.
