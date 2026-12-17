# Context Drop on Google Cloud: the Cloud Run servers, their Cloud SQL database, the bucket
# drops are kept in, and the image repository. State lives in Cloud SQL (Postgres), so servers come and
# go freely: a deploy starts new ones, and daemons reconnect within seconds.
#
# Secrets are made by hand (`gcloud secrets create`), since their values must not be in Terraform's
# state. Every secret that exists is given to the servers it is for; Slack, Linear, sign-in with GitHub or
# Google, the hires' model and E2B keys, Dari Link, the hires' worker, the mods
# service, the billing service, and PostHog and Sentry are on only when their secrets exist.

locals {
  token_key_secret    = "context-drop-slack-key"
  worker_token_secret = "context-drop-agents-worker-token"
  mods_secret         = "context-drop-mods-secret"
  mods_db_secret      = "context-drop-mods-db"

  # The billing service's secrets: the variable each fills to the secret's ID. The first is the one it
  # shares with the org server, which has it as CONTEXT_DROP_BILLING_TOKEN.
  billing_token_secret = "context-drop-billing-token"
  billing_secrets = {
    BILLING_SERVICE_TOKEN         = local.billing_token_secret
    BILLING_DATABASE_URL          = "context-drop-billing-db"
    BILLING_STRIPE_SECRET_KEY     = "context-drop-billing-stripe-key"
    BILLING_STRIPE_WEBHOOK_SECRET = "context-drop-billing-stripe-webhook-secret"
  }

  # The secrets that are always given: the database and the admin token. Each is a variable's name to a
  # secret's ID.
  required_secrets = {
    CONTEXT_DROP_DATABASE_URL = "context-drop-database-url"
    CONTEXT_DROP_ADMIN_TOKEN  = "context-drop-admin-token"
  }

  # Optional secrets, in groups: a group is given when every secret in it exists, since the server
  # refuses to start with half of an integration's settings. A secret that does not exist leaves its
  # feature off.
  secret_groups = {
    token_key = { CONTEXT_DROP_TOKEN_KEY = local.token_key_secret }
    openai    = { OPENAI_API_KEY = "context-drop-openai-key" }
    agents    = { CONTEXT_DROP_AGENTS_KEY = "context-drop-agents-key" }
    e2b       = { CONTEXT_DROP_E2B_KEY = "context-drop-e2b-key" }
    # The secret the server calls the hires' worker with, and the worker takes calls with.
    worker = { CONTEXT_DROP_AGENTS_WORKER_TOKEN = local.worker_token_secret }
    # The secret the server calls the mods service with, and the mods service takes calls with.
    mods = { CONTEXT_DROP_MODS_SECRET = local.mods_secret }
    slack = {
      CONTEXT_DROP_SLACK_CLIENT_ID      = "context-drop-slack-client-id"
      CONTEXT_DROP_SLACK_CLIENT_SECRET  = "context-drop-slack-client-secret"
      CONTEXT_DROP_SLACK_SIGNING_SECRET = "context-drop-slack-signing-secret"
    }
    linear = {
      CONTEXT_DROP_LINEAR_CLIENT_ID      = "context-drop-linear-client-id"
      CONTEXT_DROP_LINEAR_CLIENT_SECRET  = "context-drop-linear-client-secret"
      CONTEXT_DROP_LINEAR_WEBHOOK_SECRET = "context-drop-linear-webhook-secret"
    }
    github = {
      CONTEXT_DROP_GITHUB_CLIENT_ID     = "context-drop-github-client-id"
      CONTEXT_DROP_GITHUB_CLIENT_SECRET = "context-drop-github-client-secret"
    }
    # Repository installations are independent of dashboard sign-in above.
    github_app = {
      CONTEXT_DROP_TOKEN_KEY                = local.token_key_secret
      CONTEXT_DROP_GITHUB_APP_SLUG          = "context-drop-github-app-slug"
      CONTEXT_DROP_GITHUB_APP_CLIENT_ID     = "context-drop-github-app-client-id"
      CONTEXT_DROP_GITHUB_APP_CLIENT_SECRET = "context-drop-github-app-client-secret"
      CONTEXT_DROP_GITHUB_APP_PRIVATE_KEY   = "context-drop-github-app-private-key"
    }
    google = {
      CONTEXT_DROP_GOOGLE_CLIENT_ID     = "context-drop-google-client-id"
      CONTEXT_DROP_GOOGLE_CLIENT_SECRET = "context-drop-google-client-secret"
    }
    # Product analytics for the console and the activity log, and error reports from the server and the
    # console. Unset, the server sends neither.
    posthog = { CONTEXT_DROP_POSTHOG_KEY = "context-drop-posthog-key" }
    sentry  = { CONTEXT_DROP_SENTRY_DSN = "context-drop-sentry-dsn" }
    # The server's app at Dari Link, for hires that think with a person's own plans.
    dari_link = {
      CONTEXT_DROP_DARI_LINK_CLIENT_ID     = "context-drop-dari-link-client-id"
      CONTEXT_DROP_DARI_LINK_CLIENT_SECRET = "context-drop-dari-link-client-secret"
    }
    # A gateway the operator runs to keep people's subscriptions in place of Dari, and the server's app
    # there. With all three, every new subscription connects at that gateway.
    subscription_gateway = {
      CONTEXT_DROP_SUBSCRIPTION_GATEWAY       = "context-drop-subscription-gateway"
      CONTEXT_DROP_SUBSCRIPTION_CLIENT_ID     = "context-drop-subscription-client-id"
      CONTEXT_DROP_SUBSCRIPTION_CLIENT_SECRET = "context-drop-subscription-client-secret"
    }
  }

  existing_secrets = toset([for s in data.google_secret_manager_secrets.all.secrets : s.secret_id])
  secrets = merge(
    local.required_secrets,
    [for group in values(local.secret_groups) : group if alltrue([for id in values(group) : contains(local.existing_secrets, id)])]...
  )

  env = merge({
    CONTEXT_DROP_ADDR        = ":8080"
    CONTEXT_DROP_BASE_URL    = var.base_url
    CONTEXT_DROP_STORAGE     = "gcs"
    CONTEXT_DROP_GCS_BUCKET  = var.bucket
    CONTEXT_DROP_DEFAULT_TTL = "24h"
    CONTEXT_DROP_MAX_TTL     = "168h"
    CONTEXT_DROP_MAX_BYTES   = "26214400"
    CONTEXT_DROP_PROXY_HOPS  = "1" # Google's front end appends one hop
    CONTEXT_DROP_DATA_DIR    = "/tmp/data"
  }, var.console_url != "" ? { CONTEXT_DROP_CONSOLE_URL = var.console_url } : {})
}

