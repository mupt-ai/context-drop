output "url" {
  description = "The service's address on run.app."
  value       = google_cloud_run_v2_service.this.uri
}

output "name" {
  description = "The service's name."
  value       = google_cloud_run_v2_service.this.name
}

output "connection_name" {
  description = "Its Cloud SQL instance's connection name, for the DSN in its database secret."
  value       = google_sql_database_instance.this.connection_name
}
