# One Context Drop server on Cloud Run. The public service and the one that runs persistent agents are
# the same image and the same database; they differ in their environment and in who may call them.

resource "google_cloud_run_v2_service" "this" {
  name     = var.name
  location = var.location
  ingress  = var.public ? "INGRESS_TRAFFIC_ALL" : "INGRESS_TRAFFIC_INTERNAL_ONLY"

  # How many instances is the template's to say (below). Cloud Run reports this block with zeros all the
  # same, so it is written out: left unsaid, every plan would show it as a change.
  scaling {
    min_instance_count    = 0
    manual_instance_count = 0
  }

  template {
    service_account                  = var.service_account
    timeout                          = "3600s"
    session_affinity                 = true
    max_instance_request_concurrency = 1000

    scaling {
      min_instance_count = var.min_instances
      max_instance_count = var.max_instances
    }

    volumes {
      name = "cloudsql"
      cloud_sql_instance {
        instances = [var.cloudsql_instance]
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
          memory = var.memory
        }
        # CPU stays allocated between requests: the server holds daemons' connections open and runs
        # work in the background.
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

  lifecycle {
    # Cloud Run adds these itself.
    ignore_changes = [client, client_version]
  }
}

resource "google_cloud_run_v2_service_iam_member" "public" {
  count = var.public ? 1 : 0

  project  = google_cloud_run_v2_service.this.project
  location = google_cloud_run_v2_service.this.location
  name     = google_cloud_run_v2_service.this.name
  role     = "roles/run.invoker"
  member   = "allUsers"
}
