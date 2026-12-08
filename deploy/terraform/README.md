# Terraform

Everything contextdrop.dev runs on in Google Cloud, except what holds secrets or points a domain:

- the public Cloud Run service (web, Slack, daemons), and the persistent agents' worker, a Cloud Run service of its own that runs persistent agents on pi-durable
- the Cloud SQL (Postgres) instance, the drops bucket, the image repository, and the servers' service account

Not here: the secrets' values (`gcloud secrets versions add`), DNS and the domain mappings, and the GitHub deploy identity.

## First time

```sh
gcloud storage buckets create gs://NAME-tfstate --project context-drop --location us-central1 --uniform-bucket-level-access
gcloud storage buckets update gs://NAME-tfstate --versioning
gh variable set TF_STATE_BUCKET --body NAME-tfstate   # a release plans against this state
cd deploy/terraform
terraform init -backend-config="bucket=NAME-tfstate"
terraform plan -var image=IMAGE -var worker_image=WORKER_IMAGE -out plan
```

`imports.tf` takes over what already exists, and the settings here are the ones contextdrop.dev has: Postgres 17, Google's deletion protection on the database, and the bucket's rule that deletes drops after 8 days. So the first plan imports the database, the bucket, the image repository, the servers' service account and the public service without changing them, except that the public service is told of the worker. What it adds is the worker and the permissions written here. Read it before applying: anything else it wants to change is a difference between this and the real thing, to be settled here first. The database and the bucket cannot be destroyed by Terraform (`prevent_destroy`), and a release applies only a plan that changes the two services, so a plan that wants more is applied by hand.

A new project needs the Secret Manager API on before its first plan, which reads the secrets that exist: `gcloud services enable secretmanager.googleapis.com`.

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
| `context-drop-google-client-id`, `-client-secret` | sign-in with Google |
| `context-drop-agents-worker-token` | persistent agents: the secret the server and the worker call each other with. Any long random string; with it, and the worker image, the worker is deployed |
| `context-drop-agents-key` | a model for persistent agents of orgs that bring none |
| `context-drop-e2b-key` | persistent agents' computers, for orgs that bring no E2B key |

```sh
printf %s "$VALUE" | gcloud secrets create context-drop-e2b-key --project context-drop --data-file=-
```

## Deploying

A release does it (`.github/workflows/deploy.yml`): it builds both images, plans with `-var image=… -var worker_image=…`, and applies that plan. By hand:

```sh
terraform plan -var image=REGION-docker.pkg.dev/context-drop/context-drop/server:TAG \
  -var worker_image=REGION-docker.pkg.dev/context-drop/context-drop/agents-worker:TAG -out plan
terraform apply plan
```

## Persistent agents

With `worker_image` given and the secret `context-drop-agents-worker-token` made, a second service, `context-drop-agents-worker`, runs pi-durable for the persistent agents, and the public server is told its address. The worker has an identity of its own with no access to the database or the bucket; only the public server's service account may call it. It keeps nothing a persistent agent needs, so `worker_min_instances` and `worker_max_instances` set only how fast it answers and how much it can take at once. None stay up by default: the first message after a quiet spell waits a few seconds for one to start. Without the image or the secret, persistent agents are off.

## Rollback

`terraform apply` with the earlier image tag. The database is not touched by a deploy, and has `deletion_protection`.
