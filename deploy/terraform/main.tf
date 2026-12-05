# Context Drop on Google Cloud: contextdrop.dev's Cloud Run servers, their Cloud SQL database, the bucket
# drops are kept in, and the image repository. State lives in Cloud SQL (Postgres), so servers come and
# go freely: a deploy starts new ones, and daemons reconnect within seconds.
#
# Secrets are made by hand (`gcloud secrets create`), since their values must not be in Terraform's
# state. Every secret that exists is given to the servers it is for; Slack, Linear, sign-in with GitHub or
# Google, and the chiefs' model and E2B keys are on only when their secrets exist.

locals {
  # The environment variable each secret fills. The first two are required.
  secret_env = {
    CONTEXT_DROP_DATABASE_URL          = "context-drop-database-url"
    CONTEXT_DROP_ADMIN_TOKEN           = "context-drop-admin-token"
    CONTEXT_DROP_TOKEN_KEY             = "context-drop-slack-key"
    OPENAI_API_KEY                     = "context-drop-openai-key"
    CONTEXT_DROP_SLACK_CLIENT_ID       = "context-drop-slack-client-id"
    CONTEXT_DROP_SLACK_CLIENT_SECRET   = "context-drop-slack-client-secret"
    CONTEXT_DROP_SLACK_SIGNING_SECRET  = "context-drop-slack-signing-secret"
    CONTEXT_DROP_LINEAR_CLIENT_ID      = "context-drop-linear-client-id"
    CONTEXT_DROP_LINEAR_CLIENT_SECRET  = "context-drop-linear-client-secret"
    CONTEXT_DROP_LINEAR_WEBHOOK_SECRET = "context-drop-linear-webhook-secret"
    CONTEXT_DROP_CHIEF_KEY             = "context-drop-chief-key"
    CONTEXT_DROP_E2B_KEY               = "context-drop-e2b-key"
    CONTEXT_DROP_GITHUB_CLIENT_ID      = "context-drop-github-client-id"
    CONTEXT_DROP_GITHUB_CLIENT_SECRET  = "context-drop-github-client-secret"
    CONTEXT_DROP_GOOGLE_CLIENT_ID      = "context-drop-google-client-id"
    CONTEXT_DROP_GOOGLE_CLIENT_SECRET  = "context-drop-google-client-secret"
  }
  required_secrets = ["CONTEXT_DROP_DATABASE_URL", "CONTEXT_DROP_ADMIN_TOKEN"]

  existing_secrets = toset([for s in data.google_secret_manager_secrets.all.secrets : s.secret_id])
  secrets = {
    for env, id in local.secret_env : env => id
    if contains(local.required_secrets, env) || contains(local.existing_secrets, id)
  }

  env = {
    CONTEXT_DROP_ADDR        = ":8080"
    CONTEXT_DROP_BASE_URL    = "https://contextdrop.dev"
    CONTEXT_DROP_CONSOLE_URL = "https://console.contextdrop.dev" # the dashboard; contextdrop.dev serves the home page and the API
    CONTEXT_DROP_STORAGE     = "gcs"
    CONTEXT_DROP_GCS_BUCKET  = var.bucket
    CONTEXT_DROP_DEFAULT_TTL = "24h"
    CONTEXT_DROP_MAX_TTL     = "168h"
    CONTEXT_DROP_MAX_BYTES   = "26214400"
    CONTEXT_DROP_PROXY_HOPS  = "1" # Google's front end appends one hop
    CONTEXT_DROP_DATA_DIR    = "/tmp/data"
    CONTEXT_DROP_MODS_DIR    = "/tmp/mods"
  }
}

data "google_secret_manager_secrets" "all" {
  project    = var.project
  depends_on = [google_project_service.apis]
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
  display_name = "Context Drop server"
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

    backup_configuration {
      enabled                        = true
      point_in_time_recovery_enabled = true
    }
  }

  depends_on = [google_project_service.apis]
}

resource "google_storage_bucket" "drops" {
  name                        = var.bucket
  location                    = var.bucket_location
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"

  depends_on = [google_project_service.apis]
}

resource "google_artifact_registry_repository" "images" {
  repository_id = "context-drop"
  location      = var.region
  format        = "DOCKER"

  depends_on = [google_project_service.apis]
}

# ── the servers ────────────────────────────────────────────────────────────

# Each server holds up to DATABASE_CONNS connections plus one listening for relayed calls, and a deploy runs
# old and new servers at once. The public service at 2 servers × (4 + 1) and the chiefs' at 1 × (3 + 1),
# each doubled while a deploy runs, is at most 28 connections, over db-f1-micro's 25 only if both
# services are at their ceilings through a deploy. A larger database_tier lifts it.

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
    CONTEXT_DROP_DATABASE_CONNS = "4"
    # With a server of their own, chiefs of staff are not run here.
    CONTEXT_DROP_CHIEFS = var.chiefs_service ? "off" : "on"
  })

  depends_on = [google_project_iam_member.server, google_storage_bucket_iam_member.server]
}

# Chiefs of staff run here: private, since only its own chiefs call it, with a server always up because a
# chief is on the org's network only while a server hosts it.
module "chiefs" {
  count  = var.chiefs_service ? 1 : 0
  source = "./modules/server"

  name              = var.chiefs_service_name
  location          = var.region
  image             = var.image
  service_account   = google_service_account.server.email
  cloudsql_instance = google_sql_database_instance.main.connection_name
  public            = false
  max_instances     = 1
  secrets           = local.secrets
  env = merge(local.env, {
    CONTEXT_DROP_DATABASE_CONNS = "3"
    CONTEXT_DROP_CHIEFS         = "on"
  })

  depends_on = [google_project_iam_member.server, google_storage_bucket_iam_member.server]
}
