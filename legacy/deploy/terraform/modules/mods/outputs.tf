output "url" {
  description = "The mods service's address on run.app."
  value       = google_cloud_run_v2_service.this.uri
}

output "name" {
  description = "The service's name."
  value       = google_cloud_run_v2_service.this.name
}

output "service_account" {
  description = "The email of the service account the mods service runs as."
  value       = google_service_account.mods.email
}

output "database_name" {
  description = "The Postgres database name on the Cloud SQL instance."
  value       = google_sql_database.this.name
}

output "database_user" {
  description = "The Postgres role name on the Cloud SQL instance."
  value       = google_sql_user.this.name
}
