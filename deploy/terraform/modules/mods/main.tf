# The mods service on Cloud Run: runs org mods in Deno behind an internal HTTP API, backed by its own
# Postgres database and role on the shared Cloud SQL instance. It has its own service account with no
# access to the org server's secrets, storage bucket, or core database. Only the org server may call it.

resource "google_service_account" "mods" {
  account_id   = var.name
  display_name = "Context Drop mods service"
}

# Needed for Cloud Run's Cloud SQL Auth Proxy mount (/cloudsql); Postgres role privileges restrict this
# service to its own database.
resource "google_project_iam_member" "cloudsql" {
  project = var.project
  role    = "roles/cloudsql.client"
  member  = google_service_account.mods.member
}

resource "google_sql_database" "this" {
  name            = var.database_name
  instance        = var.cloudsql_instance_name
  deletion_policy = "ABANDON"

  lifecycle {
    prevent_destroy = true
  }
}

# Cloud SQL grants built-in Postgres users cloudsqlsuperuser on creation; revoke it after first apply so
# this role cannot reach the core database (see deploy/terraform/README.md).
resource "google_sql_user" "this" {
  name                = var.database_user
  instance            = var.cloudsql_instance_name
  password_wo         = var.database_password
  password_wo_version = var.database_password_version
  deletion_policy     = "ABANDON"

  lifecycle {
    ignore_changes = [password_wo_version]
  }
}

# The mods service reads only its shared secret and its own database DSN — never the org server's secrets.
resource "google_secret_manager_secret_iam_member" "secret" {
  secret_id = var.secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = google_service_account.mods.member
}

resource "google_secret_manager_secret_iam_member" "db" {
  secret_id = var.db_secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = google_service_account.mods.member
}

resource "google_cloud_run_v2_service" "this" {
  name     = var.name
  location = var.location
  ingress  = "INGRESS_TRAFFIC_ALL"

  # How many instances is the template's to say (below). Cloud Run reports this block with zeros all the
  # same, so it is written out: left unsaid, every plan would show it as a change.
  scaling {
    min_instance_count    = 0
    manual_instance_count = 0
  }

  template {
    service_account                  = google_service_account.mods.email
    timeout                          = var.timeout
    max_instance_request_concurrency = var.concurrency

    scaling {
      min_instance_count = var.min_instances
      max_instance_count = var.max_instances
    }

    volumes {
      name = "cloudsql"
      cloud_sql_instance {
        instances = [var.cloudsql_connection_name]
      }
    }

    containers {
      image = var.image

      # Cloud Run injects PORT=8081 from container_port; context-drop-mods listens on $PORT.
      ports {
        container_port = 8081
      }

      resources {
        limits = {
          cpu    = var.cpu
          memory = var.memory
        }
        cpu_idle          = true
        startup_cpu_boost = true
      }

      volume_mounts {
        name       = "cloudsql"
        mount_path = "/cloudsql"
      }

      env {
        name  = "CONTEXT_DROP_DENO"
        value = "/usr/local/bin/deno"
      }

      env {
        name  = "CONTEXT_DROP_DATABASE_CONNS"
        value = tostring(var.database_conns)
      }

      env {
        name = "CONTEXT_DROP_MODS_SECRET"
        value_source {
          secret_key_ref {
            secret  = var.secret_id
            version = "latest"
          }
        }
      }

      env {
        name = "CONTEXT_DROP_MODS_DB"
        value_source {
          secret_key_ref {
            secret  = var.db_secret_id
            version = "latest"
          }
        }
      }
    }
  }

  depends_on = [
    google_project_iam_member.cloudsql,
    google_secret_manager_secret_iam_member.secret,
    google_secret_manager_secret_iam_member.db,
    google_sql_database.this,
    google_sql_user.this,
  ]

  lifecycle {
    ignore_changes = [client, client_version]
  }
}

# Only the org server may call it.
resource "google_cloud_run_v2_service_iam_member" "server" {
  project  = google_cloud_run_v2_service.this.project
  location = google_cloud_run_v2_service.this.location
  name     = google_cloud_run_v2_service.this.name
  role     = "roles/run.invoker"
  member   = var.caller
}
