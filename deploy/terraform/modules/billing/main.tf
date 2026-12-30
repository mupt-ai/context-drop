# The billing service (services/billing/) on Cloud Run: Stripe Checkout and the customer portal for orgs' owners,
# Stripe's webhook, and entitlements and usage for the org server. It keeps its records in a Cloud SQL
# instance of its own and runs as an identity of its own, which reads only billing's secrets.
#
# It is public: owners' browsers call it from the console, and Stripe delivers its webhook here. Each route
# checks its caller itself (an owner assertion, Stripe's signature, or the secret it shares with the org
# server).

resource "google_service_account" "billing" {
  account_id   = var.name
  display_name = "Context Drop billing service"
}

resource "google_project_iam_member" "cloudsql" {
  project = var.project
  role    = "roles/cloudsql.client"
  member  = google_service_account.billing.member
}

resource "google_sql_database_instance" "this" {
  name                = var.name
  region              = var.location
  database_version    = var.database_version
  deletion_protection = true

  settings {
    # Postgres 16 and later default to Enterprise Plus, which has no shared-core tiers such as db-f1-micro.
    edition                     = "ENTERPRISE"
    tier                        = var.database_tier
    deletion_protection_enabled = true

    backup_configuration {
      enabled                        = true
      point_in_time_recovery_enabled = true
    }
  }

  lifecycle {
    prevent_destroy = true
  }
}

resource "google_sql_database" "this" {
  name            = "billing"
  instance        = google_sql_database_instance.this.name
  deletion_policy = "ABANDON"

  lifecycle {
    prevent_destroy = true
  }
}

# Its password is given once, write-only, and never kept in Terraform's state (see the README).
resource "google_sql_user" "this" {
  name                = "billing"
  instance            = google_sql_database_instance.this.name
  password_wo         = var.database_password
  password_wo_version = var.database_password_version
  deletion_policy     = "ABANDON"

  lifecycle {
    ignore_changes = [password_wo_version]
  }
}

resource "google_secret_manager_secret_iam_member" "secrets" {
  for_each = toset(values(var.secrets))

  secret_id = each.key
  role      = "roles/secretmanager.secretAccessor"
  member    = google_service_account.billing.member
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
    service_account                  = google_service_account.billing.email
    timeout                          = "60s"
    max_instance_request_concurrency = 80

    # One stays up: every minute it sends usage to Stripe's meter and ends deleted orgs' subscriptions,
    # and every hour it reads again the subscriptions Stripe's webhook may have missed.
    scaling {
      min_instance_count = 1
      max_instance_count = var.max_instances
    }

    volumes {
      name = "cloudsql"
      cloud_sql_instance {
        instances = [google_sql_database_instance.this.connection_name]
      }
    }

    containers {
      image = var.image

      ports {
        container_port = 8080
      }

      resources {
        limits = {
          cpu    = "1"
          memory = "512Mi"
        }
        # CPU stays allocated between requests, for the work it does every minute.
        cpu_idle          = false
        startup_cpu_boost = true
      }

      volume_mounts {
        name       = "cloudsql"
        mount_path = "/cloudsql"
      }

      dynamic "env" {
        for_each = var.env
        content {
          name  = env.key
          value = env.value
        }
      }

      dynamic "env" {
        for_each = var.secrets
        content {
          name = env.key
          value_source {
            secret_key_ref {
              secret  = env.value
              version = "latest"
            }
          }
        }
      }
    }
  }

  depends_on = [
    google_project_iam_member.cloudsql,
    google_secret_manager_secret_iam_member.secrets,
    google_sql_database.this,
    google_sql_user.this,
  ]

  lifecycle {
    ignore_changes = [client, client_version]
  }
}

resource "google_cloud_run_v2_service_iam_member" "public" {
  project  = google_cloud_run_v2_service.this.project
  location = google_cloud_run_v2_service.this.location
  name     = google_cloud_run_v2_service.this.name
  role     = "roles/run.invoker"
  member   = "allUsers"
}