# Read at plan time, since what exists decides what is made (the worker, and each server's settings). It
# must not wait on anything Terraform has yet to make, or the plan cannot count the worker. A new project
# has the Secret Manager API turned on by hand before its first plan (see the README).
data "google_secret_manager_secrets" "all" {
  project = var.project
}

# ── APIs ───────────────────────────────────────────────────────────────────

resource "google_project_service" "apis" {
  for_each = toset(["run.googleapis.com", "sqladmin.googleapis.com", "secretmanager.googleapis.com", "artifactregistry.googleapis.com", "storage.googleapis.com"])

  service            = each.key
  disable_on_destroy = false
}

# ── the servers' identity ──────────────────────────────────────────────────

resource "google_service_account" "server" {
  account_id   = "context-drop-server"
  display_name = "context-drop server"
}

resource "google_project_iam_member" "server" {
  for_each = toset(["roles/cloudsql.client", "roles/secretmanager.secretAccessor"])

  project = var.project
  role    = each.key
  member  = google_service_account.server.member
}

resource "google_storage_bucket_iam_member" "server" {
  bucket = google_storage_bucket.drops.name
  role   = "roles/storage.objectAdmin"
  member = google_service_account.server.member
}

# ── data ───────────────────────────────────────────────────────────────────

resource "google_sql_database_instance" "main" {
  name                = "context-drop"
  region              = var.region
  database_version    = var.database_version
  deletion_protection = true

  settings {
    tier = var.database_tier
    # Google's own guard against deleting the instance, beside Terraform's two.
    deletion_protection_enabled = true
    enable_dataplex_integration = true

    backup_configuration {
      enabled                        = true
      point_in_time_recovery_enabled = true
    }
  }

  lifecycle {
    prevent_destroy = true

    precondition {
      condition     = local.peak_database_connections <= var.database_max_connections
      error_message = "Peak Cloud SQL connections during a deploy (${local.peak_database_connections}) exceed database_max_connections (${var.database_max_connections}) for tier ${var.database_tier}. Lower max_instances, database_conns, mods_max_instances, or mods_database_conns, or raise database_tier and database_max_connections."
    }
  }

  depends_on = [google_project_service.apis]
}

resource "google_storage_bucket" "drops" {
  name                        = var.bucket
  location                    = var.bucket_location
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"

  # Drops are deleted a day after the longest they may live (CONTEXT_DROP_MAX_TTL, 7 days): the server does
  # not delete them itself. Only drops: the console's photos are in the same bucket and are kept.
  lifecycle_rule {
    action {
      type = "Delete"
    }
    condition {
      age            = 8
      matches_prefix = ["drops/"]
    }
  }

  lifecycle {
    prevent_destroy = true
  }

  depends_on = [google_project_service.apis]
}

resource "google_artifact_registry_repository" "images" {
  repository_id = "context-drop"
  location      = var.region
  format        = "DOCKER"
  description   = "context-drop images"

  depends_on = [google_project_service.apis]
}

# ── the servers ────────────────────────────────────────────────────────────

# Connection budget:
# - Each org server holds up to database_conns pooled connections plus 1 LISTEN connection for relayed calls.
# - Each mods instance holds up to mods_database_conns pooled connections (no LISTEN).
# - A deploy can keep old and new Cloud Run revisions up at once, doubling each service's peak.
# With defaults (max_instances = 2, database_conns = 3, mods_max_instances = 2, mods_database_conns = 1):
#   org servers: 2 × (3 + 1) = 8 steady state, 16 during a deploy
#   mods:        2 × 1       = 2 steady state,  4 during a deploy
#   total peak:  20 <= 22 (db-f1-micro's 25 max_connections minus 3 superuser_reserved_connections).
# Raising instance counts or pools above database_max_connections fails the precondition on
# google_sql_database_instance.main; upgrade database_tier and raise database_max_connections together.

