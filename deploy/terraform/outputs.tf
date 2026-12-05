output "public_url" {
  description = "The public service's address on run.app."
  value       = module.public.url
}

output "chiefs_service" {
  description = "The service that runs chiefs of staff, when there is one."
  value       = var.chiefs_service ? module.chiefs[0].name : null
}
