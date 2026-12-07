variable "name" {
  description = "The Cloud Run service's name, and its service account's."
  type        = string
}

variable "location" {
  description = "The Cloud Run region."
  type        = string
}

variable "image" {
  description = "The worker's container image."
  type        = string
}

variable "token_secret" {
  description = "The Secret Manager secret that holds what the worker takes calls with."
  type        = string
}

variable "caller" {
  description = "The member allowed to call it, such as serviceAccount:EMAIL."
  type        = string
}

variable "min_instances" {
  description = "How many workers stay up. A worker that has to start rebuilds a persistent agent's files from its log."
  type        = number
}

variable "max_instances" {
  description = "The most workers it runs."
  type        = number
}

variable "concurrency" {
  description = "How many messages one worker runs at once."
  type        = number
  default     = 8
}

variable "memory" {
  description = "The memory of each worker. A persistent agent's files are kept in memory here, so it holds what its persistent agents hold."
  type        = string
  default     = "1Gi"
}
