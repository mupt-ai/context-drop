# Terraform

Everything Context Drop runs on in Google Cloud, except what holds secrets or points a domain:

- the public Cloud Run service (web, Slack, daemons), the hires' worker (pi-durable), the mods service (Deno), and the billing service
- the Cloud SQL (Postgres) instance (with a separate database and role for mods), billing's own Cloud SQL instance, the drops bucket, the image repository, and each service's service account

Not here: the secrets' values (`gcloud secrets versions add`), DNS and the domain mappings, and the GitHub deploy identity.

## First time

```sh
gcloud services enable secretmanager.googleapis.com --project PROJECT
gcloud storage buckets create gs://NAME-tfstate --project PROJECT --location us-central1 --uniform-bucket-level-access
gcloud storage buckets update gs://NAME-tfstate --versioning
gh variable set TF_STATE_BUCKET --body NAME-tfstate   # a release plans against this state
cd deploy/terraform
terraform init -backend-config="bucket=NAME-tfstate"
terraform plan \
  -var project=PROJECT \
  -var bucket=BUCKET \
  -var base_url=https://contextdrop.example.com \
  -var image=IMAGE \
  -var mods_image=MODS_IMAGE \
  -var worker_image=WORKER_IMAGE \
  -out plan
```

The database and the bucket cannot be destroyed by Terraform (`prevent_destroy`), and a release applies only a plan that changes the Cloud Run services, so a plan that wants more is applied by hand.

A new project needs the Secret Manager API on before its first plan, which reads the secrets that exist (`gcloud services enable secretmanager.googleapis.com`).

The identity a release deploys with (`GCP_DEPLOY_SERVICE_ACCOUNT`) plans too, so it reads everything here and writes the state: beside `roles/run.admin` it needs `roles/storage.objectAdmin` on the state bucket and read access to the project (`roles/viewer` and `roles/iam.securityReviewer`).

## Secrets

Make each one once. A secret that exists is given to the servers it is for; one that does not leaves its feature off.

