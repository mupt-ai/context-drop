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

variable "chiefs_service" {
  description = "Run chiefs of staff on a server of their own (a private Cloud Run service) and keep the public one from running them."
  type        = bool
  default     = true
}

variable "chiefs_service_name" {
  description = "The Cloud Run service that runs chiefs of staff."
  type        = string
  default     = "context-drop-chiefs"
}

variable "database_tier" {
  description = "The Cloud SQL machine type."
  type        = string
  default     = "db-f1-micro"
}

variable "database_version" {
  description = "The Postgres version of the Cloud SQL instance."
  type        = string
  default     = "POSTGRES_15"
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
