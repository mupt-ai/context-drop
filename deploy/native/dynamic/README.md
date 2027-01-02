# Dynamic Linux adapter for the organizations mod

**Optional personal model subscriptions.** Install the [adapter](../../../mods/hires/gateway/README.md) and dependencies under /opt/cdrop/gateway, root-owned and not tenant-writable, with executable index.mjs and Node on the service PATH. Enable `"hire_plans":true` in broker clients.json before provisioning new tenants. Each receives a private systemd StateDirectory and independent key file under the protected provisioner ledger. Back up keys separately from vaults. Existing tenants need an explicit coordinated unit and ledger migration; toggling this option is not an in-place upgrade. See [hire setup](../../../mods/hires/README.md) for worker requirements.

An alternative to [prepared slots](../organizations.md) on one **dedicated** host. The controller and its organizations mod are trusted to verify the requester and enforce quotas. `submit.py` is the unprivileged `ORG_PROVISIONER`. It sends the existing five-field JSON job, not a token, to a controller-only Unix socket. A socket-activated root process does one bounded reconciliation. Only `OK` after a live check means success. No sudo, shell command construction, cloud API or legacy service.

Each approved name gets a new local PostgreSQL database, peer role, Unix user and native server unit on first delivery. No preallocated runtime. This is process and database isolation for trusted server code, **not** VM isolation or a sandbox for tenant-supplied code. The host, proxy, PostgreSQL administrator and controller are in the trust boundary. Do not run arbitrary workloads here.

## Directory with a Google broker and managed TLS edge

This mode requires a tenant binary supporting GOOGLE_BROKER_URL, and a separately configured broker. Instead of per-host clients, configure clients.json as e.g. `{"domain":"orgs.test","google_broker":"https://console.example.test","reserved":["legacy"]}`. Reserve **all** existing DNS names, including mail and other services. Do not reuse a suffix containing untrusted hosts. Never install Google secrets on these tenants.

Instead of the wildcard nginx TLS setup below, terminate HTTPS at the trusted edge. Pass the exact tenant Host to nginx on 127.0.0.1:799, reject mismatched authorities, and use a default server returning 404 on that listener. Include generated routes and the WebSocket connection map. Permit outbound HTTPS to the public host for readiness. The probe checks the login redirect without following it. A successful job makes only its exact origin public at GET /.well-known/cdrop/tenants/SLUG on the directory host. Do not forward cookies or credentials to that lookup. Verify actual broker sign-in separately before opening intake.

## Member switcher (same-host cdrop.dev tenants)

Only for a single trusted installation of native servers. Create a dedicated cdrop-members system group and /var/lib/cdrop-orgs owned by root:cdrop-members with mode 0750. Set ORG_MEMBERSHIP_ROOT=/var/lib/cdrop-orgs on the signup service and add it to this supplementary group. Set "memberships":true in the broker configuration before creating tenants. For existing tenants, create each SLUG subdirectory owned by its server user and grouped to cdrop-members with mode 2750, add the group and environment variable to its unit, and allow writes only to the tenant's own subdirectory via ReadWritePaths. Restart the services. Never share the directory or its sockets with user code, agents, or other installations.

The socket check reads live account membership by Google subject; the timestamp determines the default org, never access. Offline orgs are skipped. This does not grant cross-origin access: each tenant still checks its own session. Never reuse slugs.

## Operator prerequisites

* Debian-style Linux, Python 3.11+, systemd 252+ with unified cgroups and enforced BPF socket bind filters, nginx 1.22+, PostgreSQL 15+ on the default local socket/port. Install the audited native binary at `/opt/cdrop/current/bin/cdrop-server`. Use root-controlled paths throughout, no writable parents, service drop-ins, global provider settings or inherited application secrets. Keep the controller's service identity separate from every tenant. No untrusted local users.
* Reserve privileged TCP ports **800–999** exclusively for this adapter. Keep `net.ipv4.ip_unprivileged_port_start=1024`. Each unit has only the low-port capability and a bind filter for its assigned IPv4 TCP port. Verify filter enforcement before use. Firewall off backends, metadata and internal networks; expose only nginx on TCP 443. Permit required DNS and provider HTTPS egress. Size CPU, memory, UID range, storage, backups and PostgreSQL connections for actual capacity (pool four per server plus admin and controller headroom); 200 ports is an upper bound, not a capacity promise.
* Use a fresh cluster with UTF-8 `template0`, `listen_addresses=''`, no trust/password fallback, no extra grants or role memberships. For a dedicated tenant cluster, use these `pg_hba.conf` rules in order; if sharing with the controller, add only its exact database/user peer rule before the reject. Reload and verify effective authentication. Administration uses `runuser` as postgres. Tenant roles have no password, no database ownership, and only CONNECT and CREATE on their own DB. Never repurpose a database or a system account.

  ```text
  local  postgres  postgres  peer
  local  sameuser  all       peer
  local  all       all       reject
  ```

