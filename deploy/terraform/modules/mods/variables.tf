variable "project" {
  description = "The Google Cloud project the mods service and Cloud SQL instance are in."
  type        = string
}

variable "name" {
  description = "The Cloud Run service's name, and its service account's."
  type        = string
}

variable "location" {
  description = "The Cloud Run region."
  type        = string
}

variable "image" {
  description = "The mods service container image."
  type        = string
}

variable "secret_id" {
  description = "The Secret Manager secret holding CONTEXT_DROP_MODS_SECRET."
  type        = string
}

variable "db_secret_id" {
  description = "The Secret Manager secret holding CONTEXT_DROP_MODS_DB (Postgres DSN for the mods database and role)."
  type        = string
}

variable "cloudsql_instance_name" {
  description = "The name of the Cloud SQL instance where the mods database and role live."
  type        = string
}

variable "cloudsql_connection_name" {
  description = "The Cloud SQL connection name mounted at /cloudsql."
  type        = string
}

variable "database_name" {
  description = "The Postgres database created on the Cloud SQL instance for mods."
  type        = string
  default     = "mods"
}

variable "database_user" {
  description = "The Postgres role created on the Cloud SQL instance for mods."
  type        = string
  default     = "mods"
}

variable "database_password" {
  description = "Write-only password for the mods Postgres role. Set together with database_password_version on first apply; never stored in state."
  type        = string
  default     = null
  sensitive   = true
  ephemeral   = true
}

variable "database_password_version" {
  description = "Non-null version integer paired with database_password on first apply (leave unset on routine deploys so CI plans produce no diff)."
  type        = number
  default     = null
}

variable "database_conns" {
  description = "Maximum open Postgres connections per mods instance."
  type        = number
  default     = 2
}

variable "caller" {
  description = "The member allowed to invoke the mods service, such as serviceAccount:EMAIL."
  type        = string
}

variable "min_instances" {
  description = "How many mods instances stay up with nothing to do."
  type        = number
  default     = 0
}

variable "max_instances" {
  description = "The most mods instances it runs."
  type        = number
}

variable "concurrency" {
  description = "How many mod calls one instance runs at once."
  type        = number
  default     = 4
}

variable "cpu" {
  description = "The vCPU limit of each mods instance."
  type        = string
  default     = "2"
}

variable "memory" {
  description = "The memory of each mods instance, sized for concurrent 256 MB-heap Deno processes plus Go and tmpfs headroom."
  type        = string
  default     = "2Gi"
}

variable "timeout" {
  description = "Cloud Run request timeout, set above the 15-minute mod execution limit."
  type        = string
  default     = "1200s"
}
