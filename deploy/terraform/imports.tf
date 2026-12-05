# What contextdrop.dev already runs on, taken over by Terraform. The first plan shows what differs from
# the real thing, which is to be read before it is applied; once applied, these blocks do nothing and
# may be deleted.

import {
  to = google_service_account.server
  id = "projects/${var.project}/serviceAccounts/context-drop-server@${var.project}.iam.gserviceaccount.com"
}

import {
  to = google_sql_database_instance.main
  id = "projects/${var.project}/instances/context-drop"
}

import {
  to = google_storage_bucket.drops
  id = "${var.project}/${var.bucket}"
}

import {
  to = google_artifact_registry_repository.images
  id = "projects/${var.project}/locations/${var.region}/repositories/context-drop"
}

import {
  to = module.public.google_cloud_run_v2_service.this
  id = "projects/${var.project}/locations/${var.region}/services/${var.service_name}"
}
