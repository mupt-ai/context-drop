# The persistent agents' worker on Cloud Run: pi-durable behind a small HTTP API (agents-worker). It keeps nothing a
# persistent agent needs, so it scales on its own and may stop at any time. Only the server calls it, as its service
# account.

resource "google_service_account" "worker" {
  account_id   = var.name
  display_name = "Context Drop persistent agents' worker"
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
    service_account                  = google_service_account.worker.email
    timeout                          = "3600s"
    max_instance_request_concurrency = var.concurrency

    scaling {
      min_instance_count = var.min_instances
      max_instance_count = var.max_instances
    }

    containers {
      image = var.image

      ports {
        container_port = 8080
      }

      resources {
        limits = {
          cpu    = "1"
          memory = var.memory
        }
      }

      env {
        name = "AGENTS_WORKER_TOKEN"
        value_source {
          secret_key_ref {
            secret  = var.token_secret
            version = "latest"
          }
        }
      }
    }
  }

  lifecycle {
    ignore_changes = [client, client_version]
  }
}

# The worker's own identity reads the secret it takes calls with.
resource "google_secret_manager_secret_iam_member" "token" {
  secret_id = var.token_secret
  role      = "roles/secretmanager.secretAccessor"
  member    = google_service_account.worker.member
}

# Only the server may call it.
resource "google_cloud_run_v2_service_iam_member" "server" {
  project  = google_cloud_run_v2_service.this.project
  location = google_cloud_run_v2_service.this.location
  name     = google_cloud_run_v2_service.this.name
  role     = "roles/run.invoker"
  member   = var.caller
}
