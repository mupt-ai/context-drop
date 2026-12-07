output "public_url" {
  description = "The public service's address on run.app."
  value       = module.public.url
}

output "worker_service" {
  description = "The service that runs the chiefs' worker, when there is one."
  value       = local.worker ? module.worker[0].name : null
}
