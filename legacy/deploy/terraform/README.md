# Terraform

Everything Context Drop runs on in Google Cloud, except what holds secrets or points a domain:

- the public Cloud Run service (web, Slack, daemons), the hires' worker (pi-durable), and the mods service (Deno)
- the Cloud SQL (Postgres) instance (with a separate database and role for mods), the file storage bucket, the image repository, and each service's service account

Not here: the secrets' values (`gcloud secrets versions add`), DNS and the domain mappings, and the GitHub deploy identity.

## First time

```sh
gcloud services enable secretmanager.googleapis.com --project PROJECT
gcloud storage buckets create gs://NAME-tfstate --project PROJECT --location us-central1 --uniform-bucket-level-access
gcloud storage buckets update gs://NAME-tfstate --versioning
gh variable set TF_STATE_BUCKET --body NAME-tfstate   # a release plans against this state
cd legacy/deploy/terraform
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
| `context-drop-linear-client-id`, `-client-secret`, `-webhook-secret` | Linear |
| `context-drop-github-client-id`, `-client-secret` | sign-in with GitHub |
| `context-drop-github-app-slug`, `context-drop-github-app-client-id`, `context-drop-github-app-client-secret`, `context-drop-github-app-private-key` | GitHub repository connections, separate from sign-in. Requires the existing `context-drop-slack-key` token-sealing key. |
| `context-drop-google-client-id`, `-client-secret` | sign-in with Google |
| `context-drop-agents-worker-token` | hires: the secret the server and the worker call each other with. Any long random string; with it, and the worker image, the worker is deployed |
| `context-drop-mods-secret` | mods: the shared secret the server and the mods service call each other with. Any long random string |
| `context-drop-mods-db` | mods: Postgres DSN for the mods database and role (`postgres://mods:PASSWORD@/mods?host=/cloudsql/PROJECT:REGION:context-drop`); with this, `context-drop-mods-secret`, and `mods_image`, the mods service is deployed |
| `context-drop-agents-key` | a model for hires of orgs that bring none |
| `context-drop-posthog-key` | product analytics: the PostHog project key the server sends the console's screens, signups, selected activity-log events and message counts to, without names or emails (see [the server guide](../../docs/server.mdx#telemetry)) |
| `context-drop-sentry-dsn` | error reports: the Sentry DSN the server sends its panics, its logged errors, and the console's script errors to, scrubbed of data |

For hosted repository connections, configure a GitHub App installable by other accounts with [these permissions](../../docs/github.mdx#self-host-a-github-app), **Request user authorization (OAuth) during installation** enabled and callback `<base_url>/v1/github/oauth`. Store the slug, client ID (not App ID), client secret and complete multiline RSA PEM in the four corresponding Secret Manager secrets. Terraform injects the group only when all four and the sealing key exist. After an approved deploy, verify **Extensions → GitHub → Connect GitHub** with a selected test repository. Missing settings do not trigger a token prompt.

## Deploying

A release does it (`.github/workflows/deploy.yml`): it builds three images (`server`, `mods`, `agents-worker`), plans with `-var image=… -var mods_image=… -var worker_image=…`, and applies that plan. By hand:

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

Hires use an org or individual E2B key. Before switching, export any required files, retire hosted sandboxes and arrange key migration as described in [Its Computer](../../docs/hires.mdx#its-computer). The deployment no longer injects a shared E2B key. Retire the previous secret separately after draining old revisions.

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

## Retiring the previous billing service

Existing installations must reconcile any outstanding usage and subscriptions before switching servers. Stop checkout, settle outstanding usage and retire Stripe subscriptions and webhooks separately. A code release does not cancel subscriptions.

The Terraform `removed` block retains the old service and database. If they exist, the release guard stops on the proposed state changes. Save a protected state backup and review a saved plan before applying that migration separately. Verify that the former module has only forget actions, with no resource destruction. Transfer retained resources to separate management and retire the old endpoint before the switch. To roll back after detaching, restore the previous module configuration and import retained resources at their original addresses before planning a release.

## Cloud SQL connection budget

Both the org server and the mods service share the Cloud SQL instance (`database_tier`, default `db-f1-micro`). A deploy can keep old and new Cloud Run revisions running at the same time, doubling each service's peak connections:

- **Org server**: `2 × max_instances × (database_conns + 1)` (pool plus 1 `LISTEN` connection per instance). Defaults: `2 × 2 × (3 + 1) = 16` peak (`8` steady state).
- **Mods service** (when enabled): `2 × mods_max_instances × mods_database_conns` (no `LISTEN`). Defaults: `2 × 2 × 1 = 4` peak (`2` steady state).
- **Total default peak**: `20` connections, under `database_max_connections = 22` (`db-f1-micro`'s 25 `max_connections` minus 3 `superuser_reserved_connections` so non-superuser roles like `mods` keep headroom).

Terraform enforces `peak_database_connections <= database_max_connections` via a precondition on `google_sql_database_instance.main`. When scaling up `max_instances`, `database_conns`, `mods_max_instances`, or `mods_database_conns`, upgrade `database_tier` and raise `database_max_connections` together (for example `db-g1-small` allows ~47 usable connections; dedicated tiers allow 97+).

## Rollback

`terraform apply` with the earlier image tag. The database is not touched by a deploy, and has `deletion_protection`.

## Hosted signup alerts via PostHog

Use the built-in **Slack** destination in the production PostHog project with the approved
internal workspace and restricted channel. No webhook or new server secret is needed.

**Migrating an existing destination:** pause it, remove the `signup_email` regex filter and
replace both email templates below. The new events never contain that property, so the old
filter would silently drop every alert. A server release does not update PostHog settings.

Require **all** of these exact matches:

- Event `console_signed_up` (not `console_signed_in` or `person_joined`).
- Event property `$lib` = `context-drop-server`.
- Event property `deployment` = `hosted` (absent on self-hosted and older events).

Set **Plain text message** to `BANG! someone signed up on Context Drop`.
Replace **Blocks**, including any default person link, with:

```json
[{"type":"section","text":{"type":"plain_text","emoji":false,"text":"BANG! someone signed up on Context Drop"}}]
```

Leave attachments and thread/update timestamps empty. Do not include person properties or
links. Check the filters and message with synthetic data before enabling the destination.
Do not replay or backfill events. Delivery is best effort.

## Hosted domains

`base_url` is `https://cdrop.dev` and `callback_url` is `https://contextdrop.dev`: the origin Slack, Linear
and GitHub apps were registered with, which must keep reaching this service. Before clearing
`CALLBACK_URL`, register each app's `/v1/slack/…`, `/v1/linear/…` and `/v1/github/oauth` addresses on
`base_url` with its provider.
