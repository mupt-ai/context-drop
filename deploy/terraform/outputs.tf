output "public_url" {
  description = "The public service's address on run.app."
  value       = module.public.url
}

output "worker_service" {
  description = "The service that runs the persistent agents' worker, when there is one."
  value       = local.worker ? module.worker[0].name : null
}

output "mods_service" {
  description = "The service that runs mods, when there is one."
  value       = local.mods ? module.mods[0].name : null
}

output "mods_url" {
  description = "The mods service's address on run.app, when there is one."
  value       = local.mods ? module.mods[0].url : null
}

output "billing_url" {
  description = "The billing service's address on run.app, when there is one."
  value       = local.billing ? module.billing[0].url : null
}

output "billing_database" {
  description = "Billing's Cloud SQL connection name, for the DSN in context-drop-billing-db, when there is one."
  value       = local.billing ? module.billing[0].connection_name : null
}
