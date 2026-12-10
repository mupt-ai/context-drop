variable "project" {
  description = "The Google Cloud project everything is in."
  type        = string
}

variable "region" {
  description = "The region of the servers, the database, and the image repository."
  type        = string
  default     = "us-central1"
}

variable "image" {
  description = "The server image to run, as the release builds it: REGION-docker.pkg.dev/PROJECT/context-drop/server:TAG."
  type        = string
}

variable "service_name" {
  description = "The Cloud Run service that takes web, Slack, and daemon traffic."
  type        = string
  default     = "context-drop"
}

variable "max_instances" {
  description = "How many servers the public service runs at most. See the connection budget in main.tf."
  type        = number
  default     = 2
}

variable "worker_image" {
  description = "The persistent agents' worker image, as the release builds it: REGION-docker.pkg.dev/PROJECT/context-drop/agents-worker:TAG. Empty leaves persistent agents off."
  type        = string
  default     = ""
}

variable "worker_service_name" {
  description = "The Cloud Run service that runs the persistent agents' worker."
  type        = string
  default     = "context-drop-agents-worker"
}

variable "worker_min_instances" {
  description = "How many workers stay up with nothing to do. None by default: a worker keeps nothing, and a message to a persistent agent starts one in a few seconds."
  type        = number
  default     = 0
}

variable "worker_max_instances" {
  description = "The most workers it runs."
  type        = number
  default     = 5
}

variable "mods_image" {
  description = "The mods service image, as the release builds it: REGION-docker.pkg.dev/PROJECT/context-drop/mods:TAG. Empty leaves the mods service off."
  type        = string
  default     = ""
}

variable "mods_service_name" {
  description = "The Cloud Run service that runs mods."
  type        = string
  default     = "context-drop-mods"
}

variable "mods_min_instances" {
  description = "How many mods instances stay up with nothing to do."
  type        = number
  default     = 0
}

variable "mods_max_instances" {
  description = "The most mods instances it runs."
  type        = number
  default     = 5
}

variable "mods_concurrency" {
  description = "How many mod calls one instance runs at once."
  type        = number
  default     = 4
}

variable "mods_memory" {
  description = "The memory of each mods instance, sized for concurrent 256 MB-heap Deno processes with headroom."
  type        = string
  default     = "2Gi"
}

variable "mods_database_name" {
  description = "The Postgres database on the Cloud SQL instance for the mods service."
  type        = string
  default     = "mods"
}

variable "mods_database_user" {
  description = "The Postgres role on the Cloud SQL instance for the mods service."
  type        = string
  default     = "mods"
}

variable "mods_database_password" {
  description = "Write-only password for the mods Postgres role. Set together with mods_database_password_version on first apply; never stored in state."
  type        = string
  default     = null
  sensitive   = true
  ephemeral   = true
}

variable "mods_database_password_version" {
  description = "Non-null version integer paired with mods_database_password on first apply (leave unset on routine deploys so CI plans produce no diff)."
  type        = number
  default     = null
}

variable "database_tier" {
  description = "The Cloud SQL machine type."
  type        = string
  default     = "db-f1-micro"
}

variable "database_version" {
  description = "The Postgres version of the Cloud SQL instance."
  type        = string
  default     = "POSTGRES_17"
}

variable "bucket" {
  description = "The globally unique GCS bucket drops and console photos are stored in."
  type        = string
}

variable "bucket_location" {
  description = "Where the drops bucket is."
  type        = string
  default     = "US"
}

variable "base_url" {
  description = "Public base URL of the server (for example https://contextdrop.example.com)."
  type        = string
}

variable "console_url" {
  description = "Optional separate origin for the web dashboard (for example https://console.example.com). Empty serves the dashboard on base_url."
  type        = string
  default     = ""
}
