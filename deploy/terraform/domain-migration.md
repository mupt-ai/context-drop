# Retire contextdrop.dev

The destination is `https://cdrop.dev`, with `app.cdrop.dev` for the dashboard and
`docs.cdrop.dev` for Mintlify. Keep ownership, DNS and certificates for the old names indefinitely,
not a second API. **Do not enable retirement to start the move.** It stops old daemons, not just browsers.

## Owner checklist before changing links

1. In the production project run `gcloud beta run domain-mappings list --region us-central1`.
   Both apex names and `console.contextdrop.dev` must stay Ready on `context-drop`. Map
   `app.cdrop.dev` directly to that service and publish the DNS records Cloud Run returns.
   Wait for Ready and valid TLS before enabling the second dashboard host. Do not point
   `app` at a forwarding service. Leave `console.cdrop.dev` forwarding to the old dashboard
   until retirement; then replace registrar forwarding with its own mapping to the service.
   Both legacy console names must lead to `app.cdrop.dev`, never back to each other.
   Test a profile with the previous 301 cached as well as a clean one. Reserve mappings to that service for `www.contextdrop.dev` and
   `www.cdrop.dev` at retirement; publish their returned records and require valid TLS on
   both before advertising redirects. DNS pointing at an apex alone is insufficient.
2. Add `docs.cdrop.dev` to the existing Mintlify project. Publish the validation and routing
   records it supplies. Check TLS, nested pages, assets, search and canonical tags. Keep
   `docs.contextdrop.dev` working until then; configure path/query-preserving HTTPS redirects
   there separately, including tests of hash links. It does not reach Cloud Run.
3. Inventory provider registrations, remote extension URLs, callback overrides, billing return
   URLs, Stripe webhooks, monitors and automation. Keep the billing service on its current
   origin unless separately mapped and verified. Record prior nonsecret settings and revision.
   Never copy keys, cookies or bearer tokens to test a second hostname.

## Order of operations

Each row is a separate approved change. These are repository variables in `.github/workflows/deploy.yml`,
passed as lowercase Terraform inputs and then `CONTEXT_DROP_` settings. Dashes mean unset.
Use full HTTPS origins; **A** = `https://contextdrop.dev`, **B** = `https://cdrop.dev`,
**CA** and **CB** = `https://console.contextdrop.dev` and `https://app.cdrop.dev`.

| Stage | BASE_URL | CONSOLE_URL | OLD_CONSOLE_URL | CALLBACK_URL | RETIRE_LEGACY_HOSTS |
|---|---|---|---|---|---|
| Deploy support first | A | CA | – | – | false |
| Test second console (alias slot) | A | CA | CB | – | false |
| New public links | B | CB | CA | A | false |
| Providers migrated | B | CB | CA | – | false |
| Retire after drain | B | CB | – | – | true |

Use Terraform 1.14.2, locked Google 6.x and existing GCS backend. Run `terraform fmt -check`,
`terraform init -backend-config="bucket=$TF_STATE_BUCKET"`, `terraform validate` and the workflow's
`terraform plan -out plan` with current images and all existing inputs. Review privately for only
intended Cloud Run changes; stop on replacement, storage, IAM or database changes. DNS and provider
registrations are outside this plan. Avyay must approve each release/deploy separately.

- Before new links: add CB `/auth/google/callback` alongside CA, check consent domains and
  allowed origins. Coordinate the GitHub **login** OAuth App callback change to CB
  `/auth/github/callback` with the console switch. Drain in-flight logins; if only one URL is
  allowed, schedule a sign-in pause. Alias sign-in starts on the primary. Existing `cd_web`
  cookies remain host-only; `cd_oauth` and `cd_connect` must not be shared across domains.
- Before clearing CALLBACK_URL: register B `/v1/github/oauth` on the separate GitHub App,
  `/v1/linear/oauth` and `/v1/linear/events` for Linear, `/v1/slack/oauth` and
  `/v1/slack/events`, `/v1/slack/events/{org}`, `/v1/slack/bots/events/{app}` for every
  applicable app and bot. Update saved manifests and installed subscriptions, not just templates.
  Keep old URLs allowed during retries. Check overrides and remote extensions individually;
  this setting changes the extension Host public URL, not external registrations. Test Connect
  from each console, installation, event delivery once and retries with an authorized test org.
- After B is verified, ship a separate reviewed CLI/defaults change: `pool.DefaultServer`,
  upload setup, installer/update/uninstall hints, console links, docs, examples and workflows.
  Do not rename Go imports or tailnet capability identifiers. Until then generated commands
  explicitly name B. Test `cdrop join --server https://cdrop.dev` on a fresh machine.
  Existing `~/.context-drop/org.json` machines stay on A. Require a reviewed re-enrollment
  plan for every machine (including offline systems) before retirement. Preserve names, shares
  and permissions; verify identity and WS reconnect before revoking old access. Do not rewrite
  server fields under existing credentials. Review config.toml, endpoint/token environment pairs,
  CI clients, custom servers and self-hosted installs separately.

## Go/no-go and rollback

At every step check DNS and TLS with `dig +short HOST` and `curl -sS -D - -o /dev/null https://HOST/`
(no `-k` or `-L`). Before retirement both apexes must serve `/health`, `/install.sh` and
unexpired `/d/{id}` directly. Verify old and fresh clients can list, upload/download identical
bytes, reconnect `/v1/{org}/connect` after revision turnover, and complete browser/device login.
Check each host's cookie jar, approval and invite links and a cancelled OAuth flow.

Require zero remaining old integrations, API traffic and WS connections over the longest retry,
client check-in and link lifetime (at least the configured 168h maximum drop TTL after last old issuance).
Wait for old invites, approvals and login links to expire. Traffic silence alone cannot account for
an offline client. Count by host/status only; never log URLs containing codes or tokens.

After retirement, test old apex and both www roots with `/?from=a%2Fb#intro`: one noncached
302 to B with the query unchanged and the browser retaining `#intro`. Check `/install.sh`,
`/d/{id}` and CA `/new?org=lab` (to CB). Only listed page routes and benign query keys in
`cli/internal/servermain/redirect.go` move. Expect 410 without Location for retired API,
upgrades, POSTs, auth callbacks, unknown queries and credential-bearing links. No wildcard proxy.

On unexpected 410s, auth failures, event loss or loops, stop and restore the previous approved
row/revision first. Restore provider URLs in coordination with sign-in; swap CA/CB back while
retaining both hosts, and keep B reachable for updated clients. Revert Mintlify independently.
Do not destroy mappings, rotate secrets, roll back data or reverse a cached redirect. Recheck
both generations of clients and replay missed events through provider controls only after recovery.
