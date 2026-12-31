variable "name" {
  description = "The Cloud Run service's name."
  type        = string
}

variable "location" {
  description = "The Cloud Run region."
  type        = string
}

variable "image" {
  description = "The container image."
  type        = string
}

variable "service_account" {
  description = "The email of the service account the server runs as."
  type        = string
}

variable "cloudsql_instance" {
  description = "The Cloud SQL connection name the server reaches its database through."
  type        = string
}

variable "env" {
  description = "Plain environment variables."
  type        = map(string)
}

variable "secrets" {
  description = "Environment variables filled from Secret Manager: the variable's name to the secret's ID."
  type        = map(string)
}

variable "public" {
  description = "Whether anyone on the internet may reach it. A private one takes calls only from inside the project."
  type        = bool
}

variable "min_instances" {
  description = "How many servers stay up. Both kinds hold connections and run background work, so at least one."
  type        = number
  default     = 1
}

variable "max_instances" {
  description = "The most servers it runs."
  type        = number
}

variable "memory" {
  description = "The memory of each server."
  type        = string
  default     = "512Mi"
}
