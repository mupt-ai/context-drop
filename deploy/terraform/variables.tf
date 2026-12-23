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

  validation {
    condition     = var.max_instances >= 1
    error_message = "max_instances must be at least 1."
  }
}

variable "database_conns" {
  description = "Maximum open Postgres pool connections per org server (plus 1 dedicated LISTEN connection). See the connection budget in main.tf."
  type        = number
  default     = 3

  validation {
    condition     = var.database_conns >= 1
    error_message = "database_conns must be at least 1."
  }
}

variable "worker_image" {
  description = "The hires' worker image, as the release builds it: REGION-docker.pkg.dev/PROJECT/context-drop/agents-worker:TAG. Empty leaves hires off."
  type        = string
  default     = ""
}

variable "worker_service_name" {
  description = "The Cloud Run service that runs the hires' worker."
  type        = string
  default     = "context-drop-agents-worker"
}

variable "worker_min_instances" {
  description = "How many workers stay up with nothing to do. None by default: a worker keeps nothing, and a message to a hire starts one in a few seconds."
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
  description = "The most mods instances it runs. Sized with mods_database_conns to fit inside database_max_connections during a deploy."
  type        = number
  default     = 2

  validation {
    condition     = var.mods_max_instances >= 1
    error_message = "mods_max_instances must be at least 1."
  }
}

variable "mods_database_conns" {
  description = "Maximum open Postgres connections per mods instance. See the connection budget in main.tf."
  type        = number
  default     = 1

  validation {
    condition     = var.mods_database_conns >= 1
    error_message = "mods_database_conns must be at least 1."
  }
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
  description = "The Cloud SQL machine type. Raise database_max_connections alongside this when moving off db-f1-micro."
  type        = string
  default     = "db-f1-micro"
}

variable "database_max_connections" {
  description = "Usable non-superuser connection limit for database_tier (22 on db-f1-micro: 25 max_connections minus 3 superuser_reserved_connections; ~47 on db-g1-small; 97+ on dedicated tiers). Peak deploy connections are validated against this."
  type        = number
  default     = 22

  validation {
    condition     = var.database_max_connections >= 1
    error_message = "database_max_connections must be at least 1."
  }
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

variable "billing_image" {
  description = "The billing service image, as the release builds it: REGION-docker.pkg.dev/PROJECT/context-drop/billing:TAG. Empty leaves billing off."
  type        = string
  default     = ""
}

variable "billing_service_name" {
  description = "The Cloud Run service that runs billing, and its Cloud SQL instance."
  type        = string
  default     = "context-drop-billing"
}

variable "billing_url" {
  description = "The billing service's public origin (for example https://billing.contextdrop.dev), once a domain is mapped to it. Empty uses its run.app address."
  type        = string
  default     = ""
}

variable "billing_stripe_prices" {
  description = "The Stripe prices billing sells, as plan=usage_price+fee_price (for example team=price_…+price_…). They belong to the Stripe account of context-drop-billing-stripe-key. Empty leaves billing off."
  type        = string
  default     = ""
}

variable "billing_stripe_meter_event" {
  description = "The event name of the Stripe meter sandbox time is sent to."
  type        = string
  default     = "sandbox_seconds"
}

variable "billing_automatic_tax" {
  description = "Whether Stripe Tax charges tax on billing's checkouts and invoices. The Stripe account must have Stripe Tax set up."
  type        = bool
  default     = false
}

variable "billing_max_instances" {
  description = "The most billing instances it runs. One is plenty for its traffic, and keeps its minute's work (usage to Stripe, deleted orgs' last invoices) on one instance outside a deploy."
  type        = number
  default     = 1
}

variable "billing_database_tier" {
  description = "The machine type of billing's own Cloud SQL instance."
  type        = string
  default     = "db-f1-micro"
}

variable "billing_database_password" {
  description = "Write-only password for billing's Postgres role. Set with billing_database_password_version on the first apply; never stored in state."
  type        = string
  default     = null
  sensitive   = true
  ephemeral   = true
}

variable "billing_database_password_version" {
  description = "Paired with billing_database_password on the first apply (leave unset on routine deploys so a release's plan shows no change)."
  type        = number
  default     = null
}

variable "old_console_url" {
  description = "Optional origin the dashboard was at before console_url, on a server that changed its name. It keeps serving the dashboard to people signed in there."
  type        = string
  default     = ""
}

variable "callback_url" {
  description = "Optional origin integrations were set up with, when base_url has changed since. Extensions keep giving it for OAuth redirects and webhooks; it must still reach this server."
  type        = string
  default     = ""
}

variable "retire_legacy_hosts" {
  description = "Final hosted cutover only: redirect old browser links and reject old API traffic."
  type        = bool
  default     = false
}
