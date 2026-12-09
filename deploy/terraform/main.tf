# Context Drop on Google Cloud: the Cloud Run servers, their Cloud SQL database, the bucket
# drops are kept in, and the image repository. State lives in Cloud SQL (Postgres), so servers come and
# go freely: a deploy starts new ones, and daemons reconnect within seconds.
#
# Secrets are made by hand (`gcloud secrets create`), since their values must not be in Terraform's
# state. Every secret that exists is given to the servers it is for; Slack, Linear, sign-in with GitHub or
# Google, the persistent agents' model and E2B keys, Dari Link, and the persistent agents' worker are on only when their secrets exist.

locals {
  worker_token_secret = "context-drop-agents-worker-token"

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
    token_key = { CONTEXT_DROP_TOKEN_KEY = "context-drop-slack-key" }
    openai    = { OPENAI_API_KEY = "context-drop-openai-key" }
    agents    = { CONTEXT_DROP_AGENTS_KEY = "context-drop-agents-key" }
    e2b       = { CONTEXT_DROP_E2B_KEY = "context-drop-e2b-key" }
    # The secret the server calls the persistent agents' worker with, and the worker takes calls with.
    worker = { CONTEXT_DROP_AGENTS_WORKER_TOKEN = local.worker_token_secret }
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
    google = {
      CONTEXT_DROP_GOOGLE_CLIENT_ID     = "context-drop-google-client-id"
      CONTEXT_DROP_GOOGLE_CLIENT_SECRET = "context-drop-google-client-secret"
    }
    # The server's app at Dari Link, for persistent agents that think with a person's own plans.
    dari_link = {
      CONTEXT_DROP_DARI_LINK_CLIENT_ID     = "context-drop-dari-link-client-id"
      CONTEXT_DROP_DARI_LINK_CLIENT_SECRET = "context-drop-dari-link-client-secret"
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
    CONTEXT_DROP_MODS_DIR    = "/tmp/mods"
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

# Each server holds up to DATABASE_CONNS connections plus one listening for relayed calls, and a deploy runs
# old and new servers at once: 2 servers × (5 + 1), doubled while a deploy runs, is at most 24 connections,
# under db-f1-micro's 25. More servers or connections need a larger database_tier.

locals {
  # The persistent agents' worker is deployed once its image is given and the secret it takes calls with exists.
  worker = var.worker_image != "" && contains(local.existing_secrets, local.worker_token_secret)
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
  secrets           = local.secrets
  env = merge(local.env, {
    CONTEXT_DROP_DATABASE_CONNS = "5"
  }, local.worker ? { CONTEXT_DROP_AGENTS_WORKER = module.worker[0].url } : {})

  depends_on = [google_project_iam_member.server, google_storage_bucket_iam_member.server]
}

# Persistent agents think here: pi-durable, which the server calls for each message and which calls the
# server back for the persistent agent's log and tools. Only the server may call it.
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
