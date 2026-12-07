variable "project" {
  description = "The Google Cloud project everything is in."
  type        = string
  default     = "context-drop"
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
  description = "The bucket drops are stored in."
  type        = string
  default     = "context-drop-prod"
}

variable "bucket_location" {
  description = "Where the drops bucket is."
  type        = string
  default     = "US"
}
