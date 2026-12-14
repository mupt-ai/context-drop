variable "project" {
  description = "The Google Cloud project the billing service is in."
  type        = string
}

variable "name" {
  description = "The Cloud Run service's name, and its service account's and Cloud SQL instance's."
  type        = string
}

variable "location" {
  description = "The region of the service and its database."
  type        = string
}

variable "image" {
  description = "The billing service's container image."
  type        = string
}

variable "env" {
  description = "Plain environment variables."
  type        = map(string)
}

variable "secrets" {
  description = "Environment variables filled from Secret Manager: the variable's name to the secret's ID. The service's identity may read these and no others."
  type        = map(string)
}

variable "max_instances" {
  description = "The most instances it runs."
  type        = number
}

variable "database_tier" {
  description = "The machine type of its Cloud SQL instance."
  type        = string
}

variable "database_version" {
  description = "The Postgres version of its Cloud SQL instance."
  type        = string
}

variable "database_password" {
  description = "Write-only password for the billing Postgres role, given on the first apply. Never stored in state."
  type        = string
  default     = null
  sensitive   = true
  ephemeral   = true
}

variable "database_password_version" {
  description = "Paired with database_password on the first apply; left unset on routine deploys."
  type        = number
  default     = null
}