* Arrange wildcard IPv4 DNS and a trusted, renewable wildcard certificate for a dedicated suffix, e.g. `*.orgs.test`. Install `/etc/cdrop/wildcard.fullchain.pem` and root-only `/etc/cdrop/wildcard.key`. Include `proxy.conf` once inside nginx `http` on a dedicated listener with no competing sites, caching or request logging. Do not log cookies, query strings, request bodies or authorization headers upstream either. Create `/etc/nginx/cdrop` root-only 0700. Validate nginx config and start nginx. The wildcard is for DNS/TLS only: unknown SNI is rejected and every generated virtual host checks SNI and HTTP authority, fixes the upstream Host and forwards WebSocket upgrades.
* Register a **different** Google web client or GitHub OAuth App for each approved host, with exactly `https://HOST/auth/PROVIDER/callback` (`google` or `github`), no wildcard. The owner's verified address must be available through that provider. Install `/etc/cdrop/clients.json` root:root 0600, e.g. these synthetic placeholders:

  ```json
  {
    "domain": "orgs.test",
    "clients": {
      "north.orgs.test": {"provider":"google", "client_id":"north.apps.googleusercontent.com", "client_secret":"replace-north"},
      "south.orgs.test": {"provider":"github", "client_id":"south", "client_secret":"replace-south"}
    }
  }
  ```

  This map authorizes **names**, not particular owners. Only list names open for reservation by any eligible controller account. The mod may queue an unmapped name; it cannot become ready until configured. No automatic app registration or remote callback validation.

## Wiring

Create `/var/lib/cdrop-provision` root:root 0700 on durable local storage. Install both Python executables in `/usr/local/libexec/cdrop` root-owned, `submit.py` 0755 and `provision.py` 0700. Install the supplied `.socket` and `@.service` in `/etc/systemd/system` as root, mode 0644. Grant membership in the `cdrop-controller` group **only** to the controller service: access to this socket is authority to assert a verified owner. Reload systemd and enable/start `cdrop-provision.socket`, not the template. Configure just the controller with:

```text
ORG_DOMAIN=orgs.test
ORG_PROVISIONER=/usr/local/libexec/cdrop/submit.py
```

The root helper permits no job-specified paths, ports, credentials or commands. It pins the entire request including the controller principal and verified email. Native auth uses `OWNER_EMAIL` for first login and `ALLOW_SIGNUP=false` thereafter; invitations remain available. Owner data and OAuth material are necessarily retained locally in private binding/environment files. Protect these and backups as secrets; never attach them to tickets. Do not dump process environments, enable core dumps or capture socket traffic.

## Recovery and checks

A nonblocking host lock serializes allocation. The durable intent reserves a preflighted random resource namespace and port **before** user/role/database creation. A retry can finish partial creation there. Once pinned, a missing or replaced UID, role OID or database OID fails closed. Existing differing generated files are never overwritten. No destructive rollback, rebinding or port recycling. Keep the ledger, PostgreSQL cluster and system resources consistent; never delete a binding to restart provisioning.

The socket service has a 145-second runtime limit inside the controller's three-minute deadline. Busy, timeout and failed checks return failure to the existing queue for bounded retry. A lost acknowledgement is an unknown outcome: a service or route may already be live. Reconcile the same job, never create a replacement. For `SLUG` run as root:

```text
/usr/local/libexec/cdrop/provision.py status SLUG
```

Success checks pinned resources, active service, local CA-verified HTTPS with actual SNI, `/health` 204, anonymous `/auth/session` 401 and the selected OAuth start redirect's endpoint, client and exact callback. This last check creates short-lived login state but **never follows** the redirect. It does not verify public DNS, provider registration, consent or completed login. Inspect local unit status, capacity, database ACLs and `nginx -t` on failure. Quarantine unexpected state (remove the affected route from the include and reload, stop the unit, pause retries); restore from consistent backups or reconcile manually before resuming. Credential rotation is operator-managed: pause provisioning, update the protected client map and matching private unit environment together, restart and recheck; retain client identity. No automatic deletion or migration.

Offline proof: `python3 -B deploy/native/dynamic/test_provision.py` exercises synthetic jobs, private file generation, interrupted delivery, replay conflicts and HTTP response checks without administration or networking. Before enabling real traffic, rehearse on disposable Linux with two synthetic tenants: verify database and user separation, denied cross-database access and port binding, reboot/retry, unknown and mismatched SNI/Host refusal, OAuth callback and verified owner login, stranger denial, invitation flow, WebSockets and session isolation. These host and provider checks are not covered by the offline suite.