| Secret | Turns on |
| --- | --- |
| `context-drop-database-url`, `context-drop-admin-token` | required |
| `context-drop-slack-key` | orgs' own Slack apps, and sealed tokens |
| `context-drop-openai-key` | Slack's auto mode and agents' names |
| `context-drop-slack-client-id`, `-client-secret`, `-signing-secret` | the old shared Slack app, for orgs already on it; no org installs it new (each makes its own with `cdrop slack setup`, or the form in the console) |
| `context-drop-linear-client-id`, `-client-secret`, `-webhook-secret` | Linear |
| `context-drop-github-client-id`, `-client-secret` | sign-in with GitHub |
| `context-drop-github-app-slug`, `context-drop-github-app-client-id`, `context-drop-github-app-client-secret`, `context-drop-github-app-private-key` | GitHub repository connections, separate from sign-in. Requires the existing `context-drop-slack-key` token-sealing key. |
| `context-drop-google-client-id`, `-client-secret` | sign-in with Google |
| `context-drop-agents-worker-token` | hires: the secret the server and the worker call each other with. Any long random string; with it, and the worker image, the worker is deployed |
| `context-drop-mods-secret` | mods: the shared secret the server and the mods service call each other with. Any long random string |
| `context-drop-mods-db` | mods: Postgres DSN for the mods database and role (`postgres://mods:PASSWORD@/mods?host=/cloudsql/PROJECT:REGION:context-drop`); with this, `context-drop-mods-secret`, and `mods_image`, the mods service is deployed |
| `context-drop-agents-key` | a model for hires of orgs that bring none |
| `context-drop-e2b-key` | hires' computers, for orgs that bring no E2B key |
| `context-drop-posthog-key` | product analytics: the PostHog project key the server sends the console's screens, a few activity-log events and a count of messages sent to, by hashed IDs except for consenting production signups (see [the server guide](../../docs/server.mdx#telemetry)) |
| `context-drop-billing-token`, `-billing-db`, `-billing-stripe-key`, `-billing-stripe-webhook-secret` | [billing](#billing): the secret the server and the billing service share, billing's Postgres DSN, its Stripe secret key, and its webhook's signing secret. With these, `billing_image` and `billing_stripe_prices`, the billing service is deployed and the server runs computers on its E2B account only for orgs on a plan |
| `context-drop-sentry-dsn` | error reports: the Sentry DSN the server sends its panics, its logged errors, and the console's script errors to, scrubbed of data |

For hosted repository connections, configure a GitHub App installable by other accounts with [these permissions](../../docs/github.mdx#self-host-a-github-app), **Request user authorization (OAuth) during installation** enabled and callback `<base_url>/v1/github/oauth`. Store the slug, client ID (not App ID), client secret and complete multiline RSA PEM in the four corresponding Secret Manager secrets. Terraform injects the group only when all four and the sealing key exist. After an approved deploy, verify **Connections → GitHub → Connect GitHub** with a selected test repository. Missing settings do not trigger a token prompt.

Example for a single secret:

```sh
printf %s "$VALUE" | gcloud secrets create context-drop-e2b-key --project PROJECT --data-file=-
```

## Deploying

A release does it (`.github/workflows/deploy.yml`): it builds all four images (`server`, `mods`, `agents-worker`, `billing`), plans with `-var image=… -var mods_image=… -var worker_image=… -var billing_image=…` and billing's settings from the repository's variables, and applies that plan. By hand:

```sh
terraform plan \
  -var project=PROJECT \
  -var bucket=BUCKET \
  -var base_url=https://contextdrop.example.com \
  -var image=REGION-docker.pkg.dev/PROJECT/context-drop/server:TAG \
  -var mods_image=REGION-docker.pkg.dev/PROJECT/context-drop/mods:TAG \
  -var worker_image=REGION-docker.pkg.dev/PROJECT/context-drop/agents-worker:TAG \
  -out plan
terraform apply plan
```

## Hires

With `worker_image` given and the secret `context-drop-agents-worker-token` made, a second service, `context-drop-agents-worker`, runs pi-durable for the hires, and the public server is told its address. The worker has an identity of its own with no access to the database or the bucket; only the public server's service account may call it. It keeps nothing a hire needs, so `worker_min_instances` and `worker_max_instances` set only how fast it answers and how much it can take at once. None stay up by default: the first message after a quiet spell waits a few seconds for one to start. Without the image or the secret, hires are off.

## Mods service

With `mods_image` given and both `context-drop-mods-secret` and `context-drop-mods-db` created in Secret Manager, a separate Cloud Run service (`context-drop-mods`) runs mods in Deno and the public server is given `CONTEXT_DROP_MODS_URL` and `CONTEXT_DROP_MODS_SECRET`. The mods service has its own service account with access only to `context-drop-mods-secret`, `context-drop-mods-db`, and the Cloud SQL proxy (`roles/cloudsql.client`) — never the org server's secrets, storage bucket, or core database. Only the public server's service account may invoke it (`roles/run.invoker`).

It runs with low concurrency (`mods_concurrency = 4`), `cpu_idle = true`, `mods_min_instances = 0`, `mods_max_instances = 2`, `mods_database_conns = 1`, `mods_memory = "2Gi"` (headroom for up to four 256 MB-heap Deno processes), and a 20-minute request timeout (`1200s`, above the 15-minute mod limit).

On first apply, pass the write-only password for the `mods` Postgres role (it is never stored in Terraform state) and store the matching DSN in `context-drop-mods-db`:

```sh
MODS_DB_PASS=$(openssl rand -hex 24)
printf %s "postgres://mods:${MODS_DB_PASS}@/mods?host=/cloudsql/PROJECT:REGION:context-drop" \
  | gcloud secrets create context-drop-mods-db --project PROJECT --data-file=-
printf %s "$(openssl rand -hex 32)" \
  | gcloud secrets create context-drop-mods-secret --project PROJECT --data-file=-
TF_VAR_mods_database_password="$MODS_DB_PASS" TF_VAR_mods_database_password_version=1 terraform plan \
  -var project=PROJECT -var bucket=BUCKET -var base_url=https://contextdrop.example.com \
  -var image=IMAGE -var mods_image=MODS_IMAGE -var worker_image=WORKER_IMAGE \
  -out plan
terraform apply plan
```

Subsequent releases omit both variables and produce no diff on the Postgres role. To rotate the password later, update it with `gcloud sql users set-password` and add a new version to `context-drop-mods-db`.

Cloud SQL automatically grants built-in Postgres users `cloudsqlsuperuser`; revoke it once after the first apply so the `mods` role cannot access the core database:

```sql
REVOKE cloudsqlsuperuser FROM mods;
ALTER DATABASE mods OWNER TO mods;
REVOKE ALL ON DATABASE context_drop FROM PUBLIC;
```

If an existing deployment already has mod tables in the core database, run a one-time copy into the `mods` database with `CONTEXT_DROP_MODS_MIGRATE_FROM` before switching the server over (before revoking core DB access, or using an operator credential).

## Billing

The billing service (`billing/`) runs hires' computers on the server's E2B account through Stripe: the Team plan, checkout and the customer portal on the console's Billing page, the spending limit, and usage sent to Stripe's meter. It is a Cloud Run service of its own (`context-drop-billing`), public because owners' browsers call it from the console and Stripe sends its webhook there, with its own identity that reads only billing's four secrets, and its own Cloud SQL instance of the same name. One instance always runs: every minute it sends usage to Stripe and ends deleted orgs' subscriptions.

It is deployed once `billing_image` and `billing_stripe_prices` are given and its four secrets exist. A release passes the repository's variables `BILLING_STRIPE_PRICES` (`team=USAGE_PRICE+FEE_PRICE`), `BILLING_URL` (its public origin once a domain is mapped; unset, the run.app address) and `BILLING_STRIPE_AUTOMATIC_TAX` (`true` once the Stripe account has Stripe Tax set up). Until then billing is off, and the server runs computers on its E2B account for every org that has none of its own.

Turning it on changes who gets those computers: from the next deploy, only orgs on the Team plan, and every other org gives its agents its own E2B key (`cdrop hire edit NAME --e2b-key`). The prices and keys say which Stripe account it charges, so test-mode ones charge nobody, and also let anyone subscribe with a test card.

The first time, by hand:

```sh
# 1. Stripe (Developers → Webhooks): an endpoint at https://BILLING_HOST/v1/billing/stripe for the
#    checkout.session.*, customer.subscription.* and invoice.* events billing reads (the switch in
#    billing/internal/billing/webhook.go). Its signing secret goes in step 2.
# 2. The secrets.
BILLING_DB_PASS=$(openssl rand -hex 24)
printf %s "postgres://billing:${BILLING_DB_PASS}@/billing?host=/cloudsql/PROJECT:REGION:context-drop-billing" \
  | gcloud secrets create context-drop-billing-db --project PROJECT --data-file=-
printf %s "$(openssl rand -hex 32)" | gcloud secrets create context-drop-billing-token --project PROJECT --data-file=-
gcloud secrets create context-drop-billing-stripe-key --project PROJECT --data-file=-             # paste sk_…, then Ctrl-D
gcloud secrets create context-drop-billing-stripe-webhook-secret --project PROJECT --data-file=-  # paste whsec_…, then Ctrl-D
# 3. The prices, and the address once a domain is mapped.
gh variable set BILLING_STRIPE_PRICES --body "team=price_USAGE+price_FEE"
gh variable set BILLING_URL --body https://BILLING_HOST
# 4. The first plan makes the instance, the database and its role, the identity and the service.
TF_VAR_billing_database_password="$BILLING_DB_PASS" TF_VAR_billing_database_password_version=1 terraform plan \
  -var project=PROJECT -var bucket=BUCKET -var base_url=https://contextdrop.example.com \
  -var console_url=https://console.contextdrop.example.com \
  -var image=IMAGE -var mods_image=MODS_IMAGE -var worker_image=WORKER_IMAGE \
  -var billing_image=REGION-docker.pkg.dev/PROJECT/context-drop/billing:TAG \
  -var billing_url=https://BILLING_HOST -var "billing_stripe_prices=team=price_USAGE+price_FEE" \
  -out plan
terraform apply plan
# 5. The domain.
gcloud beta run domain-mappings create --service context-drop-billing --domain BILLING_HOST --region REGION
```

Releases after that pass neither password variable and change only the service. To rotate the password, `gcloud sql users set-password billing --instance context-drop-billing` and add a version to `context-drop-billing-db`. To change Stripe accounts (test mode to live), add new versions to the key and webhook secrets, set `BILLING_STRIPE_PRICES` to that account's prices, and deploy.

## Cloud SQL connection budget

Both the org server and the mods service share the Cloud SQL instance (`database_tier`, default `db-f1-micro`). A deploy can keep old and new Cloud Run revisions running at the same time, doubling each service's peak connections:

- **Org server**: `2 × max_instances × (database_conns + 1)` (pool plus 1 `LISTEN` connection per instance). Defaults: `2 × 2 × (3 + 1) = 16` peak (`8` steady state).
- **Mods service** (when enabled): `2 × mods_max_instances × mods_database_conns` (no `LISTEN`). Defaults: `2 × 2 × 1 = 4` peak (`2` steady state).
- **Total default peak**: `20` connections, under `database_max_connections = 22` (`db-f1-micro`'s 25 `max_connections` minus 3 `superuser_reserved_connections` so non-superuser roles like `mods` keep headroom).

Terraform enforces `peak_database_connections <= database_max_connections` via a precondition on `google_sql_database_instance.main`. When scaling up `max_instances`, `database_conns`, `mods_max_instances`, or `mods_database_conns`, upgrade `database_tier` and raise `database_max_connections` together (for example `db-g1-small` allows ~47 usable connections; dedicated tiers allow 97+).

## Rollback

`terraform apply` with the earlier image tag. The database is not touched by a deploy, and has `deletion_protection`.

## Hosted signup alerts via PostHog

The production Cloud Run service (`context-drop`, `https://contextdrop.dev` and
`https://console.contextdrop.dev`, default PostHog US endpoint) offers the optional
[signup email](../../docs/server.mdx#dashboard-signups) with the existing analytics key.
A merge alone does not deploy it. A tagged release or the Release workflow deploys the server;
there is no additional secret or direct Slack sender. Review access, retention and deletion in
both systems before release. Exclude `signup_email` from other exports and person enrichment.

In the hosted PostHog project, add the built-in **Slack** destination for the approved internal
workspace and restricted channel. Give the PostHog app access. Use **all** of these filters:

- Event exactly `console_signed_up` (not `console_signed_in` or `person_joined`).
- Event property `$lib` exactly `context-drop-server`.
- Event property `signup_email` matches regex `^[^@[:space:]<>&]+@[^@[:space:]<>&]+$`.
  Skip missing or unsafe values, even if this excludes some valid addresses.

Set **Plain text message** to `BANG! {event.properties.signup_email} signed up on Context Drop`.
Replace the default **Blocks** (including the person link) with:

```json
[{"type":"section","text":{"type":"plain_text","emoji":false,"text":"BANG! {event.properties.signup_email} signed up on Context Drop"}}]
```

Leave attachments and thread/update timestamps empty. Do not fall back to person properties,
replay events or backfill. Check the template with synthetic input before enabling the destination.
