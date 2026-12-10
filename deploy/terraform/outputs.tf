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