locals {
  # The hires' worker is deployed once its image is given and the secret it takes calls with exists.
  worker = var.worker_image != "" && contains(local.existing_secrets, local.worker_token_secret)
  # The mods service is deployed once its image is given and both its shared secret and its DB DSN secret exist.
  mods = var.mods_image != "" && contains(local.existing_secrets, local.mods_secret) && contains(local.existing_secrets, local.mods_db_secret)
  # The billing service is deployed once its image and the prices it sells are given and all its secrets
  # exist. With it, the server runs hires' computers on its own E2B account only for orgs on a
  # plan; without it, for every org (or for none, without context-drop-e2b-key).
  billing     = var.billing_image != "" && var.billing_stripe_prices != "" && alltrue([for id in values(local.billing_secrets) : contains(local.existing_secrets, id)])
  billing_url = var.billing_url != "" ? var.billing_url : (local.billing ? module.billing[0].url : "")

  peak_database_connections = (
    2 * var.max_instances * (var.database_conns + 1)
    + (local.mods ? 2 * var.mods_max_instances * var.mods_database_conns : 0)
  )
}

module "public" {
  source = "./modules/server"

  name              = var.service_name
  location          = var.region
  image             = var.image
  service_account   = google_service_account.server.email
  cloudsql_instance = google_sql_database_instance.main.connection_name
  public            = true
  max_instances     = var.max_instances
  secrets           = merge(local.secrets, local.billing ? { CONTEXT_DROP_BILLING_TOKEN = local.billing_token_secret } : {})
  env = merge(
    local.env,
    { CONTEXT_DROP_DATABASE_CONNS = tostring(var.database_conns) },
    local.worker ? { CONTEXT_DROP_AGENTS_WORKER = module.worker[0].url } : {},
    local.mods ? { CONTEXT_DROP_MODS_URL = module.mods[0].url } : {},
    local.billing ? { CONTEXT_DROP_BILLING_URL = local.billing_url } : {},
  )

  depends_on = [google_project_iam_member.server, google_storage_bucket_iam_member.server]
}

# Hires think here: pi-durable, which the server calls for each message and which calls the
# server back for the hire's log and tools. Only the server may call it.
module "worker" {
  count  = local.worker ? 1 : 0
  source = "./modules/worker"

  name          = var.worker_service_name
  location      = var.region
  image         = var.worker_image
  token_secret  = local.worker_token_secret
  caller        = google_service_account.server.member
  min_instances = var.worker_min_instances
  max_instances = var.worker_max_instances

  depends_on = [google_project_service.apis]
}

# Mods run here in Deno, isolated from the org server's secrets and core database. Only the server may call it.
module "mods" {
  count  = local.mods ? 1 : 0
  source = "./modules/mods"

  project                   = var.project
  name                      = var.mods_service_name
  location                  = var.region
  image                     = var.mods_image
  secret_id                 = local.mods_secret
  db_secret_id              = local.mods_db_secret
  cloudsql_instance_name    = google_sql_database_instance.main.name
  cloudsql_connection_name  = google_sql_database_instance.main.connection_name
  database_name             = var.mods_database_name
  database_user             = var.mods_database_user
  database_password         = var.mods_database_password
  database_password_version = var.mods_database_password_version
  database_conns            = var.mods_database_conns
  caller                    = google_service_account.server.member
  min_instances             = var.mods_min_instances
  max_instances             = var.mods_max_instances
  concurrency               = var.mods_concurrency
  memory                    = var.mods_memory

  depends_on = [google_project_service.apis]
}

# Billing for hires' computers on the server's E2B account, through Stripe. Its own service,
# identity and database: it reads none of the org server's secrets or data, and asks the org server, with
# the secret the two share, whether an org is still there.
module "billing" {
  count  = local.billing ? 1 : 0
  source = "./modules/billing"

  project                   = var.project
  name                      = var.billing_service_name
  location                  = var.region
  image                     = var.billing_image
  secrets                   = local.billing_secrets
  max_instances             = var.billing_max_instances
  database_tier             = var.billing_database_tier
  database_version          = var.database_version
  database_password         = var.billing_database_password
  database_password_version = var.billing_database_password_version
  env = merge({
    BILLING_CONSOLE_URL        = var.console_url != "" ? var.console_url : var.base_url
    BILLING_CONTEXT_DROP_URL   = var.base_url
    BILLING_STRIPE_PRICES      = var.billing_stripe_prices
    BILLING_STRIPE_METER_EVENT = var.billing_stripe_meter_event
    BILLING_DATABASE_CONNS     = "4"
  }, var.billing_automatic_tax ? { BILLING_STRIPE_AUTOMATIC_TAX = "true" } : {})

  depends_on = [google_project_service.apis]
}
