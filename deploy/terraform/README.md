# Terraform

Everything contextdrop.dev runs on in Google Cloud, except what holds secrets or points a domain:

- the public Cloud Run service (web, Slack, daemons), and a private one that runs chiefs of staff
- the Cloud SQL (Postgres) instance, the drops bucket, the image repository, and the servers' service account

Not here: the secrets' values (`gcloud secrets versions add`), DNS and the domain mappings, and the GitHub deploy identity.

## First time

```sh
gcloud storage buckets create gs://NAME-tfstate --project context-drop --location us-central1 --uniform-bucket-level-access
gcloud storage buckets update gs://NAME-tfstate --versioning
cd deploy/terraform
terraform init -backend-config="bucket=NAME-tfstate"
terraform plan -var image=IMAGE -out plan
```

`imports.tf` takes over what already exists. Read the first plan: it shows where Terraform's settings differ from the real ones, notably the Postgres version and the bucket's location. The database and the bucket cannot be destroyed by Terraform (`prevent_destroy`), and a release applies only a plan that changes the two servers, so a plan that wants more is applied by hand. Set `database_version` and `bucket_location` to what is there, and apply only a plan with nothing unexpected in it.

## Secrets

Make each one once. A secret that exists is given to the servers it is for; one that does not leaves its feature off.

| Secret | Turns on |
| --- | --- |
| `context-drop-database-url`, `context-drop-admin-token` | required |
| `context-drop-slack-key` | orgs' own Slack apps, and sealed tokens |
| `context-drop-openai-key` | Slack's auto mode and agents' names |
| `context-drop-slack-client-id`, `-client-secret`, `-signing-secret` | a shared Slack app |
| `context-drop-linear-client-id`, `-client-secret`, `-webhook-secret` | Linear |
| `context-drop-github-client-id`, `-client-secret` | sign-in with GitHub |
| `context-drop-google-client-id`, `-client-secret` | sign-in with Google |
| `context-drop-chief-key` | a model for chiefs of staff of orgs that bring none |
| `context-drop-e2b-key` | chiefs' computers, for orgs that bring no E2B key |

```sh
printf %s "$VALUE" | gcloud secrets create context-drop-e2b-key --project context-drop --data-file=-
```

## Deploying

A release does it (`.github/workflows/deploy.yml`): it builds the image, plans with `-var image=…`, and applies that plan. By hand:

```sh
terraform plan -var image=REGION-docker.pkg.dev/context-drop/context-drop/server:TAG -out plan
terraform apply plan
```

## Chiefs of staff

With `chiefs_service = true` (the default) a second service, `context-drop-chiefs`, runs chiefs of staff and the public one is told `CONTEXT_DROP_CHIEFS=off`. Both share the database and the secrets. The chiefs' service is private and always up. Set `chiefs_service = false` to run chiefs in the public service again.

## Rollback

`terraform apply` with the earlier image tag. The database is not touched by a deploy, and has `deletion_protection`.
